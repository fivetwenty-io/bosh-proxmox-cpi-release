package handlers

import (
	"context"
	"errors"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
)

// unsubmittedRootQuietPeriod is how long after a record's last write cleanup
// waits before it treats a root request that never returned a task as one PVE
// will never start. It outlasts any proxy or pvedaemon timeout that could hold
// a request the previous writer sent.
const unsubmittedRootQuietPeriod = 15 * time.Minute

// unsubmittedRootOperation names the absence proof in its evidence.
const unsubmittedRootOperation = "unsubmitted root absence"

// unsubmittedRootTaskScope says which tasks the absence proof has already
// ruled out before it runs.
type unsubmittedRootTaskScope int

// unsubmittedRootAllTasks is operator cleanup, whose admission required every
// node's active task list to be empty, so the proof reads no task list itself.
const unsubmittedRootAllTasks unsubmittedRootTaskScope = iota

func (s unsubmittedRootTaskScope) String() string {
	if s == unsubmittedRootAllTasks {
		return "every_node_active_tasks_empty"
	}
	return "unsupported"
}

// cleanupUnsubmittedRoot reports whether step is the lone root clone or import
// of record's open attempt and PVE never answered it with a task. The record
// is a VM that never returned a CID, the step is still planned with no UPID,
// no volume, and no acquired bytes, and its target and charges are exactly
// the plan's root. Any other shape keeps today's refusal.
func cleanupUnsubmittedRoot(step aj.Step, record aj.Record) bool {
	if record.Kind != "vm" || record.CID != "" {
		return false
	}
	if record.State != aj.Planned && record.State != aj.ReconciliationRequired {
		return false
	}
	if len(record.Attempts) > 0 && record.Attempts[len(record.Attempts)-1].Completion != nil {
		return false
	}
	return unsubmittedRootStep(step, record, record.ActiveAttempt())
}

// cleanupClosedUnsubmittedRoot reports whether record is the shape a cleanup
// of an unsubmitted root leaves when it stops between its two writes. The last
// attempt is closed with no submission verified, its only step is the planned
// root step cleanupUnsubmittedRoot admits, and no later attempt began.
func cleanupClosedUnsubmittedRoot(record aj.Record) bool {
	if record.Kind != "vm" || record.CID != "" || record.State != aj.ReconciliationRequired {
		return false
	}
	if len(record.Attempts) == 0 {
		return false
	}
	last := len(record.Attempts) - 1
	proof := record.Attempts[last].Completion
	if proof == nil || !proof.NoSubmissionVerified || proof.RetainedArtifacts {
		return false
	}
	if !proof.Complete || !proof.AbsenceVerified || !proof.ArtifactDispositionVerified {
		return false
	}
	for index := range record.Steps {
		if record.Steps[index].Attempt == last {
			return unsubmittedRootStep(record.Steps[index], record, last)
		}
	}
	return false
}

// unsubmittedRootStep reports whether step is the only step of attempt and is
// a planned root clone or import that matches the record's active plan.
func unsubmittedRootStep(step aj.Step, record aj.Record, attempt int) bool {
	if step.Attempt != attempt || step.State != aj.Planned || step.UPID != "" {
		return false
	}
	if len(step.VolIDs) != 0 || len(step.Parameters) != 0 {
		return false
	}
	if step.Target.External || step.Target.IntendedVolume != "" || step.Target.VMID <= 0 || step.Target.Node == "" {
		return false
	}
	if step.Kind != managedVMStepClone && step.Kind != managedVMStepCreate {
		return false
	}
	for index := range record.Steps {
		other := &record.Steps[index]
		if other.Attempt == attempt && other.ID != step.ID {
			return false
		}
	}
	for _, charge := range step.Charges {
		if charge.AcquiredBytes != 0 {
			return false
		}
	}
	plan, err := activeStorageAllocationPlan(record)
	if err != nil || plan.VMExecution == nil {
		return false
	}
	target, ok := managedVMRoleTarget(plan, storageRoleRoot)
	if !ok || target.Source == nil || target.Node != step.Target.Node {
		return false
	}
	if target.StorageID != step.Target.Storage || target.BackingKey != step.Target.Backing {
		return false
	}
	if !cleanupRoleChargesMatchPlan(step, plan, storageRoleRoot) {
		return false
	}
	if step.Kind == managedVMStepCreate {
		return target.Mechanism == "import"
	}
	if target.Mechanism != storageMechanismFullClone && target.Mechanism != storageMechanismLinkedClone {
		return false
	}
	return target.Source.TemplateVMID > 0 && target.Source.Node != ""
}

// unsubmittedRootQuietUntil returns when record leaves its quiet period and
// whether now is still inside it. It is the one place that decides the quiet
// period, so an exemption for a refusal PVE answered at failure time belongs
// here.
func unsubmittedRootQuietUntil(record aj.Record, now time.Time) (time.Time, bool) {
	until := record.UpdatedAt.Add(unsubmittedRootQuietPeriod)
	return until, now.Before(until)
}

// observeUnsubmittedRootAbsence proves that the root request of step never
// took effect anywhere in the cluster and cannot take effect later. It never
// writes to PVE. The audit must hold no artifact of the record, the record
// must be past its quiet period, no guest may hold the VMID on any node, no
// storage the record could have written may hold a volume of the VMID, and
// no HA resource may name the VM. scope says which tasks the caller already
// ruled out, and only unsubmittedRootAllTasks is supported.
func observeUnsubmittedRootAbsence(
	ctx context.Context,
	deps Deps,
	record aj.Record,
	step aj.Step,
	nodes []string,
	audit StorageAllocationAudit,
	scope unsubmittedRootTaskScope,
) (aj.Verification, error) {
	if scope != unsubmittedRootAllTasks {
		return aj.Verification{}, storageRefusal("unsubmitted root cleanup task scope is unsupported")
	}
	vmid := step.Target.VMID
	for _, evidence := range audit.Evidence {
		if evidence.AllocationID == record.ID {
			return aj.Verification{}, storageRefusalf(
				"unsubmitted root step %s of VM %d has allocation artifacts in the audit", step.ID, vmid)
		}
	}
	now := settlementNow(ctx)
	until, quiet := unsubmittedRootQuietUntil(record, now)
	if quiet {
		return aj.Verification{}, storageRefusalf(
			"unsubmitted root step %s of VM %d is inside its quiet period; rerun cleanup at or after %s",
			step.ID, vmid, until.UTC().Format(time.RFC3339))
	}
	if _, err := observePlannedVMAbsence(ctx, deps, record, nodes, vmid); err != nil {
		var refusal *storageRefusalError
		if errors.As(err, &refusal) {
			return aj.Verification{}, storageRefusalf(
				"unsubmitted root step %s of VM %d is not proven absent: %s", step.ID, vmid, refusal.reason)
		}
		return aj.Verification{}, err
	}
	sid := haResourceSid(vmid)
	_, err := deps.PVE.Cluster().GetHaResources(ctx, sid)
	switch {
	case err == nil:
		return aj.Verification{}, storageRefusalf("unsubmitted root step %s found HA resource %s", step.ID, sid)
	case !isHaNotFound(err) && !pve.IsNotFound(err):
		return aj.Verification{}, storageRefusalf(
			"unsubmitted root step %s could not read HA resource %s: %s", step.ID, sid, pve.DescribeAuditError(err))
	}
	id, payload, err := aj.VerificationEvidence(map[string]any{
		allocationEvidenceOperationField: unsubmittedRootOperation,
		"allocation_id":                  record.ID,
		"step":                           step.ID,
		"kind":                           step.Kind,
		"vmid":                           vmid,
		"nodes":                          nodes,
		"task_scope":                     scope.String(),
		"ha_resource":                    sid,
		"record_updated_at":              record.UpdatedAt,
		"quiet_until":                    until,
		"observed_at":                    now,
	})
	if err != nil {
		return aj.Verification{}, err
	}
	return aj.Verification{
		EvidenceID:                  id,
		EvidenceJSON:                payload,
		Complete:                    true,
		AbsenceVerified:             true,
		VMAbsenceVerified:           true,
		ArtifactDispositionVerified: true,
	}, nil
}

// unsubmittedRootTaskRefusal names the reason the task observation for an
// unsubmitted root step failed. Every failure means some node's task list was
// unreadable or busy, so the operator waits for a quiet cluster and reruns.
func unsubmittedRootTaskRefusal(step aj.Step, err error) error {
	return errors.Join(storageRefusalf(
		"unsubmitted root cleanup of step %s requires every cluster node's active task list to be readable, "+
			"with Sys.Audit, and empty; wait for running tasks to finish and rerun", step.ID), err)
}

// closeUnsubmittedRootAttempt closes record's open attempt with proof as a
// verified outcome in which nothing was submitted, and returns the record the
// journal saved. The journal checks the attempt's shape again on its own. A
// record whose attempt an earlier cleanup already closed comes back as it is.
func closeUnsubmittedRootAttempt(handle *aj.Handle, record aj.Record, proof aj.Verification) (aj.Record, error) {
	if len(record.Attempts) > 0 && record.Attempts[len(record.Attempts)-1].Completion != nil {
		return record, nil
	}
	attempt := aj.AttemptVerification{Verification: proof, NoSubmissionVerified: true, OutcomesKnown: true}
	if err := handle.CompleteAttempt(attempt); err != nil {
		refusal := storageRefusal(
			"the journal refused to close the unsubmitted root step's attempt with no submission verified")
		return aj.Record{}, errors.Join(refusal, storageDecisionSourceError(err))
	}
	return handle.Record(), nil
}
