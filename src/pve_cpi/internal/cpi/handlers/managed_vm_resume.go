package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/vmcid"
)

type managedVMObservation struct {
	Node         string
	VMID         int
	Config       map[string]any
	Volumes      []string
	Verification aj.Verification
}

// observeManagedVMRecord proves ownership from the journal, full marker and
// actual storage. It never resolves current sets, writes PVE state, or resumes a
// transfer. Recorded completion avoids depending on expired PVE task logs.
//
// The audit runs once the VM is located and before the rest of the readback,
// so the readback can accept a node the audit accepted as a move on shared
// storage. The audit reads only the located node from the readback.
func observeManagedVMRecord(ctx context.Context, deps Deps, journal *aj.Journal, record aj.Record) (*managedVMObservation, error) {
	fail := func(reason string) (*managedVMObservation, error) {
		return nil, cpierrors.WrapAs(storageRefusal(reason), cpierrors.TypeCloud, "allocation "+record.ID+" requires reconciliation")
	}
	if record.Kind != "vm" || record.State == aj.Deleted || record.State == aj.Cleaned || record.State == aj.VMDeletedRetained {
		return fail("record does not describe an active VM")
	}
	started := time.Now()
	plan, err := activeStorageAllocationPlan(record)
	if err != nil {
		return nil, err
	}
	readback := managedVMRecordReadback{deps: deps, record: record, plan: plan}
	if err := readback.locate(ctx); err != nil {
		return nil, err
	}
	audit, err := AuditStorageAllocations(ctx, deps, journal, []string{readback.node})
	if err != nil {
		return nil, err
	}
	if err := storageAuditGateError(ctx, deps, "VM allocation readback", audit, storageAuditGateVMScan|storageAuditGateConflicts); err != nil {
		return nil, err
	}
	if err := readback.read(ctx, audit); err != nil {
		return nil, err
	}
	node, vmid, cfg, volumes := readback.node, readback.vmid, readback.cfg, readback.volumes
	sort.Strings(volumes)
	sightings := 0
	for _, evidence := range audit.Evidence {
		if evidence.Kind == "vm" && evidence.VolumeID == "" && evidence.AllocationID == record.ID {
			sightings++
		}
	}
	if sightings != 1 {
		return fail("allocation marker does not identify exactly one VM")
	}
	evidenceID, evidenceJSON, err := aj.VerificationEvidence(struct {
		Version                int    `json:"version"`
		Scope                  string `json:"scope"`
		AllocationID           string `json:"allocation_id"`
		StartedAt, CompletedAt time.Time
		Node                   string   `json:"node"`
		VMID                   int      `json:"vmid"`
		Volumes                []string `json:"volumes"`
	}{1, "actual VM and recorded active-attempt volumes", record.ID, started, time.Now(), node, vmid, volumes})
	if err != nil {
		return fail("VM ownership evidence could not be retained")
	}
	proof := aj.Verification{EvidenceID: evidenceID, EvidenceJSON: evidenceJSON, Complete: true, OwnershipVerified: true}
	return &managedVMObservation{Node: node, VMID: vmid, Config: cfg, Volumes: volumes, Verification: proof}, nil
}

func managedVMVolumeDevice(key string) bool {
	for _, prefix := range []string{"scsi", "virtio", "sata", "ide", "efidisk", "tpmstate", "unused"} {
		if suffix, ok := strings.CutPrefix(key, prefix); ok && suffix != "" {
			for _, c := range suffix {
				if c < '0' || c > '9' {
					return false
				}
			}
			return true
		}
	}
	return false
}

// managedVMDisposalAdmitted reports whether the active attempt recorded a VM
// cleanup admission. Such a VM may be stopped, out of HA, or missing a disk, so
// it never resumes as a create. Verifications are not tied to an attempt, but a
// later attempt's own admission evidence marks where its verifications begin,
// and the first attempt owns every verification.
func managedVMDisposalAdmitted(record aj.Record) bool {
	start := 0
	if n := len(record.Attempts); n > 0 && record.Attempts[n-1].Admission != nil {
		for i := range record.Verifications {
			if record.Verifications[i].EvidenceID == record.Attempts[n-1].Admission.EvidenceID {
				start = i + 1
			}
		}
	}
	for _, verification := range record.Verifications[start:] {
		var evidence struct {
			Facts struct {
				Operation    string `json:"operation"`
				AllocationID string `json:"allocation_id"`
			} `json:"facts"`
		}
		if json.Unmarshal([]byte(verification.EvidenceJSON), &evidence) == nil && evidence.Facts.Operation == managedVMCleanupAdmissionOperation && evidence.Facts.AllocationID == record.ID {
			return true
		}
	}
	return false
}

func saveManagedVMOwnership(handle *aj.Handle, observation *managedVMObservation) error {
	if handle == nil || observation == nil || !observation.Verification.OwnershipVerified {
		return storageRefusal("verified VM ownership required")
	}
	record := handle.Record()
	if managedVMDisposalAdmitted(record) {
		return storageAllocationUncertain(handle, "resume after VM disposal admission")
	}
	record.Verifications = append(record.Verifications, observation.Verification)
	if record.State == aj.ReconciliationRequired {
		settled := true
		for i := range record.Steps {
			step := &record.Steps[i]
			if step.Attempt == record.ActiveAttempt() && step.State != aj.Observed {
				settled = false
				break
			}
		}
		if settled {
			record.State = aj.Observed
			record.Reason = ""
		}
	}
	return handle.Save(record)
}

// The continuation receives the held generation lock and its original plan. It
// must revalidate current boundaries before executing any remaining mutation.
type managedVMContinuation func(context.Context, Deps, *createVMParsedArgs, *StoragePlacementSelection, *aj.Journal, *aj.Handle, *StorageAllocationPlan, *managedVMObservation) (any, error)

func resumeManagedVM(ctx context.Context, deps Deps, parsed *createVMParsedArgs, selection *StoragePlacementSelection, journal *aj.Journal, lookedUp aj.Record, args []json.RawMessage, continuation managedVMContinuation) (result any, retErr error) {
	fingerprint, err := storageCallerIntentFingerprint("create_vm", args)
	if err != nil {
		return nil, err
	}
	handle, err := journal.AcquireVM(ctx, parsed.agentID, aj.Intent{IntentFingerprint: fingerprint})
	if err != nil {
		return nil, cpierrors.Cloud("existing VM generation cannot be resumed: caller intent or journal authority differs")
	}
	defer func() { retErr = errors.Join(retErr, handle.Close()) }()
	record := handle.Record()
	if !handle.Resumed || record.ID != lookedUp.ID {
		return nil, cpierrors.Cloud("VM generation changed during recovery; audit required")
	}
	plan, err := activeStorageAllocationPlan(record)
	if err != nil {
		return nil, err
	}
	if managedVMAttemptClosed(record) {
		if cleanupClosedUnsubmittedRoot(record) && managedVMAttemptBudgetSpent(plan, record) {
			return finalizeClosedRootOnResume(ctx, deps, journal, handle, record)
		}
		if continuation == nil {
			return nil, cpierrors.Cloud("closed VM attempt requires frozen-plan retry executor")
		}
		return continuation(ctx, deps, parsed, selection, journal, handle, plan, nil)
	}
	if step, ok := managedVMUnsubmittedRootStep(record); ok {
		return settleRefusedRootOnResume(ctx, deps, parsed, selection, journal, handle, plan, step, continuation)
	}
	var observed *managedVMObservation
	if len(record.Steps) == 0 {
		nodes, err := clusterNodeNames(ctx, deps)
		if err != nil {
			return nil, err
		}
		audit, err := AuditStorageAllocations(ctx, deps, journal, nodes)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256([]byte(record.AgentID))
		for _, evidence := range audit.Evidence {
			if evidence.AllocationID == record.ID || evidence.Kind == "vm" && evidence.AgentSHA256 == hex.EncodeToString(hash[:]) {
				return nil, cpierrors.Cloud("unsubmitted VM generation has remote provenance; audit required")
			}
		}
		if err := storageAuditGateError(ctx, deps, "unsubmitted VM generation inspection", audit, storageAuditGateAll); err != nil {
			return nil, err
		}
		proof, err := storageAllocationVerification(audit, map[string]any{"operation": "unsubmitted VM generation inspection", allocationEvidenceIDField: record.ID, "outcome": "no mutation intent and no remote allocation provenance"})
		if err != nil {
			return nil, err
		}
		proof.AbsenceVerified = true
		record.Verifications = append(record.Verifications, proof)
		if err := handle.Save(record); err != nil {
			return nil, err
		}
	} else {
		observed, err = observeManagedVMRecord(ctx, deps, journal, record)
		if err != nil {
			return nil, err
		}
		if err := saveManagedVMOwnership(handle, observed); err != nil {
			return nil, err
		}
		if record.State == aj.ReadyToReturn || record.State == aj.Adopted {
			// The journal keeps the bare VMID, which an earlier release can
			// still read. The CID returned to the Director is rebuilt from the
			// VM's own stamp tags, which is the CID the first attempt returned
			// or would have returned.
			return []any{resumedVMCID(deps, record.CID, observed.Config), buildResponseNetworks(parsed.networks, planNICs(parsed.networks), observed.Config)}, nil
		}
	}
	if continuation == nil {
		return nil, cpierrors.Cloud("allocation %s requires a frozen-plan executor to continue", record.ID)
	}
	return continuation(ctx, deps, parsed, selection, journal, handle, plan, observed)
}

// managedVMUnsubmittedRootStep returns the step of record's open attempt that
// cleanupUnsubmittedRoot admits, which is the lone root clone or import that
// PVE never answered with a task.
func managedVMUnsubmittedRootStep(record aj.Record) (aj.Step, bool) {
	for index := range record.Steps {
		step := record.Steps[index]
		if step.Attempt == record.ActiveAttempt() && cleanupUnsubmittedRoot(step, record) {
			return step, true
		}
	}
	return aj.Step{}, false
}

// managedVMAttemptBudgetSpent reports whether the frozen plan allows no
// attempt after the record's last one, the same test beginManagedVMRetry
// makes.
func managedVMAttemptBudgetSpent(plan *StorageAllocationPlan, record aj.Record) bool {
	return plan == nil || plan.VMExecution == nil || plan.VMExecution.MaxAttempts <= record.ActiveAttempt()+1
}

// settleRefusedRootOnResume handles a retry of a generation whose open
// attempt holds only a root clone or import that PVE never answered with a
// task. It settles that attempt only when the record holds evidence that PVE
// refused the request before it started a task, or that the request never
// left the CPI, and a fresh read proves the request left nothing behind. The
// read covers the full storage audit, every node's active tasks for one that
// could be the request, guests and volumes at the VMID on every node, and the
// HA resource. It then closes the attempt with no submission verified and
// hands the record to the continuation, which plans a new attempt on a VMID
// the closed attempt no longer competes for. Every other case refuses with
// the record unchanged and points at operator cleanup.
func settleRefusedRootOnResume(
	ctx context.Context,
	deps Deps,
	parsed *createVMParsedArgs,
	selection *StoragePlacementSelection,
	journal *aj.Journal,
	handle *aj.Handle,
	plan *StorageAllocationPlan,
	step aj.Step,
	continuation managedVMContinuation,
) (any, error) {
	closed, proof, err := settleUnsubmittedRoot(ctx, deps, journal, handle, step)
	if err != nil {
		return nil, err
	}
	if managedVMAttemptBudgetSpent(plan, closed) {
		return nil, finalizeUnsubmittedRootOnResume(handle, closed, proof)
	}
	if continuation == nil {
		return nil, cpierrors.Cloud("closed VM attempt requires frozen-plan retry executor")
	}
	return continuation(ctx, deps, parsed, selection, journal, handle, plan, nil)
}

// settleUnsubmittedRoot settles the unsubmitted root step of the record that
// handle holds, under the record lock the caller already holds. It requires
// the record to be in reconciliation_required with evidence that PVE refused
// the root request before starting a task, or that the request never left the
// CPI. It then runs the fresh absence proof and closes the attempt with no
// submission verified, which releases the root step's charges in the same
// write. It returns the closed record and the proof that closed it. Any
// failure leaves the record as it was and comes back as the definite refusal
// that points at operator cleanup. Both a retry that resumes the record and
// the create_vm call whose root just failed settle through here.
func settleUnsubmittedRoot(
	ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle, step aj.Step,
) (aj.Record, aj.Verification, error) {
	record := handle.Record()
	if _, settles := rootSubmissionSettles(record, step.ID); !settles || record.State != aj.ReconciliationRequired {
		return aj.Record{}, aj.Verification{}, unsubmittedRootRetryRefusal(record, step,
			"holds no evidence that PVE refused the request before starting a task or that it was never sent", nil)
	}
	proof, err := proveUnsubmittedRootOnResume(ctx, deps, journal, record, step)
	if err != nil {
		return aj.Record{}, aj.Verification{}, err
	}
	closed, err := closeUnsubmittedRootAttempt(handle, record, proof)
	if err != nil {
		return aj.Record{}, aj.Verification{}, unsubmittedRootRetryRefusal(record, step, "could not be closed", err)
	}
	return closed, proof, nil
}

// proveUnsubmittedRootOnResume runs the retry's fresh absence proof for the
// unsubmitted root step: the full storage audit and its gate, then the
// own-tasks absence proof, which reads the active tasks, the guests and
// volumes at the VMID, and the HA resource, and reads the tasks again last.
// Every failure comes back as the retry's definite refusal.
func proveUnsubmittedRootOnResume(
	ctx context.Context, deps Deps, journal *aj.Journal, record aj.Record, step aj.Step,
) (aj.Verification, error) {
	nodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return aj.Verification{}, unsubmittedRootRetryRefusal(record, step, "could not list the cluster nodes", err)
	}
	audit, err := AuditStorageAllocations(ctx, deps, journal, nodes)
	if err != nil {
		return aj.Verification{}, unsubmittedRootRetryRefusal(record, step,
			"could not audit the cluster's storage", err)
	}
	if err := storageAuditGateError(ctx, deps, "VM root retry", audit, storageAuditGateAll); err != nil {
		return aj.Verification{}, unsubmittedRootRetryRefusal(record, step, "could not pass the storage audit", err)
	}
	proof, err := observeUnsubmittedRootAbsence(ctx, deps, record, step, nodes, audit, unsubmittedRootOwnTasks)
	if err != nil {
		return aj.Verification{}, unsubmittedRootRetryRefusal(record, step, "failed its absence proof", err)
	}
	return proof, nil
}

// finalizeClosedRootOnResume handles a retry that finds the unsubmitted root
// attempt already closed, with no attempt budget left, because an earlier
// retry or cleanup stopped between closing the attempt and finalizing the
// generation. When the record still holds evidence that PVE refused the root
// request or never received it, the retry proves absence again and finalizes.
// Without that evidence the retry cannot settle the generation itself and
// points at operator finalize-cleanup with the record unchanged.
func finalizeClosedRootOnResume(
	ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle, record aj.Record,
) (any, error) {
	last := record.ActiveAttempt()
	for index := range record.Steps {
		step := record.Steps[index]
		if step.Attempt != last {
			continue
		}
		if _, settles := rootSubmissionSettles(record, step.ID); !settles {
			break
		}
		proof, err := proveUnsubmittedRootOnResume(ctx, deps, journal, record, step)
		if err != nil {
			return nil, err
		}
		return nil, finalizeUnsubmittedRootOnResume(handle, record, proof)
	}
	return nil, unsubmittedRootFinalizeRefusal(record)
}

// finalizeUnsubmittedRootOnResume finalizes a generation whose last allowed
// attempt was an unsubmitted root attempt that is now closed. proof is the
// absence proof that closed it, or a fresh one when the attempt was closed
// earlier. The generation moves to cleaned, which releases its charges and
// closes it, so the next create_vm for the agent starts a new generation and
// creates the VM from scratch. This call created no VM to return, so it
// fails, with a definite retriable error. On create_vm the Director reads
// that as VMCreationFailed with ok_to_retry set, and its retry, under the
// same agent ID, is the create_vm that starts the new generation.
func finalizeUnsubmittedRootOnResume(handle *aj.Handle, closed aj.Record, proof aj.Verification) error {
	id, payload, err := aj.VerificationEvidence(map[string]any{
		allocationEvidenceOperationField: "unsubmitted root retry finalize",
		allocationEvidenceIDField:        closed.ID,
		"absence_evidence_id":            proof.EvidenceID,
		"record_updated_at":              closed.UpdatedAt,
		"outcome":                        "frozen plan allows no further attempt",
	})
	if err != nil {
		return storageDecisionSourceError(err)
	}
	final := closed
	final.State = aj.Cleaned
	final.Reason = ""
	final.Verifications = append(slices.Clone(closed.Verifications), aj.Verification{EvidenceID: id,
		EvidenceJSON: payload, Complete: true, AbsenceVerified: true, ArtifactDispositionVerified: true})
	if err := handle.Save(final); err != nil {
		return errors.Join(unsubmittedRootFinalizeRefusal(closed), storageDecisionSourceError(err))
	}
	return cpierrors.Definite(cpierrors.Retriable(
		"PVE never started the root disk request of allocation %s, and its frozen plan allows no other "+
			"attempt, so the CPI marked the allocation cleaned and released its storage charges. This call "+
			"created no VM. When the Director retries create_vm, the CPI starts a new allocation and creates "+
			"the VM from scratch.",
		closed.ID))
}

// unsubmittedRootRetryRefusal is the definite refusal of a retry that cannot
// settle the root step itself. It names the step and the operator cleanup
// that can settle it, and it describes cause without backend text. A refusal
// or an audit gate failure already carries operator text, and any other
// cause is described by its class.
func unsubmittedRootRetryRefusal(record aj.Record, step aj.Step, reason string, cause error) error {
	var refusal *storageRefusalError
	var gate *storageAuditGateFailure
	switch {
	case cause == nil:
	case errors.As(cause, &refusal):
		reason += ": " + refusal.reason
	case errors.As(cause, &gate):
		reason += ": " + cause.Error()
	default:
		reason += ": " + pve.DescribeAuditError(cause)
	}
	return cpierrors.Definite(cpierrors.Cloud(
		"allocation %s cannot retry: root step %s (%s) of VM %d %s; nothing was changed. Once the request "+
			"can no longer start, settle it with cpi storage-journal cleanup --allocation-id %s "+
			"--decision-id <id> --previous-writer-fenced --remote-tasks-settled --authority-id <id>, then retry",
		record.ID, step.ID, step.Kind, step.Target.VMID, reason, record.ID))
}

// unsubmittedRootFinalizeRefusal is the definite refusal of a retry whose
// unsubmitted root attempt is closed and whose frozen plan allows no further
// attempt. The record keeps its charges until an operator finalizes it.
func unsubmittedRootFinalizeRefusal(record aj.Record) error {
	return cpierrors.Definite(cpierrors.Cloud(
		"allocation %s closed its unsubmitted root attempt with no submission verified, and its frozen plan "+
			"allows no further attempt; release it with cpi storage-journal finalize-cleanup "+
			"--allocation-id %s --decision-id <id>, then retry",
		record.ID, record.ID))
}

// resumeExistingManagedVM runs before current policy resolution. Removing sets
// cannot hide an existing generation or send its retry down legacy creation.
func resumeExistingManagedVM(ctx context.Context, deps Deps, args []json.RawMessage, parsed *createVMParsedArgs) (result any, found bool, retErr error) {
	if deps.Config == nil || deps.Config.StoragePlacementNamespace == "" && deps.Config.StorageAllocationJournalDir == "" {
		return nil, false, nil
	}
	if parsed == nil {
		return nil, false, storageRefusal("existing allocation lookup requires parsed VM arguments")
	}
	// A journal that is half configured or not enrolled is refused before the
	// node listing and never sent to the legacy create (see
	// storageJournalConfigError). openStorageAllocationJournal runs the same
	// check again on purpose, because its other callers rely on it alone.
	if err := storageJournalReadinessError(deps.Config); err != nil {
		return nil, false, err
	}
	nodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return nil, false, err
	}
	journal, err := openStorageAllocationJournal(ctx, deps, nodes)
	if err != nil {
		return nil, false, err
	}
	defer func() { retErr = errors.Join(retErr, journal.Close()) }()
	record, found, err := journal.InspectVMContext(ctx, parsed.agentID)
	if err != nil || !found {
		return nil, found, err
	}
	continuation := func(ctx context.Context, deps Deps, parsed *createVMParsedArgs, _ *StoragePlacementSelection, journal *aj.Journal, handle *aj.Handle, plan *StorageAllocationPlan, observed *managedVMObservation) (any, error) {
		current, err := ResolveStoragePlacementSelectors(deps.Config, "create_vm", parsed.cloudPropsMap, parsed.cloudProps.EphemeralDiskSizeMB > 0)
		if err != nil {
			return nil, storageRefusal("recorded VM continuation is blocked by current storage policy")
		}
		return continueManagedVM(ctx, deps, parsed, current, journal, handle, plan, observed)
	}
	result, err = resumeManagedVM(ctx, deps, parsed, nil, journal, record, args, continuation)
	return result, true, err
}

// resumedVMCID is the CID a resumed create_vm returns for the VM its journal
// record names. A record whose CID is not a VMID is returned as it stands,
// because there is no VMID to rebuild a CID for. Otherwise the CID is rebuilt
// from the observed config's tags, which gives the bare CID under
// vm_cid_format: bare or when the VM carries no stamp tags.
func resumedVMCID(deps Deps, recordCID string, observed map[string]any) string {
	vmid, ok := vmcid.VMID(recordCID)
	if !ok {
		return recordCID
	}
	tags, _ := pve.ConfigString(observed, jsonKeyTags)
	return directorVMCID(deps.Config, vmid, tags)
}
