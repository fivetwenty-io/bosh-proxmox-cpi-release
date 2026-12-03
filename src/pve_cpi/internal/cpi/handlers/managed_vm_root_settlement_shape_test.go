package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	sdkerrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// withoutRootEvidence returns record with its root submission evidence
// removed, which is the shape a release that wrote no such evidence left.
func withoutRootEvidence(record aj.Record) aj.Record {
	stripped := record
	stripped.Verifications = slices.DeleteFunc(slices.Clone(record.Verifications), func(v aj.Verification) bool {
		var decoded rootSubmissionEvidence
		return json.Unmarshal([]byte(v.EvidenceJSON), &decoded) == nil && decoded.Operation == rootSubmissionOperation
	})
	return stripped
}

// TestGuardWrittenRootFailureSettlesAsUnsubmittedRoot ties the cleanup's
// shape check to the record the managed VM guard really writes when the root
// clone or import fails before PVE hands back a task. The record must pass
// cleanupUnsubmittedRoot with and without the failure-time evidence, the
// journal must accept the closing write with no submission verified, and the
// closed record must finalize to cleaned with its charges released.
func TestGuardWrittenRootFailureSettlesAsUnsubmittedRoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		settles bool
	}{
		{"locked 500", &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}, true},
		{"forbidden", &sdkerrors.PermissionError{APIError: sdkerrors.APIError{HTTPCode: 403,
			Message: "Permission check failed"}}, true},
		{"not sent", fmt.Errorf("client refused before sending: %w", pve.ErrMutationNotAttempted), true},
		{"unanswered 596", &sdkerrors.APIError{HTTPCode: 596, Message: "Connection timed out"}, false},
	} {
		for _, root := range rootCases {
			t.Run(tc.name+"/"+rootCaseName(root), func(t *testing.T) {
				m, _ := rootEvidenceCase(t, root, &rootAnswerClient{err: tc.err})
				_, err := m.execute(context.Background(), nil)
				record, step := checkRootFailureRecord(t, m, err)
				if !cleanupUnsubmittedRoot(step, record) {
					t.Fatalf("the guard's record is not an unsubmitted root: %+v", record)
				}
				if _, ok := managedVMUnsubmittedRootStep(record); !ok {
					t.Fatal("the retry does not find the guard's root step")
				}
				stripped := withoutRootEvidence(record)
				if len(stripped.Verifications) == len(record.Verifications) {
					t.Fatal("the guard recorded no root submission evidence")
				}
				// The evidence records every outcome, so its name must not
				// claim a refusal.
				for _, v := range record.Verifications {
					var decoded rootSubmissionEvidence
					if json.Unmarshal([]byte(v.EvidenceJSON), &decoded) == nil && decoded.Step != "" &&
						decoded.Operation != "VM root submission outcome" {
						t.Fatalf("root evidence is named %q", decoded.Operation)
					}
				}
				if !cleanupUnsubmittedRoot(step, stripped) {
					t.Fatal("the guard's record without its evidence is not an unsubmitted root")
				}
				if _, settles := unsubmittedRootSettlingEvidence(record); settles != tc.settles {
					t.Fatalf("settling evidence = %t, want %t", settles, tc.settles)
				}
				if unsubmittedRootForeignEvidence(record, step) {
					t.Fatal("the guard's own evidence reads as foreign")
				}

				id, payload, err := aj.VerificationEvidence(map[string]any{
					allocationEvidenceOperationField: unsubmittedRootOperation, "vmid": step.Target.VMID,
				})
				if err != nil {
					t.Fatal(err)
				}
				proof := aj.Verification{EvidenceID: id, EvidenceJSON: payload, Complete: true,
					AbsenceVerified: true, VMAbsenceVerified: true, ArtifactDispositionVerified: true}
				closed, err := closeUnsubmittedRootAttempt(m.handle, record, proof)
				if err != nil {
					t.Fatalf("the journal refused to close the guard's root attempt: %v", err)
				}
				if !cleanupClosedUnsubmittedRoot(closed) {
					t.Fatal("the closed guard record is not a closed unsubmitted root")
				}
				final := closed
				final.State = aj.Cleaned
				final.Reason = ""
				id, payload, err = aj.VerificationEvidence(map[string]any{"operation": "finalize", "vmid": step.Target.VMID})
				if err != nil {
					t.Fatal(err)
				}
				final.Verifications = append(final.Verifications, aj.Verification{EvidenceID: id,
					EvidenceJSON: payload, Complete: true, AbsenceVerified: true, ArtifactDispositionVerified: true})
				if err := m.handle.Save(final); err != nil {
					t.Fatalf("the journal refused to finalize the guard's closed record: %v", err)
				}
				if got := m.handle.Record(); got.State != aj.Cleaned || StorageAllocationCharging(got.State) {
					t.Fatalf("finalized record = %s, still charging", got.State)
				}
			})
		}
	}
}
