package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
)

func beginManagedVMRetry(ctx context.Context, deps Deps, parsed *createVMParsedArgs, selection *StoragePlacementSelection, handle *aj.Handle, next *managedVMPlan, proof aj.Verification) (*managedVMAllocation, error) {
	parsed.storagePlan = next.plan
	// create_vm settles the cluster stamp and token before the journal
	// resume, so a retry it reaches through the resume has them, and the
	// closed attempt's VM never reached the Director, so that token is a
	// fresh one. A caller that reaches the retry without them settles them
	// here, because without them the replacement VM would carry neither tag
	// and get a bare CID whatever vm_cid_format says.
	if parsed.clusterStamp == "" || parsed.cidToken == "" {
		if err := resolveCreateStamp(ctx, deps, parsed, deps.Log(ctx)); err != nil {
			return nil, err
		}
	}
	shape, err := buildVMShapeForNode(ctx, deps, parsed, next.plan.Node)
	if err != nil {
		return nil, err
	}
	next.plan.VMExecution, err = freezeManagedVMExecution(deps.Config, shape)
	if err != nil {
		return nil, err
	}
	intent, err := storageJournalIntent("create_vm", nil, selection, next.inventory, next.plan)
	if err != nil {
		return nil, err
	}
	original := handle.Record().Intent
	intent.IntentFingerprint = original.IntentFingerprint
	previous, err := activeStorageAllocationPlan(handle.Record())
	if err != nil {
		return nil, err
	}
	if previous.VMExecution == nil || previous.VMExecution.MaxAttempts <= handle.Record().ActiveAttempt()+1 {
		return nil, fmt.Errorf("frozen VM attempt budget exhausted")
	}
	executionMatch, err := managedVMExecutionFingerprintMatches(deps.Config, previous.VMExecution.InputFingerprint)
	if err != nil {
		return nil, err
	}
	if !executionMatch {
		return nil, fmt.Errorf("frozen VM execution inputs changed; no replacement allocated")
	}
	next.plan.VMExecution.MaxAttempts = previous.VMExecution.MaxAttempts
	intent.Plan, err = json.Marshal(next.plan)
	if err != nil {
		return nil, err
	}
	frozenMatch, err := storageJournalFrozenInputsMatch(original.FrozenInputsFingerprint, selection, next.inventory, next.plan)
	if err != nil {
		return nil, err
	}
	if intent.IntentFingerprint != original.IntentFingerprint || intent.PolicyFingerprint != original.PolicyFingerprint || !frozenMatch {
		return nil, fmt.Errorf("retry policy or frozen membership changed; no replacement allocated")
	}
	// The journal requires every attempt to repeat the fingerprint the record
	// was opened with, which is in the snake_case form when 0.10.0 through
	// 0.10.2 opened it, so the attempt carries the stored value.
	intent.FrozenInputsFingerprint = original.FrozenInputsFingerprint
	attempt := aj.AttemptPlan{Version: aj.AttemptVersion, PolicyFingerprint: intent.PolicyFingerprint, FrozenInputsFingerprint: intent.FrozenInputsFingerprint, PlanVersion: intent.PlanVersion, Plan: intent.Plan}
	if err := handle.BeginAttempt(attempt, aj.AttemptVerification{Verification: proof, OutcomesKnown: true}); err != nil {
		return nil, err
	}
	return newManagedVMAllocation(deps, parsed, shape, next, handle)
}

func managedVMAttemptClosed(record aj.Record) bool {
	return len(record.Attempts) > 0 && record.Attempts[len(record.Attempts)-1].Completion != nil
}
func proveManagedVMAttemptAbsent(ctx context.Context, deps Deps, journal *aj.Journal, record aj.Record) (aj.Verification, error) {
	nodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return aj.Verification{}, err
	}
	audit, err := AuditStorageAllocations(ctx, deps, journal, nodes)
	if err != nil {
		return aj.Verification{}, err
	}
	if err := storageAuditGateError(ctx, deps, "create_vm retry", audit, storageAuditGateAll); err != nil {
		return aj.Verification{}, err
	}
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID == record.ID {
			return aj.Verification{}, fmt.Errorf("closed VM attempt still has remote allocation evidence")
		}
	}
	proof, err := storageAllocationVerification(audit, map[string]any{"operation": "VM retry admission", "allocation_id": record.ID})
	if err != nil {
		return proof, err
	}
	proof.AbsenceVerified = true
	proof.VMAbsenceVerified = true
	proof.ArtifactDispositionVerified = true
	return proof, nil
}
func runManagedVMWithRetries(ctx context.Context, deps Deps, journal *aj.Journal, parsed *createVMParsedArgs, selection *StoragePlacementSelection, m *managedVMAllocation, observed *managedVMObservation) (any, error) {
	for {
		result, err := m.execute(ctx, observed)
		if err == nil {
			deps.recordStoragePlacement(ctx, selection, "allocation")
			return result, nil
		}
		if isManagedDiskProtectionPending(err) {
			// The VM is placed and working, and only a persistent disk's
			// parker protection is open. A fallback attempt exists for
			// placement failures and a rollback would throw a good VM away,
			// so the error goes back as it is on every attempt, and the
			// Director's retry resumes this generation.
			return nil, err
		}
		// A failed held-VMID read stops the attempt before the VMID pick, so
		// it sent nothing to PVE. A rollback and a fallback attempt would spend
		// the budget on an attempt that changed nothing, and the next attempt
		// would read the same journal, so the error goes back as it is.
		var heldRead heldVMIDReadFailure
		if errors.As(err, &heldRead) {
			return nil, err
		}
		descriptor := m.prepared.plan.VMExecution
		lastAttempt := descriptor == nil || descriptor.MaxAttempts <= m.handle.Record().ActiveAttempt()+1
		// A snapshot that blocks a persistent disk's deferred park sits on
		// the VM that holds the disk, and no other placement clears it. So it
		// ends the generation the way the last attempt does, without a
		// fallback attempt. A settled refusal can still carry PVE's own
		// retriable text instead of the permanent class, so the marker counts
		// as well.
		var refused *diskReturnedAfterSnapshotRefusal
		snapshotBlocked := cpierrors.IsType(err, cpierrors.TypeSnapshotBlocked) || errors.As(err, &refused)
		if lastAttempt || snapshotBlocked || deps.Config.KeepFailedVMsEnabled() {
			// keep_failed_vms asks us to keep the VM, so the error goes back
			// with it in place and the next try resumes the generation.
			if isDiskReturnedUnchanged(err) && !deps.Config.KeepFailedVMsEnabled() {
				return nil, rollbackManagedVMAfterLockTimeout(ctx, deps, journal, m.handle, err)
			}
			return nil, err
		}
		proof, cleanupErr := rollbackManagedVMAttempt(ctx, deps, journal, m.handle)
		if cleanupErr != nil {
			return nil, managedVMRollbackError(ctx, deps, m.handle, err, cleanupErr)
		}
		if cleanupErr := m.handle.CompleteAttempt(aj.AttemptVerification{Verification: proof, OutcomesKnown: true}); cleanupErr != nil {
			return nil, cleanupErr
		}
		parsed.storagePlan = nil
		parsed.storageRuntime = nil
		// The re-plan charges the same in-flight siblings a first placement
		// charges, so a fallback attempt does not pile onto a share a peer
		// claimed while this attempt was running. Our own record is excluded,
		// which leaves the retry free to return to the share it already holds.
		siblings, replanErr := journal.List()
		if replanErr != nil {
			return nil, replanErr
		}
		next, replanErr := prepareManagedVMPlan(ctx, deps, parsed, selection, siblings, m.handle.Record().ID)
		if replanErr != nil {
			return nil, managedVMPlanCPIError(replanErr)
		}
		proof, replanErr = proveManagedVMAttemptAbsent(ctx, deps, journal, m.handle.Record())
		if replanErr != nil {
			return nil, replanErr
		}
		runtime, replanErr := beginManagedVMRetry(ctx, deps, parsed, selection, m.handle, next, proof)
		if replanErr != nil {
			return nil, replanErr
		}
		m = runtime
		observed = nil
		deps.recordStoragePlacement(ctx, selection, "fallback")
	}
}

// rollbackManagedVMAfterLockTimeout ends a create_vm whose persistent disk
// came back unchanged, with one of the markers isDiskReturnedUnchanged reads,
// on the generation's last attempt. The disk waited out another request's
// parker lock, its detach tail stopped before it changed the source VM, or a
// snapshot on the VM holding it stopped the deferred park the attach resumed.
// The last of these ends the generation on any attempt, because no fallback
// placement clears the snapshot. The attempt's VM exists, and any disk
// attached before the failure is still attached to it. If the error went back
// with the VM in place, a later deploy under a new agent ID would orphan that
// VM and strand those disks on it. So we dispose of the attempt first, which
// preserves every attached disk and destroys the VM, and then close the
// generation. Only then does the error go back, and the Director's retry
// under the same agent ID starts a new generation and builds a fresh VM. The
// error carries the Definite mark, because the rollback settled the
// generation, and the deadline must not trade the attempt's own answer, such
// as a permanent snapshot refusal, for its retriable timeout.
func rollbackManagedVMAfterLockTimeout(ctx context.Context, deps Deps, journal *aj.Journal, handle *aj.Handle, attemptErr error) error {
	proof, err := rollbackManagedVMAttempt(ctx, deps, journal, handle)
	if err != nil {
		return managedVMRollbackError(ctx, deps, handle, attemptErr, err)
	}
	if err := closeDisposedManagedVM(handle, proof); err != nil {
		// The VM is gone, but the generation still reads as a create in
		// progress. A retry cannot resume it, so it needs an operator.
		uncertain := storageAllocationUncertain(handle, "VM create rollback closure")
		deps.recordStorageReconciliation(ctx, "required")
		return errors.Join(uncertain, err, attemptErr)
	}
	// The rollback settled the generation, so the attempt's error is our
	// answer even when the rollback finished after the request's deadline.
	// A snapshot refusal stays permanent, and the Director doesn't rebuild a
	// VM that meets the same snapshot on every try.
	return cpierrors.MarkDefinite(attemptErr)
}

// managedVMRollbackError joins a failed rollback onto the attempt's own error.
// A rollback that failed after its disposal was admitted has left the
// generation requiring reconciliation, and that error leads, so the Director
// reads a failure it must not retry rather than the attempt's retriable one. A
// rollback refused before its disposal began has left the attempt's VM and
// generation as they were, and the attempt's error keeps its place, so a retry
// under the same agent ID resumes that generation.
func managedVMRollbackError(ctx context.Context, deps Deps, handle *aj.Handle, attemptErr, rollbackErr error) error {
	if handle.Record().State != aj.ReconciliationRequired {
		return errors.Join(attemptErr, rollbackErr)
	}
	deps.recordStorageReconciliation(ctx, "required")
	return errors.Join(rollbackErr, attemptErr)
}
