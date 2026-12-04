package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	sdknodes "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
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

const (
	// unsubmittedRootAllTasks is operator cleanup, whose admission required
	// every node's active task list to be empty. The proof reads every list
	// again after its last cluster read and refuses on any task.
	unsubmittedRootAllTasks unsubmittedRootTaskScope = iota
	// unsubmittedRootOwnTasks is a same-agent retry, which cannot wait for an
	// idle cluster. The proof reads every node's active task list itself and
	// refuses only on a task that could be the root request, and it runs only
	// when the record holds evidence that the request was refused or never
	// sent.
	unsubmittedRootOwnTasks
)

// unsubmittedRootTaskLimit bounds each active task read. A read that returns
// this many rows may have dropped some, so it refuses.
const unsubmittedRootTaskLimit = 500

func (s unsubmittedRootTaskScope) String() string {
	switch s {
	case unsubmittedRootAllTasks:
		return "every_node_active_tasks_empty"
	case unsubmittedRootOwnTasks:
		return "root_request_tasks_absent"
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
	if !cleanupRoleChargesMatchPlan(step, plan, storageRoleRoot) &&
		!(unsubmittedAttemptClosed(record, attempt) && cleanupRoleChargesReleased(step, plan, storageRoleRoot)) {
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

// unsubmittedAttemptClosed reports whether attempt of record is closed with
// proof that none of its steps was submitted.
func unsubmittedAttemptClosed(record aj.Record, attempt int) bool {
	if attempt < 0 || attempt >= len(record.Attempts) {
		return false
	}
	proof := record.Attempts[attempt].Completion
	return proof != nil && proof.NoSubmissionVerified
}

// cleanupRoleChargesReleased reports whether step names exactly the plan's
// charges for role, in any order, with every byte count zero. That is how
// closing an unsubmitted attempt leaves its root step: the step keeps the
// backing and domain it would have charged and gives back the bytes. A
// closed attempt that a build before that release wrote still holds the full
// plan charges, which cleanupRoleChargesMatchPlan accepts.
func cleanupRoleChargesReleased(step aj.Step, plan *StorageAllocationPlan, role string) bool {
	var expected []aj.Charge
	for index := range plan.Charges {
		charge := &plan.Charges[index]
		if charge.Charge.Role == role {
			expected = append(expected, aj.Charge{Backing: charge.CapacityKey, Domain: charge.DomainKey})
		}
	}
	if len(expected) == 0 || len(expected) != len(step.Charges) {
		return false
	}
	for _, charge := range step.Charges {
		index := slices.Index(expected, charge)
		if index < 0 {
			return false
		}
		expected = append(expected[:index], expected[index+1:]...)
	}
	return true
}

// unsubmittedRootQuietUntil returns when record leaves its quiet period and
// whether now is still inside it. It is the one place that decides the quiet
// period. A record whose root step holds evidence that PVE answered the
// request with a refusal, or that the request never left the CPI, has no
// quiet period, because no request of that attempt can still be in flight.
// Nor does a record whose attempt a cleanup already closed with a proof
// observed after the quiet period ended (see unsubmittedRootClosedAfterQuiet).
func unsubmittedRootQuietUntil(record aj.Record, now time.Time) (time.Time, bool) {
	until := record.UpdatedAt.Add(unsubmittedRootQuietPeriod)
	if _, settles := unsubmittedRootSettlingEvidence(record); settles {
		return until, false
	}
	if unsubmittedRootClosedAfterQuiet(record) {
		return until, false
	}
	return until, now.Before(until)
}

// unsubmittedRootClosedAfterQuiet reports whether record is a closed
// unsubmitted root whose closing proof was observed at or after the end of
// the quiet period that applied when the proof ran. The closing write moves
// UpdatedAt but sends nothing to PVE, so it cannot put a root request back in
// flight, and a rerun that finalizes after a stop between the two settlement
// writes need not wait again. The proof must be this record's own absence
// proof for its lone root step, and its quiet period must be the full period
// after the write it was observed against.
func unsubmittedRootClosedAfterQuiet(record aj.Record) bool {
	if !cleanupClosedUnsubmittedRoot(record) {
		return false
	}
	last := len(record.Attempts) - 1
	var step *aj.Step
	for index := range record.Steps {
		if record.Steps[index].Attempt == last {
			step = &record.Steps[index]
		}
	}
	if step == nil {
		return false
	}
	var facts struct {
		Operation       string    `json:"operation"`
		AllocationID    string    `json:"allocation_id"`
		Step            string    `json:"step"`
		VMID            int       `json:"vmid"`
		RecordUpdatedAt time.Time `json:"record_updated_at"`
		QuietUntil      time.Time `json:"quiet_until"`
		ObservedAt      time.Time `json:"observed_at"`
	}
	if json.Unmarshal([]byte(record.Attempts[last].Completion.EvidenceJSON), &facts) != nil {
		return false
	}
	if facts.Operation != unsubmittedRootOperation || facts.AllocationID != record.ID || facts.Step != step.ID ||
		facts.VMID != step.Target.VMID || facts.RecordUpdatedAt.IsZero() {
		return false
	}
	if facts.QuietUntil.Before(facts.RecordUpdatedAt.Add(unsubmittedRootQuietPeriod)) {
		return false
	}
	return !facts.ObservedAt.Before(facts.QuietUntil)
}

// unsubmittedRootSettlingEvidence returns the evidence recorded for the lone
// step of record's last attempt, and true only when rootSubmissionSettles
// accepts it.
func unsubmittedRootSettlingEvidence(record aj.Record) (rootSubmissionEvidence, bool) {
	last := record.ActiveAttempt()
	stepID := ""
	for index := range record.Steps {
		if record.Steps[index].Attempt != last {
			continue
		}
		if stepID != "" {
			return rootSubmissionEvidence{}, false
		}
		stepID = record.Steps[index].ID
	}
	if stepID == "" {
		return rootSubmissionEvidence{}, false
	}
	return rootSubmissionSettles(record, stepID)
}

// unsubmittedRootForeignEvidence reports whether record holds root submission
// evidence that names another allocation, or that names step but another call
// or claims a verified outcome. Such evidence was not written by this record's
// own failure, so neither cleanup nor a retry settles the record.
func unsubmittedRootForeignEvidence(record aj.Record, step aj.Step) bool {
	for _, v := range record.Verifications {
		var evidence rootSubmissionEvidence
		if json.Unmarshal([]byte(v.EvidenceJSON), &evidence) != nil || evidence.Operation != rootSubmissionOperation {
			continue
		}
		if evidence.AllocationID != record.ID {
			return true
		}
		if evidence.Step != step.ID {
			continue
		}
		informational := v.Complete && !v.OwnershipVerified && !v.VMAbsenceVerified && !v.AbsenceVerified &&
			!v.ArtifactDispositionVerified
		if !informational || "vm."+evidence.Call != step.Kind {
			return true
		}
	}
	return false
}

// observeUnsubmittedRootAbsence proves that the root request of step never
// took effect anywhere in the cluster and cannot take effect later. It never
// writes to PVE. The audit must hold no artifact of the record, the record
// must be past its quiet period, no guest may hold the VMID on any node, no
// storage the record could have written may hold a volume of the VMID, and
// no HA resource may name the VM. scope says which tasks the caller already
// ruled out. Under unsubmittedRootOwnTasks the record must hold settling root
// submission evidence, and the proof reads every node's active tasks for one
// that could be the root request before it looks for guests and volumes, so a
// request that finishes between the reads leaves a guest the scan finds. A
// request that starts after that first read may not have made its guest yet,
// so after the HA read the proof reads the task lists again: under
// unsubmittedRootOwnTasks it refuses on a task that could be the root
// request, and under unsubmittedRootAllTasks, whose admission already
// required every node's active list to be empty, it refuses on any task. An
// unreadable list refuses in both scopes.
func observeUnsubmittedRootAbsence(
	ctx context.Context,
	deps Deps,
	record aj.Record,
	step aj.Step,
	nodes []string,
	audit StorageAllocationAudit,
	scope unsubmittedRootTaskScope,
) (aj.Verification, error) {
	if scope != unsubmittedRootAllTasks && scope != unsubmittedRootOwnTasks {
		return aj.Verification{}, storageRefusal("unsubmitted root cleanup task scope is unsupported")
	}
	vmid := step.Target.VMID
	if unsubmittedRootForeignEvidence(record, step) {
		return aj.Verification{}, storageRefusalf(
			"root submission evidence for step %s of VM %d names another allocation or call", step.ID, vmid)
	}
	submission, settles := rootSubmissionSettles(record, step.ID)
	if scope == unsubmittedRootOwnTasks && !settles {
		return aj.Verification{}, storageRefusalf(
			"unsubmitted root step %s of VM %d holds no evidence that PVE refused it or that it was never sent",
			step.ID, vmid)
	}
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
	if scope == unsubmittedRootOwnTasks {
		if err := observeRootRequestTasks(ctx, deps, record, step, nodes); err != nil {
			return aj.Verification{}, err
		}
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
	if err := rereadUnsubmittedRootTasks(ctx, deps, record, step, nodes, scope); err != nil {
		return aj.Verification{}, err
	}
	facts := map[string]any{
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
		"quiet_period_waived":            settles,
	}
	if settles {
		facts["root_submission"] = string(submission.Outcome)
		facts["root_submission_status"] = submission.HTTPStatus
	}
	id, payload, err := aj.VerificationEvidence(facts)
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

// rereadUnsubmittedRootTasks reads the active task lists again after the
// absence proof's guest, storage, and HA reads, so a root request that started
// while those reads ran cannot slip past both task reads and the guest scan.
func rereadUnsubmittedRootTasks(
	ctx context.Context, deps Deps, record aj.Record, step aj.Step, nodes []string, scope unsubmittedRootTaskScope,
) error {
	if scope == unsubmittedRootOwnTasks {
		return observeRootRequestTasks(ctx, deps, record, step, nodes)
	}
	if _, err := pve.ObserveStorageCleanupTasks(ctx, deps.PVE, nodes, nil); err != nil {
		return unsubmittedRootTaskRefusal(step, err)
	}
	return nil
}

// observeRootRequestTasks reads the active task list of every node and refuses
// on a task that could be the root request of step. That is any task whose ID
// is the step's VMID, which covers qmcreate, and for a clone any qmclone task
// whose ID is the template VMID, because PVE files a clone under its source.
// The reads ask PVE to filter, and every row is checked again here in case the
// filter was not applied. An unreadable list, an undecodable row, or a list
// that fills its limit refuses.
func observeRootRequestTasks(ctx context.Context, deps Deps, record aj.Record, step aj.Step, nodes []string) error {
	type taskRead struct {
		vmid int
		kind string
	}
	reads := []taskRead{{vmid: step.Target.VMID}}
	if step.Kind == managedVMStepClone {
		plan, err := activeStorageAllocationPlan(record)
		if err != nil {
			return err
		}
		target, ok := managedVMRoleTarget(plan, storageRoleRoot)
		if !ok || target.Source == nil || target.Source.TemplateVMID <= 0 {
			return storageRefusalf("unsubmitted root step %s names no clone template to check for tasks", step.ID)
		}
		reads = append(reads, taskRead{vmid: target.Source.TemplateVMID, kind: "qmclone"})
	}
	if len(nodes) == 0 {
		return storageRefusalf("unsubmitted root step %s has no cluster nodes to check for tasks", step.ID)
	}
	for _, node := range nodes {
		for _, read := range reads {
			if err := observeNodeRootTasks(ctx, deps, step, node, read.vmid, read.kind); err != nil {
				return err
			}
		}
	}
	return nil
}

// observeNodeRootTasks reads node's active tasks for vmid, of type kind when
// kind is set, and refuses on any that match.
func observeNodeRootTasks(ctx context.Context, deps Deps, step aj.Step, node string, vmid int, kind string) error {
	source, limit, id := "active", int64(unsubmittedRootTaskLimit), int64(vmid)
	params := &sdknodes.ListTasksParams{Source: &source, Vmid: &id, Limit: &limit}
	if kind != "" {
		params.Typefilter = &kind
	}
	resp, err := deps.PVE.Nodes().ListTasks(ctx, node, params)
	if err != nil {
		return storageRefusalf("unsubmitted root step %s could not read the active task list on node %q: %s",
			step.ID, node, pve.DescribeAuditError(pve.WrapError(err)))
	}
	if resp == nil {
		return storageRefusalf("unsubmitted root step %s read no active task list on node %q", step.ID, node)
	}
	if len(*resp) >= unsubmittedRootTaskLimit {
		return storageRefusalf("unsubmitted root step %s found %d or more active tasks on node %q",
			step.ID, unsubmittedRootTaskLimit, node)
	}
	want := strconv.Itoa(vmid)
	for index, raw := range *resp {
		var task struct {
			UPID string `json:"upid"`
			Type string `json:"type"`
			ID   any    `json:"id"`
		}
		if err := json.Unmarshal(raw, &task); err != nil {
			return storageRefusalf("unsubmitted root step %s could not decode active task %d on node %q",
				step.ID, index, node)
		}
		taskID := ""
		switch value := task.ID.(type) {
		case string:
			taskID = value
		case float64:
			taskID = strconv.FormatFloat(value, 'f', -1, 64)
		case nil:
		default:
			return storageRefusalf("unsubmitted root step %s could not decode active task %d on node %q",
				step.ID, index, node)
		}
		if taskID != want || kind != "" && task.Type != kind {
			continue
		}
		return storageRefusalf("unsubmitted root step %s of VM %d found active %s task %s for %s on node %q",
			step.ID, step.Target.VMID, task.Type, task.UPID, describeRootTaskSubject(kind, want), node)
	}
	return nil
}

func describeRootTaskSubject(kind, id string) string {
	if kind == "qmclone" {
		return fmt.Sprintf("template %s", id)
	}
	return fmt.Sprintf("VMID %s", id)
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
// journal saved. The same write releases the root step's charges, because
// nothing of the attempt exists on storage and a later attempt of the record
// charges its own root. The journal checks the attempt's shape again on its
// own. A record whose attempt an earlier cleanup already closed comes back as
// it is.
func closeUnsubmittedRootAttempt(handle *aj.Handle, record aj.Record, proof aj.Verification) (aj.Record, error) {
	if len(record.Attempts) > 0 && record.Attempts[len(record.Attempts)-1].Completion != nil {
		return record, nil
	}
	attempt := aj.AttemptVerification{Verification: proof, NoSubmissionVerified: true, OutcomesKnown: true}
	if err := handle.CompleteUnsubmittedAttempt(attempt); err != nil {
		refusal := storageRefusal(
			"the journal refused to close the unsubmitted root step's attempt with no submission verified")
		return aj.Record{}, errors.Join(refusal, storageDecisionSourceError(err))
	}
	return handle.Record(), nil
}
