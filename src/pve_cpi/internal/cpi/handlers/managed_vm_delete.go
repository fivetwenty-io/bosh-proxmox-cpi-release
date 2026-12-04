package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/vmcid"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/cluster"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
)

// managedVMCleanupAdmissionOperation names the verification disposeManagedVM
// retains before its first delete step. Its evidence carries the moves the
// admission audit accepted, which crashed-delete cleanup reads back.
const managedVMCleanupAdmissionOperation = "VM cleanup admission"

// managedVMDisposal names the operation a disposal runs for, which decides how
// a failure partway through is settled.
type managedVMDisposal int

const (
	// managedVMDeletion disposes of a VM for delete_vm or for an operator's
	// storage-journal cleanup. A retry of either one resumes the disposal.
	managedVMDeletion managedVMDisposal = iota
	// managedVMCreateRollback disposes of a create_vm attempt so that a retry
	// can build a fresh VM. A retry of create_vm never resumes a disposal.
	managedVMCreateRollback
)

// Callers of the HA delete gate for a disposal that delete_vm does not run.
// Only delete_vm records HA recovery deferrals and waits for a restarted VM
// to settle (see haRecoveryCaller). A rolled-back create_vm attempt and a VM
// an operator's storage-journal cleanup disposes of were never handed to the
// Director, so no resurrector races PVE HA for them, and a settle wait would
// only hold the cleanup and its generation back.
const (
	managedVMRollbackCaller = "create_vm: rollback"
	managedVMCleanupCaller  = "storage allocation cleanup"
)

// settle applies the failure rule for this kind of disposal.
func (d managedVMDisposal) settle(handle *aj.Handle, err error) error {
	if d == managedVMCreateRollback {
		return managedVMRollbackFailure(handle, err)
	}
	return managedVMCleanupFailure(handle, err)
}

// cleanupManagedVMAttempt returns fresh disposition evidence without closing the
// generation. The caller may close the attempt, admit a retry, or tombstone it.
func cleanupManagedVMAttempt(ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle) (aj.Verification, error) {
	return disposeManagedVMFor(ctx, deps, journal, handle, false, managedVMDeletion, managedVMCleanupCaller)
}

// rollbackManagedVMAttempt is cleanupManagedVMAttempt for a create_vm attempt
// that failed. It runs the same disposal, and any failure after the disposal
// was admitted leaves the generation requiring reconciliation.
//
// The rollback often starts late in the request, after a lock wait that
// stopped short of the request's deadline to leave time for closing out, and
// that margin is far too small for a whole disposal. A disposal cut off by the
// request's deadline would leave the generation requiring reconciliation, and
// the Director's retry would be refused. So the disposal runs on a
// finishingContext with managedVMRollbackBudget.
func rollbackManagedVMAttempt(ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle) (aj.Verification, error) {
	rollbackCtx, cancel := finishingContext(ctx, managedVMRollbackBudget(deps))
	defer cancel()
	return disposeManagedVMFor(rollbackCtx, deps, journal, handle, false, managedVMCreateRollback, managedVMRollbackCaller)
}

// managedVMRollbackBudget is the least time a create_vm rollback's VM disposal
// gets once it starts. The disposal is the work delete_vm does for the same
// VM, so it gets the delete-class budget of operation_timeout, which operators
// size for a delete_vm whose disks wait on other requests' parker locks. That
// budget is delete_sec when it is set and the built-in default otherwise.
func managedVMRollbackBudget(deps Deps) time.Duration {
	return time.Duration(deps.Config.OperationTimeoutDeleteSec()) * time.Second
}

// disposeManagedVM disposes of a VM for delete_vm.
func disposeManagedVM(ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle, retain bool) (aj.Verification, error) {
	return disposeManagedVMFor(ctx, deps, journal, handle, retain, managedVMDeletion, haRecoveryCaller)
}

// disposeManagedVMFor disposes of the VM the record names. haCaller is the
// caller the HA delete gate names in its errors and logs, and only delete_vm
// records HA recovery deferrals and waits for a restarted VM to settle.
func disposeManagedVMFor(
	ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle, retain bool, disposal managedVMDisposal,
	haCaller string,
) (proof aj.Verification, retErr error) {
	if handle == nil || journal == nil {
		return proof, storageRefusal("VM cleanup requires held journal authority")
	}
	record := handle.Record()
	if record.State == aj.VMDeletedRetained {
		return disposeManagedRetainedVM(ctx, deps, journal, handle)
	}
	if record.Kind != "vm" {
		return proof, storageRefusal("VM cleanup requires a VM allocation")
	}
	gaps, err := settlePlannedLockSteps(ctx, deps, handle)
	if err != nil {
		return proof, err
	}
	record = handle.Record()
	if err := storageCleanupSettledAfter(ctx, record, gaps); err != nil {
		return proof, err
	}
	clusterNodes, audit, err := auditManagedVMCleanup(ctx, deps, journal)
	if err != nil {
		return proof, err
	}
	node, vmid, owned, err := managedVMDisposalIdentity(record, audit)
	if err != nil {
		return proof, err
	}
	if err := includePendingCleanupVolumes(ctx, deps, journal, record, owned); err != nil {
		return proof, err
	}
	haState, err := locateAndGateManagedVM(ctx, deps, haCaller, node, vmid)
	if err != nil {
		return proof, err
	}
	// A deletion keeps the ephemeral volume whenever delete_vm would have, and
	// whenever the record shows the retention already started, even when the
	// caller is an operator's cleanup that did not ask for it. The read takes
	// both of PVE's views, so a retention serial on a slot whose delete a
	// crash left pending still counts. It comes before deleteManagedVMGuest's
	// stop, which may yet apply a pending drive replacement, so it checks
	// both values of such a slot and never refuses on the shape alone.
	if disposal == managedVMDeletion && !retain {
		var guest, replaced map[string]any
		if node != "" && vmid > 0 {
			holding, e := pve.ReadQemuHolding(ctx, deps.PVE, node, vmid)
			if e != nil {
				return proof, e
			}
			guest, replaced = holding.Config, holding.Replaced
		}
		retain = managedVMDisposalRetains(disposal, retain, record, vmid, guest) ||
			managedVMConfigCarriesSerial(replaced, managedVMRetentionToken(record.ID))
	}
	admission, err := storageAllocationVerification(audit, map[string]any{allocationEvidenceOperationField: managedVMCleanupAdmissionOperation, allocationEvidenceIDField: record.ID})
	if err != nil {
		return proof, err
	}
	admission.OwnershipVerified = node != ""
	admission.VMAbsenceVerified = node == ""
	admission.AbsenceVerified = node == ""
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID == record.ID {
			admission.AbsenceVerified = false
			admission.OwnershipVerified = true
		}
	}
	// A returned record goes straight to observed with its admission in one
	// write, so no failure can leave it out of ready_to_return or adopted
	// without the admission that accepted its move.
	if record.State != aj.VMDeletedRetained {
		record.State = aj.Observed
	}
	record.Reason = ""
	record.Verifications = append(record.Verifications, admission)
	if err := handle.Save(record); err != nil {
		return proof, err
	}
	defer func() { retErr = disposal.settle(handle, retErr) }()
	// The HA stop comes before every other change, so an HA refusal there
	// still leaves the routes and the guest as they were.
	if node != "" {
		if err := managedVMDeleteHA(ctx, deps, handle, haState, node, vmid); err != nil {
			return proof, storageCleanupFailure("vm_ha", err)
		}
	}
	if err := cleanupManagedVMInfrastructure(ctx, deps, journal, handle, node, vmid); err != nil {
		return proof, storageCleanupFailure("vm_infrastructure", err)
	}
	// A VM the audit accepted as moved on shared storage keeps its recorded
	// steps on the old node; ephemeral retention accepts them on this one.
	moved := node != "" && audit.observedMove("vm", record.ID, vmid, node)
	retainedTargets, err := deleteManagedVMGuest(ctx, deps, handle, record, node, vmid, owned, retain, moved)
	if err != nil {
		return proof, err
	}

	if err := deleteManagedVMOrphanVolumes(pve.WithOwnedConfigDriveISO(ctx, vmid), deps, journal, handle, record, clusterNodes, owned, retainedTargets); err != nil {
		return proof, err
	}

	audit, err = AuditStorageAllocations(ctx, deps, journal, clusterNodes)
	if err != nil {
		return proof, err
	}
	return managedVMDispositionProof(ctx, deps, audit, record, vmid, retainedTargets)
}

// auditManagedVMCleanup runs the audit that gates a VM cleanup and returns
// the cluster's nodes with it. The gate needs a complete audit with no
// conflict, so a VM found on a node its steps do not name passes only as a
// move the audit accepted, on shared storage or between the nodes of a
// replication it proved. A move that a failed read of the replication jobs
// left undecided defers with a retriable error, and nothing is destroyed.
func auditManagedVMCleanup(ctx context.Context, deps Deps, journal *aj.Journal) ([]string, StorageAllocationAudit, error) {
	clusterNodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return nil, StorageAllocationAudit{}, err
	}
	audit, err := AuditStorageAllocations(ctx, deps, journal, clusterNodes)
	if err != nil {
		return nil, StorageAllocationAudit{}, err
	}
	if err := storageAuditGateError(ctx, deps, "VM cleanup", audit, storageAuditGateAll); err != nil {
		return nil, StorageAllocationAudit{}, err
	}
	return clusterNodes, audit, nil
}

// locateAndGateManagedVM proves the recorded VM is where the record places
// it, and reads its HA state through the delete's HA gate. An absent marker
// never authorizes destroying a guest at its old numeric ID. The HA gate reads
// only, so it runs before the disposal's config read, which fails on a dead or
// fenced node, and before the admission, so a deferral leaves the record
// exactly as it was and touches nothing in PVE. A record without a node has no
// VM to gate and returns no state. caller is the caller the gate names.
func locateAndGateManagedVM(ctx context.Context, deps Deps, caller, node string, vmid int) (*pve.HAServiceState, error) {
	if vmid > 0 {
		location, err := findVMAuthoritative(ctx, deps, vmid)
		if err != nil {
			return nil, err
		}
		if location.Found && location.Node != node {
			return nil, storageRefusal("VM cleanup identity lacks exact live provenance")
		}
	}
	if node == "" {
		return nil, nil
	}
	logger := deps.Log(ctx).With(log.Int("vmid", vmid), log.String("node", node))
	return gateHADelete(ctx, deps, caller, vmid, node, logger)
}

func managedVMDeleteTask(ctx context.Context, deps Deps, handle *aj.Handle, kind string, target aj.Target, submit func() (any, error), observe func() error) error {
	step, err := storageMutationIntent(handle, "vm.delete."+kind, target, nil)
	if err != nil {
		return err
	}
	result, err := submit()
	if err != nil {
		return err
	}
	upid, err := managedMutationUPID(result)
	if err != nil {
		return err
	}
	if err := storageMutationSubmitted(handle, step, upid); err != nil {
		return err
	}
	if err := pve.AwaitTask(ctx, deps.PVE, target.Node, upid, pve.WithMaxWait(pve.StemcellMaxWait)); err != nil {
		return err
	}
	if err := observe(); err != nil {
		return err
	}
	return storageMutationObserved(handle, step, nil, false)
}

// managedVMDeleteHA brings the VM's HA state to where the destroy can run.
// haState is the HA gate's answer, which disposeManagedVMFor read before the
// admission, so a VM in fence, on a node that is not online, in motion, in
// recovery, or in an unknown state never got this far. HA membership comes
// from the normalized HA state, not the pve.ha knobs.
//
// An HA-managed VM is stopped through PVE HA first, so the CRM cannot start or
// move it again. Only then is its HA resource purged, with the rule steps and
// the purge step recorded, so a crash between the stop and the purge leaves a
// stopped VM that the next attempt purges and destroys. A resource in error
// that the token cannot clear without Sys.Console, on a VM that is already
// stopped, gets no HA write at all, and the destroy's purge removes it; rule
// membership that only an HA write could remove is then a retriable refusal.
// A VM that is not HA-managed must have no rule membership left.
//
// Every error before the purge's first recorded step is an HA deferral,
// because the stop records no step and the retry reads the HA state again.
func managedVMDeleteHA(ctx context.Context, deps Deps, handle *aj.Handle, haState *pve.HAServiceState, node string, vmid int) error {
	if err := storageCleanupSettled(ctx, handle.Record()); err != nil {
		return err
	}
	logger := deps.Log(ctx).With(log.Int("vmid", vmid), log.String("node", node))
	sid := haResourceSid(vmid)
	if haState.Managed() {
		outcome, stopErr := stopHAManagedVMForDelete(ctx, deps, "delete_vm", haState, vmid, logger)
		if stopErr != nil {
			return stopErr
		}
		if outcome == haStopNoHAWrite {
			before, rulesErr := managedVMHARulesForResource(ctx, deps, vmid)
			if rulesErr != nil {
				return rulesErr
			}
			if len(before) != 0 {
				return deferHA(cpierrors.Retriable(
					"delete_vm: VM %d is stopped and %s is in error, but HA rules still name it and removing "+
						"them needs Sys.Console on /, which the token lacks; run 'ha-manager set %s --state "+
						"disabled' and retry", vmid, sid, sid))
			}
			return nil
		}
	}
	return managedVMPurgeHAResource(ctx, deps, handle, node, vmid, haState.Managed())
}

// managedVMPurgeHAResource purges the VM's HA resource after the gate and the
// HA stop, recording the rule steps and the purge step first. managed is the
// gate's answer: a resource that is present although the gate saw none is a
// retriable error, so the retry stops it through PVE HA before any purge.
func managedVMPurgeHAResource(ctx context.Context, deps Deps, handle *aj.Handle, node string, vmid int, managed bool) error {
	if err := storageCleanupSettled(ctx, handle.Record()); err != nil {
		return err
	}
	sid := haResourceSid(vmid)
	before, err := managedVMHARulesForResource(ctx, deps, vmid)
	if err != nil {
		return err
	}
	present, err := managedVMHAResourcePresent(ctx, deps, sid)
	if err != nil {
		return err
	}
	if !present {
		if len(before) != 0 {
			return storageRefusal("HA resource absent while its rule membership remains")
		}
		return nil
	}
	if !managed {
		return deferHA(cpierrors.Retriable(
			"delete_vm: HA resource %s appeared after the HA state of VM %d was read; retry so the delete stops "+
				"it through PVE HA", sid, vmid))
	}
	resource, err := deps.PVE.Cluster().GetHaResources(ctx, sid)
	if err != nil {
		return err
	}
	if resource == nil || resource.Sid != sid {
		return storageRefusal("HA resource identity is unreadable or differs from the recorded VM")
	}
	parameters, err := aj.MutationParameters(map[string]any{"version": 1, mutationKindField: "ha_resource_purge", "resources": sid})
	if err != nil {
		return err
	}
	ruleSteps, err := recordManagedVMHAPurgeRules(handle, aj.Target{Node: node, VMID: vmid}, before)
	if err != nil {
		return err
	}
	step, err := storageMutationIntent(handle, "vm.delete.ha", aj.Target{Node: node, VMID: vmid}, nil, parameters)
	if err != nil {
		return err
	}
	purge := true
	if err := deps.PVE.Cluster().DeleteHaResources(ctx, sid, &cluster.DeleteHaResourcesParams{Purge: &purge}); err != nil {
		return err
	}
	present, err = managedVMHAResourcePresent(ctx, deps, sid)
	if err != nil || present {
		return storageRefusal("HA deregistration not observed")
	}
	if err := observeManagedVMHAPurge(ctx, deps, vmid, before); err != nil {
		return err
	}
	for _, ruleStep := range ruleSteps {
		if err := storageMutationObserved(handle, ruleStep, nil, false); err != nil {
			return err
		}
	}
	return storageMutationObserved(handle, step, nil, false)
}

// deleteManagedVMIfRecorded intercepts historical CIDs before legacy fast-delete
// paths. Current set membership is irrelevant to deleting an existing resource.
func deleteManagedVMIfRecorded(ctx context.Context, deps Deps, cid string, vmid int) (handled bool, retErr error) {
	if deps.Config == nil || deps.Config.StoragePlacementNamespace == "" && deps.Config.StorageAllocationJournalDir == "" {
		return false, nil
	}
	// A journal that is half configured or not enrolled may still hold records
	// under another namespace, so it is refused here and never sent to the
	// legacy delete. It is refused before the node listing, so the Director
	// reads the setup cause and not a listing failure, and
	// openStorageAllocationJournal runs the same check again on purpose.
	if err := storageJournalReadinessError(deps.Config); err != nil {
		return true, err
	}
	clusterNodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return true, err
	}
	journal, err := openStorageAllocationJournal(ctx, deps, clusterNodes)
	if err != nil {
		return true, err
	}
	defer func() { retErr = errors.Join(retErr, journal.Close()) }()
	records, err := journal.List()
	if err != nil {
		return true, err
	}
	selected, err := managedVMRecordForCID(records, cid)
	if err != nil {
		return true, err
	}
	if selected == nil {
		location, e := findVMAuthoritative(ctx, deps, vmid)
		if e != nil {
			return true, e
		}
		if location.Found {
			cfg, e := deps.PVE.QEMU().Config(ctx, location.Node, vmid)
			if e != nil {
				return true, unrecordedVMConfigReadFailure(ctx, deps, vmid, location.Node, e)
			}
			_, found, e := pve.ParseStorageAllocationMarker(pve.DescriptionFromConfig(cfg))
			if e != nil || found {
				return true, storageRefusal("VM allocation provenance has no returned journal CID; explicit cleanup required")
			}
		}
		return false, nil
	}
	handle, err := journal.Acquire(ctx, selected.ID)
	if err != nil {
		return true, err
	}
	defer func() { retErr = errors.Join(retErr, handle.Close()) }()
	record := handle.Record()
	if record.State == aj.VMDeletedRetained || record.State == aj.Deleted || record.State == aj.Cleaned {
		location, e := findVMAuthoritative(ctx, deps, vmid)
		if e != nil {
			return true, e
		}
		if location.Found {
			return true, storageRefusal("retired VM identity is present; audit required")
		}
		return true, nil
	}
	retain := false
	location, err := findVMAuthoritative(ctx, deps, vmid)
	if err != nil {
		return true, err
	}
	if location.Found {
		cfg, e := deps.PVE.QEMU().Config(ctx, location.Node, vmid)
		if e != nil {
			return true, recordedVMConfigReadFailure(ctx, deps, vmid, location, e)
		}
		tags, _ := pve.ConfigString(cfg, "tags")
		retain = tagsContain(tags, tagRetainEphemeral)
	}
	proof, err := disposeManagedVM(ctx, deps, journal, handle, retain)
	if err != nil {
		return true, err
	}
	if err := closeDisposedManagedVM(handle, proof); err != nil {
		return true, err
	}
	// Managed ISO disposition is part of the recorded resource audit above.
	// The current Agent may point at a different node or storage than the
	// frozen allocation and cannot authorize another deletion here.
	return true, nil
}

// managedVMConfigReadFailure is the answer to a config read that failed
// before the HA gate ran. The config of a VM on a dead node does not read, so
// the delete reads the VM's HA state once and returns its deferral, which
// names the fence or recovery, when the state does not let the delete
// proceed. Otherwise it returns the read's own error. Neither answer writes
// anything.
func managedVMConfigReadFailure(ctx context.Context, deps Deps, vmid int, node string, readErr error) error {
	logger := deps.Log(ctx).With(log.Int("vmid", vmid), log.String("node", node))
	if deferral := haDeferralForUnreadableConfig(ctx, deps, "delete_vm", vmid, node, logger); deferral != nil {
		logger.Warn("delete_vm: the VM's config is unreadable and its HA state defers the delete", log.Err(readErr))
		return deferral
	}
	return readErr
}

// unrecordedVMDeferral marks the HA deferral of a VM the allocation journal
// does not record, whose config did not read. Such a VM is a legacy VM as far
// as the journal knows, so HandleDeleteVM sends it to the legacy delete, whose
// dead-node completion can move its config off a fenced node. The journal's
// marker check then runs again once the config reads on the destination.
type unrecordedVMDeferral struct{ err error }

func (e *unrecordedVMDeferral) Error() string { return e.err.Error() }

func (e *unrecordedVMDeferral) Unwrap() error { return e.err }

// unrecordedVMConfigReadFailure is managedVMConfigReadFailure for a VM the
// journal does not record. An HA deferral is marked as unrecordedVMDeferral,
// unless the delete already ran the dead-node completion, so the legacy
// delete can complete it.
func unrecordedVMConfigReadFailure(ctx context.Context, deps Deps, vmid int, node string, readErr error) error {
	err := managedVMConfigReadFailure(ctx, deps, vmid, node, readErr)
	if deadNodeCompletionDone(ctx) || !isWholeHADeferral(err) {
		return err
	}
	return &unrecordedVMDeferral{err: err}
}

// recordedVMConfigReadFailure is managedVMConfigReadFailure for a VM the
// journal records. Its delete does not run the dead-node completion: the
// journal's storage audit must read the storage of every node before it lets
// the CPI destroy a recorded VM, and a dead node's storage does not read. So a
// recorded VM in recovery on a fenced node keeps deferring, and the error says
// what the operator can do.
func recordedVMConfigReadFailure(
	ctx context.Context, deps Deps, vmid int, location pve.VMLocation, readErr error,
) error {
	err := managedVMConfigReadFailure(ctx, deps, vmid, location.Node, readErr)
	if location.HAState != haRawStateRecovery || !isWholeHADeferral(err) {
		return err
	}
	return deferHA(cpierrors.WrapAs(err, cpierrors.TypeRetriableCloud, fmt.Sprintf(
		"delete_vm: VM %d is recorded in the storage allocation journal, and PVE HA holds it in recovery on "+
			"dead node %s. The journal's storage audit must read the storage of every node before the CPI "+
			"destroys a recorded VM, so the CPI does not move this VM's config off the dead node. Bring node %s "+
			"back, or follow the dead-node procedure in the operations guide, which moves the config by hand; "+
			"the next retry then deletes the VM", vmid, location.Node, location.Node)))
}

// closeDisposedManagedVM closes a generation whose VM a disposal has just
// removed. It retains the disposal proof and marks the generation deleted, or
// deleted with retained artifacts when the proof could not show every artifact
// absent. A closed generation is never resumed, so the next create_vm for the
// same agent starts a new one.
func closeDisposedManagedVM(handle *aj.Handle, proof aj.Verification) error {
	record := handle.Record()
	record.Verifications = append(record.Verifications, proof)
	record.Reason = ""
	if proof.AbsenceVerified {
		record.State = aj.Deleted
	} else {
		record.State = aj.VMDeletedRetained
	}
	return handle.Save(record)
}

// Verify the physical backing immediately before deletion and reject any live
// guest reference. A matching filename is never permission to delete a volume.
func managedVMVerifyCleanupVolume(ctx context.Context, deps Deps, target aj.Target, expected pve.StorageInfo, unattached bool) (bool, error) {
	if err := verifyManagedVMCleanupDefinition(ctx, deps, target, expected); err != nil {
		return false, err
	}
	storage, bare, err := pve.ParseDiskCID(target.IntendedVolume)
	if err != nil || storage != target.Storage {
		return false, storageRefusal("cleanup target identity is invalid")
	}
	present, err := managedVolumePresent(ctx, deps, target.Node, target.IntendedVolume)
	if err != nil || !present {
		return false, err
	}
	content, err := deps.PVE.Nodes().GetStorageContent(ctx, target.Node, storage, bare)
	if pve.IsNotFound(err) {
		return false, nil
	}
	if err != nil || content == nil || content.Size <= 0 {
		return false, storageRefusal("cleanup volume content is not proven")
	}
	if unattached {
		guests, skipped, err := pve.ListGuestsAuthoritativeTolerant(ctx, deps.PVE, deps.Log(ctx))
		if err != nil || len(skipped) > 0 {
			return false, storageRefusal("cleanup volume reference scan incomplete")
		}
		for _, guest := range guests {
			volumes, e := managedVMReferencedVolumes(ctx, deps, guest.Node, guest.VMID)
			if e != nil {
				return false, e
			}
			for _, volume := range volumes {
				if volume == target.IntendedVolume && (expected.IsShared() || guest.Node == target.Node) {
					return false, storageRefusal("cleanup volume remains referenced by a guest")
				}
			}
		}
	}
	return true, nil
}

func disposeManagedRetainedVM(ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle) (proof aj.Verification, retErr error) {
	gaps, err := settlePlannedLockSteps(ctx, deps, handle)
	if err != nil {
		return proof, err
	}
	record := handle.Record()
	if err := storageCleanupSettledAfter(ctx, record, gaps); err != nil {
		return proof, err
	}
	var retention aj.VMRetentionEvidence
	for _, verification := range record.Verifications {
		var candidate aj.VMRetentionEvidence
		if json.Unmarshal([]byte(verification.EvidenceJSON), &candidate) == nil && len(candidate.RetainedArtifacts) > 0 {
			retention = candidate
		}
	}
	if retention.VMID <= 0 || len(retention.RetainedArtifacts) == 0 {
		return proof, storageRefusal("retained VM disposition evidence missing")
	}
	clusterNodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return proof, err
	}
	audit, err := AuditStorageAllocations(ctx, deps, journal, clusterNodes)
	if err != nil {
		return proof, err
	}
	if err := storageAuditGateError(ctx, deps, "retained VM cleanup", audit, storageAuditGateComplete|storageAuditGateConflicts); err != nil {
		return proof, err
	}
	location, err := findVMAuthoritative(ctx, deps, retention.VMID)
	if err != nil {
		return proof, err
	}
	if location.Found {
		return proof, storageRefusal("retired VM identity is present")
	}
	admission, err := retainedCleanupDecisionAdmission(ctx, deps, record, audit, StorageAllocationDecision{Action: "cleanup", AllocationID: record.ID, DecisionID: "retained artifact cleanup admission"})
	if err != nil {
		return proof, err
	}
	record.Verifications = append(record.Verifications, admission)
	if err := handle.Save(record); err != nil {
		return proof, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, storageAllocationUncertain(handle, "retained VM cleanup"))
		}
	}()
	// Already observed cleanup remains idempotent; an unsettled step was rejected
	// above even if its physical artifact has disappeared.
	for _, target := range retention.RetainedArtifacts {
		present := false
		for _, evidence := range audit.Evidence {
			if evidence.AllocationID == record.ID && managedVMRetentionEvidenceMatches(record, target, evidence) {
				present = true
			}
		}
		if !present {
			continue
		}
		if err := observeManagedRetainedEphemeral(ctx, deps, handle, target); err != nil {
			return proof, err
		}
		if err := cleanupManagedRetainedEphemeral(ctx, deps, handle, target); err != nil {
			return proof, err
		}
	}
	audit, err = AuditStorageAllocations(ctx, deps, journal, clusterNodes)
	if err != nil {
		return proof, err
	}
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID == record.ID {
			return proof, storageRefusal("retained cleanup artifacts remain")
		}
	}
	if err := storageAuditGateError(ctx, deps, "retained VM cleanup completion", audit, storageAuditGateAll); err != nil {
		return proof, err
	}
	proof, err = storageAllocationVerification(audit, map[string]any{"operation": "retained VM cleanup completion", allocationEvidenceIDField: record.ID, metadataKeyVMID: retention.VMID})
	if err != nil {
		return proof, err
	}
	proof.AbsenceVerified = true
	proof.VMAbsenceVerified = true
	proof.ArtifactDispositionVerified = true
	return proof, nil
}

// managedVMCleanupFailure settles a failure while delete_vm or an operator's
// cleanup disposes of a VM. Preserving a persistent disk can wait out another
// request's parker window and return the disk unchanged. When every step this
// cleanup wrote is observed, nothing is uncertain, and the retried delete
// resumes the disposal from here. A read after the VM's stop can also find a
// pending drive replacement and refuse before it changes anything. That
// refusal is handed back the same way only when it is the whole failure and
// nothing has already marked the record for reconciliation, which a
// preservation does when it joins the refusal with its own uncertainty. The
// same holds for the refusals a preservation returns before it changes a
// disk, whether its holder lacks the disk's provenance entry or a parker
// protection write of its record waits to be settled (see
// isWholePreservationRefusal). Each of those keeps its own CPI type, so one
// that a retry can repair is retriable, and one that needs an operator says
// so. A preservation refusal handed back this way leaves the VM's record
// observed, so it saves a reason on the record that names the refusal (see
// noteVMCleanupRefusal). A failed storage content listing is handed back the
// same way, with an error and a saved reason that name the storage (see
// noteVMListingStop), when it is the whole failure and every step this
// cleanup wrote is observed. An HA deferral of the VM's stop is handed back
// unchanged on the same terms (see haDeferral). Anything else requires
// reconciliation.
func managedVMCleanupFailure(handle *aj.Handle, err error) error {
	if err == nil {
		return nil
	}
	if isDiskReturnedAfterLockTimeout(err) && storageLifecycleSettled(handle.Record()) == nil {
		return err
	}
	// A storage content listing that failed, after its bounded re-reads, stopped
	// the cleanup before its next change. When it is the whole failure and
	// every step this cleanup wrote is observed, the record stays as it is and a
	// rerun of the delete resumes the disposal once the storage lists.
	if storage, node, reason, ok := wholeStorageListingFailure(err); ok && handle.Record().State != aj.ReconciliationRequired && storageLifecycleSettled(handle.Record()) == nil {
		return noteVMListingStop(handle, storageListingStoppedDelete(storage, node, reason), storage, node, reason)
	}
	if isWholePendingDriveReplacementRefusal(err) && handle.Record().State != aj.ReconciliationRequired && storageLifecycleSettled(handle.Record()) == nil {
		return err
	}
	if isWholePreservationRefusal(err) && handle.Record().State != aj.ReconciliationRequired && storageLifecycleSettled(handle.Record()) == nil {
		return noteVMCleanupRefusal(handle, err)
	}
	// An HA deferral of the VM's stop wrote no journal step, so when every
	// step this cleanup wrote is observed the record stays as it is, and the
	// Director's retry reads the HA state again.
	var deferral *haDeferral
	if isWholeHADeferral(err) && errors.As(err, &deferral) && handle.Record().State != aj.ReconciliationRequired &&
		storageLifecycleSettled(handle.Record()) == nil {
		return deferral
	}
	return joinReconciliation(err, storageAllocationUncertain(handle, "VM cleanup"))
}

// noteVMCleanupRefusal saves a reason on an observed VM record whose cleanup
// a preservation refusal stopped, so the journal audit's summary line says
// why the record is still listed. The state stays as it is, and the next
// disposal clears the reason when it admits the record again. It returns err
// unchanged in every case. A failed save leaves the record as it was, with
// an empty reason, which costs the summary its explanation and nothing else,
// so the refusal still goes back to the caller as it is.
func noteVMCleanupRefusal(handle *aj.Handle, err error) error {
	record := handle.Record()
	if record.State != aj.Observed {
		return err
	}
	record.Reason = vmCleanupRefusalReason(err)
	_ = handle.Save(record) //nolint:errcheck // The reason only explains the record, and the refusal is the answer either way.
	return err
}

// noteVMListingStop saves a reason on an observed VM record whose cleanup a
// failed storage content listing stopped, the way noteVMCleanupRefusal does
// for a preservation refusal. The reason names the storage, the node, and the
// listing's reason, so the journal audit's summary line ties the record to the
// storage that failed to list. It stays short, because the summary cuts a
// reason at 200 bytes. The state stays as it is, and the next
// disposal clears the reason when it admits the record again. It returns err
// unchanged in every case, and a failed save costs the summary its
// explanation and nothing else.
func noteVMListingStop(handle *aj.Handle, err error, storage, node, reason string) error {
	record := handle.Record()
	if record.State != aj.Observed {
		return err
	}
	record.Reason = fmt.Sprintf("VM cleanup stopped because storage %s on node %s could not be listed (%s); rerun delete_vm or storage-journal cleanup once that storage lists", storage, node, reason)
	_ = handle.Save(record) //nolint:errcheck // The reason only explains the record, and the listing stop is the answer either way.
	return err
}

// NoteVMListingStopForTest saves, on handle's VM record, the reason delete_vm
// saves when a failed content listing of storage on node, for reason, stopped
// the VM's cleanup. It makes the same call managedVMCleanupFailure makes, so the
// storage-journal command's tests can print a reason the cleanup itself saved.
//
// Production code MUST NOT call this.
func NoteVMListingStopForTest(handle *aj.Handle, storage, node, reason string) error {
	return noteVMListingStop(handle, storageListingStoppedDelete(storage, node, reason), storage, node, reason)
}

// vmCleanupRefusalReason is the reason noteVMCleanupRefusal saves. It says
// that the VM's disks stayed where they were, names the refusal, and says
// what clears it.
func vmCleanupRefusalReason(err error) string {
	cause := "a persistent disk's preservation refused before it changed the disk"
	var holder *holderNotRecorded
	var unread *journalDiskCIDUnread
	var pending *protectionPendingRefusal
	switch {
	case errors.As(err, &holder) && holder.cause != "":
		cause = holder.cause
	case errors.As(err, &unread):
		cause = "the allocation journal couldn't be read to find a persistent disk's CID"
	case errors.As(err, &pending):
		cause = "a parker protection write in a persistent disk's allocation record waits for the parker's lock or for the parker to read back protected"
	}
	next := "the next delete_vm or storage-journal cleanup of this record resumes it"
	if !cpierrors.IsType(err, cpierrors.TypeRetriableCloud) {
		next = "clear the cause as the error says, and then rerun delete_vm or storage-journal cleanup of this record"
	}
	return "VM cleanup left the VM's persistent disks in place because " + cause + "; " + next
}

// joinReconciliation joins the reconciliation error onto a failure that left
// the allocation requiring it. The Director reads only the first CPI error in
// the chain. A retriable failure goes behind the reconciliation error, which
// is not retriable, so the Director does not retry into a record that then
// refuses. A failure that the request's deadline or a stop signal cut off goes
// behind it too, because the Director would otherwise read the cut-off as a
// disposal failure instead of the reconciliation the record now needs. Any
// other failure keeps its place, so its own message, such as an audit gate's
// findings, is still the one the Director shows. An untyped failure is wrapped
// as a non-retriable CloudError first, because otherwise the reconciliation
// error would be the first typed error and its text would replace the
// failure's own.
func joinReconciliation(err, reconciliation error) error {
	if reconciliationLeads(err) {
		return errors.Join(reconciliation, err)
	}
	var typed *cpierrors.Error
	if !errors.As(err, &typed) {
		return errors.Join(cpierrors.WrapAs(err, cpierrors.TypeCloud, "VM disposal failed"), reconciliation)
	}
	return errors.Join(err, reconciliation)
}

// reconciliationLeads reports whether a reconciliation error belongs in front
// of err. That holds for a retriable failure, and for one that the request's
// deadline or a stop signal cut off, since the Director would retry either
// into a record that then refuses.
func reconciliationLeads(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var typed *cpierrors.Error
	return errors.As(err, &typed) && (typed.OkToRetry() || typed.Type() == cpierrors.TypeRetriableCloud)
}

// leadWithReconciliation joins the error of a failed completion, which carries
// the reconciliation error, onto an operation's error by the same rule as
// joinReconciliation. An untyped operation error is not wrapped, because the
// Director skips it and reads the completion's error first anyway.
func leadWithReconciliation(err, reconciliation error) error {
	if err == nil {
		return reconciliation
	}
	if reconciliationLeads(err) {
		return errors.Join(reconciliation, err)
	}
	return errors.Join(err, reconciliation)
}

// managedVMRollbackFailure settles a failure while create_vm rolls back one of
// its attempts. By then the disposal has recorded its deletion admission and
// may have stopped the guest or removed its HA resource, so the generation is
// half disposed. A create_vm retry would resume it as a create, which is never
// safe, so every failure requires reconciliation. That includes a persistent
// disk preservation that waited out a parker lock and changed nothing, whose
// retriable type goes behind the reconciliation error.
func managedVMRollbackFailure(handle *aj.Handle, err error) error {
	if err == nil {
		return nil
	}
	return joinReconciliation(describeStorageListingFailure(err), storageAllocationUncertain(handle, "VM create rollback"))
}

// retireManagedVMReplica retires the replication job of a stopped managed VM
// before its destroy, for a VM whose record is replicated or whose config
// carries the replicate tag (see retireTornDownReplica). The destroy's purge
// would drop the job without cleanup, and the record keeps any copy a dead
// partner leaves as an orphan.
func retireManagedVMReplica(ctx context.Context, deps Deps, handle *aj.Handle, node string, vmid int) error {
	cfg, err := deps.PVE.QEMU().Config(ctx, node, vmid)
	if err != nil {
		// A replicated record names the job's volumes itself, so only a VM
		// whose tag is the sole sign of a job needs the config.
		if handle == nil || handle.Record().Replication == nil {
			return cpierrors.WrapAs(pve.WrapError(err), cpierrors.TypeRetriableCloud,
				fmt.Sprintf("delete_vm: read the config of VM %d for its replication job", vmid))
		}
		cfg = nil
	}
	return retireTornDownReplica(ctx, deps, deps.Log(ctx), "delete_vm", vmid, node, cfg, handle)
}

func deleteManagedVMGuest(ctx context.Context, deps Deps, handle *aj.Handle, record aj.Record, node string, vmid int, owned map[string]bool, retain, moved bool) ([]aj.Target, error) {
	var err error
	if node == "" {
		return managedVMRetentionTargets(ctx, deps, handle, record, node, vmid, false, false)
	}
	var retainedTargets []aj.Target

	if node != "" {
		// disposeManagedVMFor has already brought the VM's HA state to where
		// the destroy can run (see managedVMDeleteHA).
		status, e := deps.PVE.QEMU().Status(ctx, node, vmid)
		if e != nil {
			return nil, e
		}
		if status["status"] != "stopped" {
			err = managedVMDeleteTask(ctx, deps, handle, "stop", aj.Target{Node: node, VMID: vmid}, func() (any, error) { return deps.PVE.QEMU().Stop(ctx, node, vmid) }, func() error {
				status, e := deps.PVE.QEMU().Status(ctx, node, vmid)
				if e != nil {
					return e
				}
				if status["status"] != "stopped" {
					return storageRefusal("VM stop not observed")
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
		if err := detachManagedPersistentForVMDelete(ctx, deps, node, vmid, owned, handle); err != nil {
			return nil, err
		}
		retainedTargets, err = managedVMRetentionTargets(ctx, deps, handle, record, node, vmid, retain, moved)
		if err != nil {
			return nil, err
		}

		if err := retireManagedVMReplica(ctx, deps, handle, node, vmid); err != nil {
			return nil, err
		}
		if err := verifyManagedVMDestroyDevices(ctx, deps, record, node, vmid, owned); err != nil {
			return nil, err
		}
		// The owner node must still report the VM stopped right before the
		// destroy intent is recorded, because the detaches above ran on a
		// stopped VM and the destroy must not race a restart.
		if err := requireStoppedOnOwner(ctx, deps, "delete_vm", node, vmid); err != nil {
			return nil, err
		}

		purge, sweep := true, false
		err = managedVMDeleteTask(ctx, deps, handle, "destroy", aj.Target{Node: node, VMID: vmid}, func() (any, error) {
			return deps.PVE.Nodes().DeleteQemu(ctx, node, strconv.Itoa(vmid), &nodes.DeleteQemuParams{Purge: &purge, DestroyUnreferencedDisks: &sweep})
		}, func() error {
			location, e := awaitManagedVMDestroyAbsence(ctx, deps, vmid)
			if e != nil {
				return e
			}
			if location.Found {
				return storageRefusal("VM destruction not observed")
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return retainedTargets, nil
}

func deleteManagedVMOrphanVolumes(ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle, record aj.Record, clusterNodes []string, owned map[string]bool, retainedTargets []aj.Target) error {
	var audit StorageAllocationAudit
	var err error
	// VM destruction does not delete uploaded ISOs or allocated unattached disks.
	// Only exact journal-owned physical targets may be removed here.
	audit, err = AuditStorageAllocations(ctx, deps, journal, clusterNodes)
	if err != nil {
		return err
	}
	if err := storageAuditGateError(ctx, deps, "post-destroy VM resource cleanup", audit, storageAuditGateComplete|storageAuditGateConflicts); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID != record.ID {
			continue
		}
		if evidence.VolumeID == "" {
			return storageRefusal("remaining cleanup artifact is not an exact owned volume")
		}
		kept := false
		for _, target := range retainedTargets {
			if managedVMRetentionEvidenceMatches(record, target, evidence) {
				kept = true
			}
		}
		if kept {
			continue
		}
		if !owned[evidence.VolumeID] {
			return storageRefusal("remaining cleanup volume lacks allocation ownership")
		}
		storage, _, e := pve.ParseDiskCID(evidence.VolumeID)
		if e != nil {
			return e
		}
		target := aj.Target{Node: evidence.Node, Storage: storage, IntendedVolume: evidence.VolumeID}
		plan, e := activeStorageAllocationPlan(record)
		if e != nil {
			return e
		}
		definition, ok := plan.Definitions[storage]
		if !ok {
			return storageRefusal("cleanup volume lacks frozen backing")
		}
		target.Backing = definition.BackingKey()
		key := evidence.Node + "/" + evidence.VolumeID
		if definition.IsShared() {
			key = target.Backing + "/" + evidence.VolumeID
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		present, e := managedVMVerifyCleanupVolume(ctx, deps, target, definition, true)
		if e != nil {
			return e
		}
		if !present {
			continue
		}
		err = managedVMDeleteTask(ctx, deps, handle, "volume", target, func() (any, error) {
			return deps.PVE.Storage().DeleteVolumeAsync(ctx, evidence.Node, storage, evidence.VolumeID)
		}, func() error {
			return awaitManagedVMVolumeAbsence(ctx, deps, evidence.Node, evidence.VolumeID)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func managedVMDisposalIdentity(record aj.Record, audit StorageAllocationAudit) (string, int, map[string]bool, error) {
	vmid, node := 0, ""
	owned := map[string]bool{}
	for rangeIndex50 := range record.Steps {
		if record.Steps[rangeIndex50].Target.External || record.Steps[rangeIndex50].Attempt != record.ActiveAttempt() {
			continue
		}
		if record.Steps[rangeIndex50].Target.VMID > 0 && !storageStepNamesRetentionParker(record, record.Steps[rangeIndex50]) {
			if vmid != 0 && vmid != record.Steps[rangeIndex50].Target.VMID {
				return "", 0, nil, storageRefusal("VM cleanup targets disagree")
			}
			vmid = record.Steps[rangeIndex50].Target.VMID
		}
		for _, volume := range record.Steps[rangeIndex50].VolIDs {
			owned[volume] = true
		}
	}
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID == record.ID && evidence.Kind == "vm" && evidence.VolumeID == "" {
			if node != "" || evidence.VMID != vmid {
				return "", 0, nil, storageRefusal("VM cleanup provenance is ambiguous")
			}
			node = evidence.Node
		}
	}
	return node, vmid, owned, nil
}

// managedVMRetentionTargets returns the parker targets that keep the guest's
// ephemeral volume. A transfer counts only when a parker reads back holding it
// under our token at a recorded slot, so a parker-create step alone never
// does. When no parker holds it and retain is set, the retention runs, or
// resumes from the serial an earlier attempt wrote, and its landing is read
// back the same way.
func managedVMRetentionTargets(ctx context.Context, deps Deps, handle *aj.Handle, record aj.Record, node string, vmid int, retain, moved bool) ([]aj.Target, error) {
	transferred, err := managedVMTransferredRetention(ctx, deps, handle, vmid)
	if err != nil {
		return nil, err
	}
	if transferred != nil {
		return []aj.Target{*transferred}, nil
	}
	if !retain {
		return nil, nil
	}
	original := ""
	for rangeIndex159 := range record.Steps {
		if record.Steps[rangeIndex159].Attempt == record.ActiveAttempt() && strings.HasPrefix(record.Steps[rangeIndex159].Kind, "vm.ephemeral.") && len(record.Steps[rangeIndex159].VolIDs) == 1 {
			if original != "" {
				return nil, storageRefusal("multiple ephemeral retention bindings")
			}
			original = record.Steps[rangeIndex159].VolIDs[0]
		}
	}
	if original == "" {
		return nil, nil
	}
	landed, err := retainManagedEphemeralForVMDelete(ctx, deps, handle, node, vmid, original, moved)
	if err != nil {
		return nil, err
	}
	retainedTarget, err := managedVMRetainedTarget(handle.Record(), landed, vmid)
	if err != nil {
		return nil, err
	}
	if retainedTarget.VMID <= 0 || retainedTarget.Storage == "" || retainedTarget.Backing == "" {
		return nil, storageRefusal("retained ephemeral physical target is not proven")
	}
	if err := observeManagedRetainedEphemeral(ctx, deps, handle, retainedTarget); err != nil {
		return nil, err
	}
	return []aj.Target{retainedTarget}, nil
}

func managedVMDispositionProof(ctx context.Context, deps Deps, audit StorageAllocationAudit, record aj.Record, vmid int, retainedTargets []aj.Target) (proof aj.Verification, err error) {
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID != record.ID {
			continue
		}
		kept := false
		for _, target := range retainedTargets {
			if managedVMRetentionEvidenceMatches(record, target, evidence) {
				kept = true
			}
		}
		if !kept {
			return proof, storageRefusal("VM allocation artifacts remain")
		}
	}
	if err := storageAuditGateError(ctx, deps, "VM cleanup completion", audit, storageAuditGateAll); err != nil {
		return proof, err
	}
	proof, err = storageAllocationVerification(audit, map[string]any{"operation": "VM cleanup completion", allocationEvidenceIDField: record.ID, metadataKeyVMID: vmid})
	if err != nil {
		return proof, err
	}
	if len(retainedTargets) > 0 {
		var payload map[string]any
		if err := json.Unmarshal([]byte(proof.EvidenceJSON), &payload); err != nil {
			return proof, err
		}
		payload[metadataKeyVMID] = vmid
		payload["retained_artifacts"] = retainedTargets
		proof.EvidenceID, proof.EvidenceJSON, err = aj.VerificationEvidence(payload)
		if err != nil {
			return proof, err
		}
	}
	proof.AbsenceVerified = len(retainedTargets) == 0
	proof.VMAbsenceVerified = true
	proof.ArtifactDispositionVerified = true
	return proof, nil
}

// verifyManagedVMDestroyDevices checks, just before the destroy, every device
// the destroy would take. It runs after deleteManagedVMGuest's stop and reads
// both of PVE's views, because destroy_vm frees owned drives from the current
// config, which still has a slot whose delete a crash left pending. A slot
// whose pending value names another volume is refused retriably, as at every
// other read after the stop.
func verifyManagedVMDestroyDevices(ctx context.Context, deps Deps, record aj.Record, node string, vmid int, owned map[string]bool) error {
	holding, e := pve.ReadQemuHolding(ctx, deps.PVE, node, vmid)
	if e != nil {
		return e
	}
	if err := refusePendingDriveReplacement("delete_vm", strconv.Itoa(vmid), holding); err != nil {
		return err
	}
	cfg := holding.Config
	for device, value := range cfg {
		if !managedVMVolumeDevice(device) {
			continue
		}
		drive, ok := pve.ConfigStringValue(value)
		if !ok {
			return storageRefusal("VM destruction device is malformed")
		}
		volume := strings.Split(drive, ",")[0]
		if strings.Contains(volume, ":") && !owned[volume] {
			return storageRefusal("VM destruction would include an unowned volume")
		}
		// A stable-ID serial marks a disk the CPI parks rather than destroys,
		// which is a persistent disk or a retained ephemeral volume. Both are
		// moved off before the destroy, so one still here means something
		// went wrong, and the destroy would take it with the VM.
		if _, has := pve.StableIDFromDriveOptStr(drive); has {
			return storageRefusalf("VM destruction would take the disk on %s, which carries a stable-ID serial", device)
		}
	}
	if !managedVMMarkerMatches(cfg, record) {
		return storageRefusal("VM destruction provenance changed")
	}
	plan, err := activeStorageAllocationPlan(record)
	if err != nil {
		return err
	}
	volumes, err := managedVMConfigVolumes(cfg)
	if err != nil {
		return err
	}
	for _, volume := range volumes {
		storage, _, err := pve.ParseDiskCID(volume)
		if err != nil {
			return err
		}
		def, ok := plan.Definitions[storage]
		if !ok {
			return storageRefusal("VM destruction backing lacks frozen definition")
		}
		present, err := managedVMVerifyCleanupVolume(ctx, deps, aj.Target{Node: node, Storage: storage, Backing: def.BackingKey(), IntendedVolume: volume}, def, false)
		if err != nil {
			return err
		}
		if !present {
			return storageRefusal("VM destruction volume disappeared before submission")
		}
	}
	return nil
}

// managedVMReferencedVolumes returns every volume a guest's config names in
// either of PVE's views. A slot whose delete is pending still names its volume,
// because the running guest still has it, and a slot whose pending value names
// another volume names both. A reference scan counts all of them.
func managedVMReferencedVolumes(ctx context.Context, deps Deps, node string, vmid int) ([]string, error) {
	holding, err := pve.ReadQemuHolding(ctx, deps.PVE, node, vmid)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, cfg := range []map[string]any{holding.Config, holding.Replaced} {
		volumes, err := managedVMConfigVolumes(cfg)
		if err != nil {
			return nil, err
		}
		out = slices.AppendSeq(out, maps.Values(volumes))
	}
	return out, nil
}

// managedVMMarkerMatches reports whether config carries this VM allocation's
// own marker.
func managedVMMarkerMatches(cfg map[string]any, record aj.Record) bool {
	marker, found, err := pve.ParseStorageAllocationMarker(pve.DescriptionFromConfig(cfg))
	return err == nil && found && marker.Kind == "vm" && marker.Namespace == record.Namespace && marker.AllocationID == record.ID && marker.AgentSHA256 == fmt.Sprintf("%x", sha256.Sum256([]byte(record.AgentID)))
}

func managedVMRecordForCID(records []aj.Record, cid string) (*aj.Record, error) {
	var selected, terminalRecord *aj.Record
	for rangeIndex393 := range records {
		if records[rangeIndex393].Kind != "vm" || records[rangeIndex393].CID != cid {
			continue
		}
		if records[rangeIndex393].State == aj.Deleted || records[rangeIndex393].State == aj.Cleaned {
			copyOfRecord := records[rangeIndex393]
			terminalRecord = &copyOfRecord
			continue
		}
		if selected != nil {
			return nil, storageRefusal("VM CID has multiple live allocation records")
		}
		cloned := records[rangeIndex393]
		selected = &cloned
	}
	if selected == nil {
		return terminalRecord, nil
	}
	return selected, nil
}

func managedVMRetentionEvidenceMatches(record aj.Record, target aj.Target, evidence StorageAllocationEvidence) bool {
	if target.IntendedVolume != evidence.VolumeID {
		return false
	}
	if target.Node == evidence.Node {
		return true
	}
	plan, err := activeStorageAllocationPlan(record)
	if err != nil {
		return false
	}
	definition, ok := plan.Definitions[target.Storage]
	return ok && definition.IsShared() && definition.BackingKey() == target.Backing
}

func verifyManagedVMCleanupDefinition(ctx context.Context, deps Deps, target aj.Target, expected pve.StorageInfo) error {
	response, err := deps.PVE.ClusterStorage().ListStorage(ctx, nil)
	if err != nil || response == nil || *response == nil {
		return storageRefusal("cleanup storage definition unavailable")
	}
	found := false
	for _, raw := range *response {
		definition, e := pve.ParseStorageEntry(raw)
		if e != nil {
			return storageRefusal("cleanup storage definition malformed")
		}
		if definition.Name != target.Storage {
			continue
		}
		if found {
			return storageRefusal("cleanup storage definition ambiguous")
		}
		found = true
		if definition.BackingKey() != target.Backing || definition.BackingKey() != expected.BackingKey() || definition.IsShared() != expected.IsShared() || len(definition.Nodes) > 0 && !slices.Contains(definition.Nodes, target.Node) {
			return storageRefusal("cleanup physical backing or shared scope changed")
		}
	}
	if !found {
		return storageRefusal("cleanup storage definition disappeared")
	}
	return nil
}

// A missing mutable marker cannot release a journal-owned VM to the legacy
// straggler sweep. Unreadable configured history defers the entire sweep.
func legacySweepJournalVMIDs(ctx context.Context, deps Deps) (protected map[int]bool, retErr error) {
	protected = map[int]bool{}
	if deps.Config == nil || deps.Config.StoragePlacementNamespace == "" && deps.Config.StorageAllocationJournalDir == "" {
		return protected, nil
	}
	clusterNodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return nil, err
	}
	journal, err := openStorageAllocationJournal(ctx, deps, clusterNodes)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, journal.Close()) }()
	records, err := journal.List()
	if err != nil {
		return nil, err
	}
	for index := range records {
		record := records[index]
		if record.Kind != "vm" {
			continue
		}
		if vmid, ok := vmcid.VMID(record.CID); ok {
			protected[vmid] = true
		}
		for stepIndex := range record.Steps {
			step := record.Steps[stepIndex]
			if !step.Target.External && step.Target.VMID > 0 && !strings.HasPrefix(step.Kind, "lifecycle_delete_vm_retain_ephemeral_") {
				protected[step.Target.VMID] = true
			}
		}
	}
	return protected, nil
}

func includePendingCleanupVolumes(ctx context.Context, deps Deps, journal *aj.Journal, record aj.Record, owned map[string]bool) error {
	if settlement, ok := ctx.Value(cleanupSettlementKey{}).(*cleanupSettlement); ok && settlement.CompletedUpload != nil {
		present, e := observeCleanupUploadedISOState(ctx, deps, journal, record, *settlement.CompletedUpload)
		if e != nil {
			return e
		}
		if present {
			owned[settlement.CompletedUpload.IntendedVolume] = true
		}
	}

	if settlement, ok := ctx.Value(cleanupSettlementKey{}).(*cleanupSettlement); ok && settlement.PendingVMAllocation != nil {
		_, volumes, e := observeCleanupVMAllocation(ctx, deps, journal, record, *settlement.PendingVMAllocation)
		if e != nil {
			return e
		}
		for _, volume := range volumes {
			owned[volume] = true
		}
	}
	return nil
}
