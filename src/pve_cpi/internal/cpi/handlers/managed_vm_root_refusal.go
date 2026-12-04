package handlers

import (
	"encoding/json"
	"errors"
	"strings"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
)

// rootSubmissionOutcome says what the CPI knows about a VM root creation
// request that failed before PVE handed back a task.
type rootSubmissionOutcome string

const (
	// rootSubmissionNotSent is a request the client refused before it sent
	// anything to PVE.
	rootSubmissionNotSent rootSubmissionOutcome = "not_sent"
	// rootSubmissionRefused is PVE's own answer of 400 to 499, other than 408
	// and 429, or exactly 500. qemu-server's clone_vm and create_vm make every
	// check that fails this way before fork_worker, and fork_worker kills a
	// child it forked before the worker body runs when it fails itself, so no
	// task was started.
	rootSubmissionRefused rootSubmissionOutcome = "answered_refusal"
	// rootSubmissionUnknown is every other failure. That covers a timeout, an
	// ended context, a transport error, a 200 whose body held no UPID, a 408 or
	// a 429, and any status from 501 to 599. A proxy in front of pveproxy can
	// answer 408 or 429 on its own after it has forwarded the request, so
	// neither proves that PVE refused it. pveproxy forwards the request to the
	// URL's node with a 30 second timeout and passes a transport failure back
	// as a 59x, so the remote node may already have forked a worker.
	rootSubmissionUnknown rootSubmissionOutcome = "unknown"
)

// rootSubmissionOperation names root submission evidence among a record's
// verifications. The evidence records every outcome, so the name says
// outcome; a refusal is only one of them. No tagged release wrote an earlier
// name, so the readers match this one only.
const rootSubmissionOperation = "VM root submission outcome"

// rootSubmissionEvidence is what PVE answered when a VM root creation request
// failed while its step was still planned. It is stored as the payload of a
// Verification that is Complete and has every verified flag false, so it
// informs and never proves: no journal rule and no cleanup or decision path
// counts it as ownership or absence.
type rootSubmissionEvidence struct {
	Operation    string                `json:"operation"`
	AllocationID string                `json:"allocation_id"`
	Step         string                `json:"step"`
	Call         string                `json:"call"`
	Outcome      rootSubmissionOutcome `json:"outcome"`
	HTTPStatus   int                   `json:"http_status,omitempty"`
	// Message is the first line of the error the call failed with, cut to a
	// bounded length by boundedCause. It carries PVE's own text, so it may
	// echo values from the request, such as a storage or VM name. Root clone
	// and create parameters carry no credentials, and the journal directory
	// is private to the CPI user.
	Message string `json:"message,omitempty"`
}

// rootSubmissionRefusalStatus reports whether status is one that PVE gives
// only before it starts a clone or create task, which is 400 to 499 or
// exactly 500. It leaves out 408 and 429, because a proxy in front of
// pveproxy can send either after it has forwarded the request.
func rootSubmissionRefusalStatus(status int) bool {
	if status == 408 || status == 429 {
		return false
	}
	return status >= 400 && status <= 499 || status == 500
}

// classifyRootSubmissionFailure sorts the error a VM root creation call
// failed with, and returns the HTTP status only for an answered refusal.
func classifyRootSubmissionFailure(err error) (rootSubmissionOutcome, int) {
	if err == nil {
		return rootSubmissionUnknown, 0
	}
	if errors.Is(err, pve.ErrMutationNotAttempted) {
		return rootSubmissionNotSent, 0
	}
	if status, answered := pve.AnsweredStatus(err); answered && rootSubmissionRefusalStatus(status) {
		return rootSubmissionRefused, status
	}
	return rootSubmissionUnknown, 0
}

// rootSubmissionStepOpen reports whether step is a VM root creation step that
// never reached a task: it is planned, has no UPID, and names no volume.
func rootSubmissionStepOpen(step aj.Step) bool {
	return (step.Kind == "vm."+managedVMCallClone || step.Kind == "vm."+managedVMCallCreate) &&
		step.State == aj.Planned && step.UPID == "" && len(step.VolIDs) == 0
}

// rootSubmissionVerification builds the evidence for a root creation call
// that failed with err while step stepID of record was still planned with no
// UPID. It returns false when the call is not a root creation, when the step
// is gone, has moved on, or belongs to an earlier attempt, and when the record
// is a retained generation. The guard's Failed hook also runs when its After
// hook fails, and once After has recorded the UPID a task exists, so a
// submitted step records nothing. A failure of After before it recorded a UPID
// carries no HTTP status, so it is classified unknown.
func rootSubmissionVerification(record aj.Record, call ManagedAllocationMutation, stepID string,
	err error) (aj.Verification, bool) {
	if err == nil || !managedVMRootCall(call) || record.State == aj.VMDeletedRetained {
		return aj.Verification{}, false
	}
	method := call.Service + "." + call.Method
	step, found := recordStep(record, stepID)
	if !found || step.Attempt != record.ActiveAttempt() || step.Kind != "vm."+method || !rootSubmissionStepOpen(step) {
		return aj.Verification{}, false
	}
	outcome, status := classifyRootSubmissionFailure(err)
	evidence := rootSubmissionEvidence{
		Operation: rootSubmissionOperation, AllocationID: record.ID, Step: stepID, Call: method,
		Outcome: outcome, HTTPStatus: status, Message: boundedCause{err}.Error(),
	}
	id, payload, encodeErr := aj.VerificationEvidence(evidence)
	if encodeErr != nil {
		return aj.Verification{}, false
	}
	return aj.Verification{EvidenceID: id, EvidenceJSON: payload, Complete: true}, true
}

// rootSubmissionRefusal returns the answered refusal recorded for step stepID
// of record, and true only when the record proves, by its own evidence, that
// PVE refused that root creation request before it started a task. That needs
// the step to be a planned root step with no UPID and no volume, and every
// root submission verification for the step to be informational, to name this
// record and the step's call, and to hold outcome answered_refusal with a
// status that rootSubmissionRefusalStatus admits, which is 400 to 499 other
// than 408 and 429, or exactly 500. Any other root submission evidence for
// the step withdraws the refusal. It accepts any 500, so no path that settles
// a step reads it: the retry and the cleanup read rootSubmissionSettles,
// which accepts a 500 only for a known pre-fork refusal.
func rootSubmissionRefusal(record aj.Record, stepID string) (rootSubmissionEvidence, bool) {
	return rootSubmissionQualifying(record, stepID, false)
}

// rootSubmissionSettles is rootSubmissionRefusal that also accepts outcome
// not_sent with no status, because the client returned that outcome before the
// request left the CPI, and that accepts a 500 only when its message is a
// known pre-fork refusal. It returns the latest qualifying evidence, and true
// only when every root submission verification for the step qualifies. This
// is the evidence that lets a same-agent retry or an operator cleanup settle
// the step without waiting out the quiet period.
func rootSubmissionSettles(record aj.Record, stepID string) (rootSubmissionEvidence, bool) {
	return rootSubmissionQualifying(record, stepID, true)
}

// rootSubmissionPreForkMessages are the texts qemu-server dies with before it
// forks the clone or create worker, which pveproxy returns as a 500.
var rootSubmissionPreForkMessages = []string{
	"VM is locked",
	"unable to find configuration file",
	"config file already exists",
}

// rootSubmissionPreForkRefusal reports whether message, as recorded, holds one
// of rootSubmissionPreForkMessages. The match is case-sensitive.
func rootSubmissionPreForkRefusal(message string) bool {
	for _, known := range rootSubmissionPreForkMessages {
		if strings.Contains(message, known) {
			return true
		}
	}
	return false
}

// rootSubmissionQualifying holds the rule both accessors share. settling
// admits outcome not_sent with no status beside answered_refusal, and admits a
// 500 only with a known pre-fork message.
func rootSubmissionQualifying(record aj.Record, stepID string, settling bool) (rootSubmissionEvidence, bool) {
	step, found := recordStep(record, stepID)
	if !found || !rootSubmissionStepOpen(step) {
		return rootSubmissionEvidence{}, false
	}
	var refusal rootSubmissionEvidence
	matched := false
	for _, v := range record.Verifications {
		var evidence rootSubmissionEvidence
		if json.Unmarshal([]byte(v.EvidenceJSON), &evidence) != nil || evidence.Operation != rootSubmissionOperation {
			continue
		}
		if evidence.Step != stepID {
			continue
		}
		informational := v.Complete && !v.OwnershipVerified && !v.VMAbsenceVerified && !v.AbsenceVerified &&
			!v.ArtifactDispositionVerified
		refused := evidence.Outcome == rootSubmissionRefused && rootSubmissionRefusalStatus(evidence.HTTPStatus)
		if refused && settling && evidence.HTTPStatus == 500 {
			// A reverse proxy or load balancer in front of pveproxy can answer
			// 500 on its own, before PVE sees the request or after pveproxy
			// forwarded it, and a clone could then start after we settle. So
			// settling trusts a 500 only when its message is one of PVE's own
			// refusals raised before the task forks.
			refused = rootSubmissionPreForkRefusal(evidence.Message)
		}
		notSent := settling && evidence.Outcome == rootSubmissionNotSent && evidence.HTTPStatus == 0
		if !informational || evidence.AllocationID != record.ID || "vm."+evidence.Call != step.Kind ||
			!refused && !notSent {
			return rootSubmissionEvidence{}, false
		}
		refusal, matched = evidence, true
	}
	return refusal, matched
}
