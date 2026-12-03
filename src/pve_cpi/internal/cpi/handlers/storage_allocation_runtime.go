package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/storageinventory"
)

// openStorageAllocationJournal verifies cluster continuity without creating or
// enrolling an authority. Historical provenance is audited by admission/recovery
// before allocating an identity; opening alone never authorizes a PVE mutation.
//
// A configuration that names only half of the journal, and a journal whose
// namespace was never enrolled, are refused before the cluster's identity is
// read, with text that names the cause (see storageJournalConfigError). The
// readiness check refuses every configuration that
// ValidateStoragePlacementAllocation refuses, so that check is not repeated
// here. Gates that run the readiness check before listing nodes reach this
// one again on purpose, because every other caller relies on it alone.
func openStorageAllocationJournal(ctx context.Context, deps Deps, nodes []string) (*allocationjournal.Journal, error) {
	if deps.Config == nil || deps.PVE == nil {
		return nil, cpierrors.Cloud("storage allocation requires configuration and PVE client")
	}
	if err := storageJournalReadinessError(deps.Config); err != nil {
		return nil, err
	}
	identity, err := pve.ObserveStorageClusterIdentity(ctx, deps.PVE.Nodes(), nodes)
	if err != nil {
		return nil, err
	}
	return allocationjournal.Open(deps.Config.StorageAllocationJournalDir, deps.Config.StoragePlacementNamespace, identity.ID())
}

// storageJournalIntent keeps caller identity separate from changing global policy.
// Credential values are excluded before hashing; request data is never persisted.
func storageJournalIntent(method string, args []json.RawMessage, selection *StoragePlacementSelection, inventory *storageinventory.Snapshot, plan *StorageAllocationPlan) (allocationjournal.Intent, error) {
	if selection == nil || selection.Policy == nil || inventory == nil || plan == nil || plan.Version != 1 {
		return allocationjournal.Intent{}, fmt.Errorf("storage journal requires a supported complete allocation plan")
	}
	intentFP, err := storageCallerIntentFingerprint(method, args)
	if err != nil {
		return allocationjournal.Intent{}, err
	}
	frozen, err := storageJournalFrozenInputs(selection, inventory, plan)
	if err != nil {
		return allocationjournal.Intent{}, err
	}
	frozenFP, err := frozen.fingerprint()
	if err != nil {
		return allocationjournal.Intent{}, err
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return allocationjournal.Intent{}, err
	}
	return allocationjournal.Intent{IntentFingerprint: intentFP, PolicyFingerprint: plan.PolicyFingerprint, FrozenInputsFingerprint: frozenFP, PlanVersion: plan.Version, Plan: payload}, nil
}

// storageJournalFrozenInputs resolves what the frozen-inputs fingerprint
// covers. That is the inventory's nodes, the membership of every set the
// selection names, the definition of every storage named by those sets, by
// the plan's capacity domains, definitions, or targets, and the plan's policy
// fingerprint.
func storageJournalFrozenInputs(selection *StoragePlacementSelection, inventory *storageinventory.Snapshot, plan *StorageAllocationPlan) (storageFrozenInputs, error) {
	if selection == nil || selection.Policy == nil || inventory == nil || plan == nil {
		return storageFrozenInputs{}, fmt.Errorf("storage journal requires a supported complete allocation plan")
	}
	memberships := map[string][]string{}
	definitions := StorageDefinitions{}
	addID := func(id string) error {
		def, ok := inventory.Definition(id)
		if !ok {
			return fmt.Errorf("frozen storage definition %q missing", id)
		}
		sort.Strings(def.Nodes)
		definitions[id] = def
		return nil
	}
	names := storageJournalSetNames(selection)
	for name := range names {
		members, ok := inventory.Members(name)
		if !ok {
			return storageFrozenInputs{}, fmt.Errorf("frozen set %q missing", name)
		}
		sort.Strings(members)
		memberships[name] = members
		for _, id := range members {
			if err := addID(id); err != nil {
				return storageFrozenInputs{}, err
			}
		}
	}
	for _, members := range plan.CapacityDomains {
		for _, id := range members {
			if err := addID(id); err != nil {
				return storageFrozenInputs{}, err
			}
		}
	}
	for id := range plan.Definitions {
		if err := addID(id); err != nil {
			return storageFrozenInputs{}, err
		}
	}
	for rangeIndex98 := range plan.Targets {
		if err := addID(plan.Targets[rangeIndex98].StorageID); err != nil {
			return storageFrozenInputs{}, err
		}
		if plan.Targets[rangeIndex98].Source != nil {
			if err := addID(plan.Targets[rangeIndex98].Source.StorageID); err != nil {
				return storageFrozenInputs{}, err
			}
		}
	}
	return storageFrozenInputs{Nodes: inventory.Nodes(), Memberships: memberships, Definitions: definitions, PolicyFingerprint: plan.PolicyFingerprint}, nil
}

// storageJournalFrozenInputsMatch reports whether stored is the frozen-inputs
// fingerprint of these inputs. A record opened by 0.10.0 through 0.10.2 holds
// a fingerprint over the snake_case definitions, and every other release
// writes one over the 0.9.x form, so either one matches.
func storageJournalFrozenInputsMatch(stored string, selection *StoragePlacementSelection, inventory *storageinventory.Snapshot, plan *StorageAllocationPlan) (bool, error) {
	frozen, err := storageJournalFrozenInputs(selection, inventory, plan)
	if err != nil {
		return false, err
	}
	return frozen.matches(stored)
}

func activeStorageAllocationPlan(record allocationjournal.Record) (*StorageAllocationPlan, error) {
	active := record.ActivePlan()
	if active.PlanVersion != 1 {
		return nil, cpierrors.Cloud("allocation %s uses an unsupported plan version; audit required", record.ID)
	}
	d := json.NewDecoder(bytes.NewReader(active.Plan))
	d.DisallowUnknownFields()
	var plan StorageAllocationPlan
	if err := d.Decode(&plan); err != nil {
		return nil, cpierrors.Cloud("allocation %s has invalid plan evidence; audit required", record.ID)
	}
	if err := d.Decode(new(any)); err != io.EOF || plan.Version != active.PlanVersion || plan.Namespace != record.Namespace || plan.PolicyFingerprint != active.PolicyFingerprint {
		return nil, cpierrors.Cloud("allocation %s plan identity disagrees with journal; audit required", record.ID)
	}
	return &plan, nil
}

// siblingStorageAllocationPlan decodes another allocation's active plan for
// sibling accounting. It deliberately differs from activeStorageAllocationPlan
// in two ways, because it reads a record we do not own.
//
// It decodes without DisallowUnknownFields. Every create now decodes every
// in-flight sibling, so a strict decode here would mean that any field a later
// release adds to the plan breaks every create an older binary attempts while a
// newer sibling record is still non-terminal. It still requires a trailing
// io.EOF, so malformed trailing bytes fail rather than pass unnoticed.
//
// It also skips the namespace and policy fingerprint comparisons. Those checks
// audit the identity of a plan against the record that owns it, and a sibling
// is not ours to audit. The owner's own decode through
// activeStorageAllocationPlan stays strict and is not affected by this one.
//
// The definitions decode through lenientStorageDefinitions, which a shallower
// field in the wrapper selects over the plan's own strict one. They still
// read in either key form, so the mount flag survives whichever release wrote
// the sibling, and they ignore an unknown key like the rest of this decode.
func siblingStorageAllocationPlan(record allocationjournal.Record) (*StorageAllocationPlan, error) {
	active := record.ActivePlan()
	if active.PlanVersion != 1 {
		return nil, cpierrors.Cloud("allocation %s uses an unsupported plan version; audit required", record.ID)
	}
	d := json.NewDecoder(bytes.NewReader(active.Plan))
	var wire struct {
		StorageAllocationPlan
		Definitions lenientStorageDefinitions
	}
	if err := d.Decode(&wire); err != nil {
		return nil, cpierrors.Cloud("allocation %s has invalid plan evidence; audit required", record.ID)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, cpierrors.Cloud("allocation %s has invalid plan evidence; audit required", record.ID)
	}
	plan := wire.StorageAllocationPlan
	plan.Definitions = StorageDefinitions(wire.Definitions)
	return &plan, nil
}

// storageMutationIntent must succeed before the corresponding API call. A
// planned record after restart remains uncertain even when no UPID was saved.
func storageMutationIntent(handle *allocationjournal.Handle, kind string, target allocationjournal.Target, charges []storageinventory.ChargeRecord, parameters ...json.RawMessage) (string, error) {
	if handle == nil {
		return "", fmt.Errorf("mutation requires allocation ownership")
	}
	if len(parameters) > 1 {
		return "", fmt.Errorf("mutation accepts one concrete parameter object")
	}
	record := handle.Record()
	id := fmt.Sprintf("attempt-%d-step-%d", record.ActiveAttempt(), len(record.Steps))
	step := allocationjournal.Step{ID: id, Attempt: record.ActiveAttempt(), Kind: kind, Target: target, State: allocationjournal.Planned}
	if len(parameters) == 1 && len(parameters[0]) != 0 {
		canonical, err := allocationjournal.MutationParameters(parameters[0])
		if err != nil {
			return "", err
		}
		step.Parameters = canonical
	}
	for rangeIndex150 := range charges {
		if charges[rangeIndex150].Charge.Bytes > math.MaxInt64 {
			return "", fmt.Errorf("journal charge exceeds supported byte range")
		}
		step.Charges = append(step.Charges, allocationjournal.Charge{Backing: charges[rangeIndex150].CapacityKey, Domain: charges[rangeIndex150].DomainKey, PlannedBytes: int64(charges[rangeIndex150].Charge.Bytes), OutstandingBytes: int64(charges[rangeIndex150].Charge.Bytes)})
	}
	record.Steps = append(record.Steps, step)
	if record.State == allocationjournal.Observed {
		record.State = allocationjournal.Planned
	}
	if err := handle.Save(record); err != nil {
		return "", err
	}
	return id, nil
}

func storageMutationSubmitted(handle *allocationjournal.Handle, id, upid string) error {
	if upid == "" {
		return fmt.Errorf("submitted mutation requires task identity")
	}
	record := handle.Record()
	for i := range record.Steps {
		if record.Steps[i].ID == id && record.Steps[i].Attempt == record.ActiveAttempt() {
			record.Steps[i].State = allocationjournal.Submitted
			record.Steps[i].UPID = upid
			if record.State != allocationjournal.VMDeletedRetained {
				record.State = allocationjournal.Submitted
			}
			return handle.Save(record)
		}
	}
	return fmt.Errorf("active mutation step not found")
}

// storageMutationObserved records readback proven by the executor. acquired is
// true only after all resources represented by the step's charges are observed.
func storageMutationObserved(handle *allocationjournal.Handle, id string, volumes []string, acquired bool) error {
	record := handle.Record()
	step := markStepObserved(&record, id, volumes)
	if step == nil {
		return fmt.Errorf("active mutation step not found")
	}
	if acquired {
		for k := range step.Charges {
			step.Charges[k].AcquiredBytes = step.Charges[k].PlannedBytes
			step.Charges[k].OutstandingBytes = 0
		}
	}
	if record.State != allocationjournal.VMDeletedRetained {
		record.State = allocationjournal.Observed
	}
	return handle.Save(record)
}

// markStepObserved marks step id of record's active attempt observed and adds
// each of volumes its VolIDs lacks. It leaves the record's own state alone and
// returns the step it marked, or nil when the active attempt has no such step.
func markStepObserved(record *allocationjournal.Record, id string, volumes []string) *allocationjournal.Step {
	for i := range record.Steps {
		if record.Steps[i].ID != id || record.Steps[i].Attempt != record.ActiveAttempt() {
			continue
		}
		step := &record.Steps[i]
		step.State = allocationjournal.Observed
		for _, volume := range volumes {
			if !slices.Contains(step.VolIDs, volume) {
				step.VolIDs = append(step.VolIDs, volume)
			}
		}
		return step
	}
	return nil
}

// storageAllocationUncertain deliberately does not chain an upstream retriable
// error or its response text. The allocation ID points to retained audit evidence.
// The error is marked cpierrors.Definite when the record now refuses a retry
// until an operator reconciles it, so the per-method deadline envelope does
// not turn it into a retriable timeout. A VM generation that delete_vm
// retained stays retained. The next delete_vm settles a planned lock step, a
// planned parker protection step, and a planned move step that never fired,
// and then resumes the generation from its state and its retention evidence,
// which the reason does not affect. So when every step of its active attempt
// is observed or one of those settleable kinds, its error is left unmarked
// and a retry after the deadline is still offered. When a submitted step or
// any other planned step remains, the next delete_vm refuses at its cleanup
// settlement check, so the error is marked and names that step and what
// settles it.
func storageAllocationUncertain(handle *allocationjournal.Handle, phase string) error {
	return storageAllocationUncertainCause(handle, phase, nil)
}

// storageAllocationUncertainCauseMaxBytes bounds the cause text an uncertain
// error carries, so a long multi-line PVE answer cannot flood a log or a
// director task record.
const storageAllocationUncertainCauseMaxBytes = 512

// boundedCause keeps an error's chain reachable through Unwrap and limits its
// text to the first line, cut to storageAllocationUncertainCauseMaxBytes.
type boundedCause struct{ err error }

func (b boundedCause) Error() string {
	text := b.err.Error()
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	if len(text) > storageAllocationUncertainCauseMaxBytes {
		text = text[:storageAllocationUncertainCauseMaxBytes]
		for len(text) > 0 && !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}

func (b boundedCause) Unwrap() error { return b.err }

// storageAllocationUncertainCause is storageAllocationUncertain for a failure
// whose cause the caller holds. It returns the same error with the same type
// and marks, and its text continues with the cause so an operator can see why
// the step failed. A nil cause gives exactly the error storageAllocationUncertain
// always gave. The cause is wrapped with WrapAs and not Wrap, because Wrap
// copies the cause's retriable flag, and a retriable transport error would then
// turn the uncertain error retriable after the mutation's outcome is unknown.
func storageAllocationUncertainCause(handle *allocationjournal.Handle, phase string, cause error) error {
	return storageAllocationUncertainEvidence(handle, phase, cause, nil)
}

// storageAllocationUncertainEvidence is storageAllocationUncertainCause that
// also appends evidence, when it is set, to the record's verifications in the
// same write that moves the record to reconciliation_required. The evidence
// is informational only. A retained generation never takes it, and a write
// the journal refuses with the evidence is made again without it, so the
// evidence never changes the record's state, its reason, or the error.
func storageAllocationUncertainEvidence(handle *allocationjournal.Handle, phase string, cause error,
	evidence *allocationjournal.Verification) error {
	build := func(format string, args ...any) *cpierrors.Error {
		if cause == nil {
			return cpierrors.Cloud(format, args...)
		}
		return cpierrors.WrapAs(boundedCause{cause}, cpierrors.TypeCloud, fmt.Sprintf(format, args...))
	}
	if handle == nil {
		return cpierrors.Definite(build("storage allocation requires reconciliation at %s", phase))
	}
	record := handle.Record()
	retained := record.State == allocationjournal.VMDeletedRetained
	if !retained {
		record.State = allocationjournal.ReconciliationRequired
	}
	record.Reason = "outcome requires reconciliation at " + phase
	next := ""
	if retained {
		next = retainedUnsettledNextStep(record)
	}
	uncertain := build("allocation %s requires reconciliation at %s%s; no alternate allocation was attempted", record.ID, phase, next)
	offered := evidence != nil && !retained
	var saveErr error
	if offered {
		withEvidence := record
		withEvidence.Verifications = append(slices.Clone(record.Verifications), *evidence)
		saveErr = handle.Save(withEvidence)
	}
	if !offered || saveErr != nil {
		saveErr = handle.Save(record)
	}
	if saveErr != nil {
		uncertain = build("allocation %s requires reconciliation at %s%s; journal persistence also failed", record.ID, phase, next)
	}
	if retained && next == "" {
		return uncertain
	}
	return cpierrors.Definite(uncertain)
}

// retainedUnsettledNextStep names the first step of a retained VM
// generation's active attempt that is not yet observed, and what the operator
// does about it, in the form storageAllocationUncertain appends to its
// phase. It skips a planned lock step, a planned parker protection step, and
// a planned move step that never fired, because the next delete_vm settles
// those before it checks the cleanup. It returns "" when no other step of the
// active attempt is unobserved, which is when the next delete_vm can resume
// the generation.
func retainedUnsettledNextStep(record allocationjournal.Record) string {
	for i := range record.Steps {
		step := record.Steps[i]
		if step.Attempt == record.ActiveAttempt() && step.State != allocationjournal.Observed {
			if step.State == allocationjournal.Planned && (isLockStep(step) || IsParkerProtectionStep(record, step) || isUnfiredMoveCandidate(record, step)) {
				continue
			}
			return "; " + unsettledStepName(step) + ", so the next delete_vm refuses this retained VM until an operator reconciles that step from storage-journal audit"
		}
	}
	return ""
}

// storageCallerIntentFingerprint permits active-generation lookup before planning.
func storageCallerIntentFingerprint(method string, args []json.RawMessage) (string, error) {
	if method != "create_vm" && method != "create_disk" {
		return "", fmt.Errorf("unsupported allocation method")
	}
	canonical := make([]any, len(args))
	for i, arg := range args {
		d := json.NewDecoder(bytes.NewReader(arg))
		d.UseNumber()
		if err := d.Decode(&canonical[i]); err != nil {
			return "", fmt.Errorf("invalid allocation argument %d", i)
		}
		if err := d.Decode(new(any)); err != io.EOF {
			return "", fmt.Errorf("trailing allocation argument %d", i)
		}
	}
	intentFP, err := allocationjournal.Fingerprint(struct {
		Method string
		Args   any
	}{method, log.RedactSecrets(canonical)})
	return intentFP, err
}

func storageJournalSetNames(selection *StoragePlacementSelection) map[string]bool {
	names := map[string]bool{}
	for _, name := range []string{selection.FuturePersistentSet} {
		if name != "" {
			names[name] = true
		}
	}
	for _, role := range []*StorageRoleSelection{selection.Root, selection.Ephemeral, selection.Persistent} {
		if role == nil {
			continue
		}
		for _, name := range []string{role.SetName, role.BoundaryName} {
			if name != "" {
				names[name] = true
			}
		}
	}
	return names
}
