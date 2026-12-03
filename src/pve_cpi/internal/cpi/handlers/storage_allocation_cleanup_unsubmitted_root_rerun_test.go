package handlers

import (
	"testing"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
)

// TestCleanupUnsubmittedRootRerunKeepsRecordedQuiet covers a cleanup that
// stops between closing the attempt and finalizing. The closing write moves
// the record's UpdatedAt, but the proof it stored already showed the quiet
// period over, and the closing write sent nothing to PVE, so a rerun a minute
// later finalizes without waiting another quiet period.
func TestCleanupUnsubmittedRootRerunKeepsRecordedQuiet(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	ctx := f.ctx(t)
	audit, err := AuditStorageAllocations(ctx, f.deps, f.journal, unsubmittedRootNodes)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := observeUnsubmittedRootAbsence(ctx, f.deps, f.record, f.record.Steps[0], unsubmittedRootNodes, audit,
		unsubmittedRootAllTasks)
	if err != nil {
		t.Fatalf("absence proof refused: %v", err)
	}
	h, err := f.journal.Acquire(t.Context(), f.record.ID)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := closeUnsubmittedRootAttempt(h, h.Record(), proof)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if !cleanupClosedUnsubmittedRoot(closed) {
		t.Fatal("the closing write did not leave a closed unsubmitted root")
	}
	f.record = closed
	f.now = closed.UpdatedAt.Add(time.Minute)
	if _, quiet := unsubmittedRootQuietUntil(closed, f.now); quiet {
		t.Fatal("the closed record waits a second quiet period")
	}
	got, err := f.cleanup(t)
	if err != nil {
		t.Fatalf("rerun after the closing write refused: %s", StorageAllocationDecisionFailure(err))
	}
	requireUnsubmittedRootSettled(t, f, got)
}

// TestCleanupUnsubmittedRootRerunWaitsWithoutRecordedQuiet keeps the quiet
// period for a closed record whose stored proof does not show it over: one
// observed before its quiet period ended, one that shortens the period, and
// one that names another step.
func TestCleanupUnsubmittedRootRerunWaitsWithoutRecordedQuiet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(facts map[string]any, updated time.Time)
	}{
		{"observed inside the quiet period", func(facts map[string]any, updated time.Time) {
			facts["observed_at"] = updated.Add(time.Minute)
		}},
		{"shortened quiet period", func(facts map[string]any, updated time.Time) {
			facts["quiet_until"] = updated.Add(time.Minute)
		}},
		{"another step", func(facts map[string]any, _ time.Time) {
			facts["step"] = "attempt-0-step-9"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			updated := f.record.UpdatedAt
			facts := map[string]any{
				allocationEvidenceOperationField: unsubmittedRootOperation,
				"allocation_id":                  f.record.ID,
				"step":                           f.record.Steps[0].ID,
				"vmid":                           unsubmittedRootVMID,
				"record_updated_at":              updated,
				"quiet_until":                    updated.Add(unsubmittedRootQuietPeriod),
				"observed_at":                    updated.Add(time.Hour),
			}
			tc.change(facts, updated)
			id, payload, err := aj.VerificationEvidence(facts)
			if err != nil {
				t.Fatal(err)
			}
			h, err := f.journal.Acquire(t.Context(), f.record.ID)
			if err != nil {
				t.Fatal(err)
			}
			closed, err := closeUnsubmittedRootAttempt(h, h.Record(), aj.Verification{EvidenceID: id,
				EvidenceJSON: payload, Complete: true, AbsenceVerified: true, VMAbsenceVerified: true,
				ArtifactDispositionVerified: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
			f.record = closed
			f.now = closed.UpdatedAt.Add(time.Minute)
			f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "quiet period")
		})
	}
}
