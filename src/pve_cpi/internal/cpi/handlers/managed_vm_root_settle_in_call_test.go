package handlers

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/jsonrpc"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	sdkerrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// directorMaxVMCreateTries is the Director's default max_vm_create_tries.
const directorMaxVMCreateTries = 5

// wireVMCreationFailed and wireCloudError are the class names the Director
// matches in bosh-director's external_cpi.rb.
const (
	wireVMCreationFailed = "Bosh::Clouds::VMCreationFailed"
	wireCloudError       = "Bosh::Clouds::CloudError"
)

// qualifyingRootRefusals are the root failures whose evidence lets the
// failing call settle the attempt itself.
func qualifyingRootRefusals() []struct {
	name string
	err  error
} {
	return []struct {
		name string
		err  error
	}{
		{"answered 500 locked", &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}},
		{"answered 403", &sdkerrors.PermissionError{
			APIError: sdkerrors.APIError{HTTPCode: 403, Message: "Permission check failed"},
		}},
		{"not sent", fmt.Errorf("client refused before sending: %w", pve.ErrMutationNotAttempted)},
	}
}

// directorRetries models the Director's create loop in create_vm_step.rb
// after its first create_vm answered first. The loop keeps one agent ID and
// sends create_vm again only when the answer is VMCreationFailed with
// ok_to_retry set, up to max_vm_create_tries calls in all. It returns every
// answer after the first.
func (c *retryRootCase) directorRetries(t *testing.T, first *jsonrpc.Response) []*jsonrpc.Response {
	t.Helper()
	var answers []*jsonrpc.Response
	last := first
	for count := 1; last.Error != nil; count++ {
		if last.Error.Type != wireVMCreationFailed || !last.Error.OkToRetry || count >= directorMaxVMCreateTries {
			break
		}
		last = c.dispatchCreate(t)
		answers = append(answers, last)
	}
	return answers
}

// generations returns every record of the case's agent, oldest first by
// creation time.
func (c *retryRootCase) generations(t *testing.T) []aj.Record {
	t.Helper()
	records, err := c.journal.List()
	if err != nil {
		t.Fatal(err)
	}
	var out []aj.Record
	for index := range records {
		if records[index].Kind == "vm" && records[index].AgentID == "entry-agent" {
			out = append(out, records[index])
		}
	}
	slices.SortFunc(out, func(a, b aj.Record) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// requireAttemptsClosedUnsubmitted fails unless every attempt of record is
// closed with no submission verified by the own-tasks absence proof, and its
// steps charge nothing.
func requireAttemptsClosedUnsubmitted(t *testing.T, record aj.Record, attempts int) {
	t.Helper()
	if len(record.Attempts) != attempts {
		t.Fatalf("record has %d attempts, want %d", len(record.Attempts), attempts)
	}
	for number := range attempts {
		completion := record.Attempts[number].Completion
		if completion == nil || !completion.NoSubmissionVerified || !completion.AbsenceVerified ||
			!strings.Contains(completion.EvidenceJSON, `"task_scope":"root_request_tasks_absent"`) {
			t.Fatalf("attempt %d not closed as unsubmitted: %+v", number, completion)
		}
		requireRootChargesReleased(t, record, number)
	}
}

// With no fallback budget, the call whose root PVE refused proves absence
// itself, closes the attempt, finalizes the generation to cleaned, and
// answers VMCreationFailed with ok_to_retry set. The Director's own retry
// then creates the VM in a new generation.
func TestCreateVMSettlesRefusedRootInCallWithNoBudget(t *testing.T) {
	for _, tc := range qualifyingRootRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetryRootCase(t, nil, tc.err)
			first := c.dispatchCreate(t)
			if first.Error == nil || first.Error.Type != wireVMCreationFailed || !first.Error.OkToRetry {
				t.Fatalf("first answer = %+v, want VMCreationFailed with ok_to_retry", first.Error)
			}
			for _, part := range finalizedRootText {
				if !strings.Contains(first.Error.Message, part) {
					t.Fatalf("message %q does not say %q", first.Error.Message, part)
				}
			}
			records := c.generations(t)
			if len(records) != 1 {
				t.Fatalf("%d generations after the first call", len(records))
			}
			settled := records[0]
			if settled.State != aj.Cleaned || StorageAllocationCharging(settled.State) ||
				!strings.Contains(first.Error.Message, settled.ID) {
				t.Fatalf("generation %s = %s, want cleaned and named", settled.ID, settled.State)
			}
			requireAttemptsClosedUnsubmitted(t, settled, 1)
			vmid := settled.Steps[0].Target.VMID
			if !slices.Contains(c.client.taskReads, fmt.Sprintf("n1/%d", vmid)) || c.client.haReads == 0 {
				t.Fatalf("the call skipped the task or HA read: tasks %v ha %d", c.client.taskReads, c.client.haReads)
			}
			if c.client.creates != 0 || c.client.rootCalls != 1 {
				t.Fatalf("creates=%d roots=%d after the first call", c.client.creates, c.client.rootCalls)
			}

			answers := c.directorRetries(t, first)
			if len(answers) != 1 || answers[0].Error != nil {
				t.Fatalf("the Director's retry did not create the VM: %+v", answers)
			}
			records = c.generations(t)
			if len(records) != 2 || records[1].ID == settled.ID || records[1].State != aj.ReadyToReturn {
				t.Fatalf("the retry did not create a new generation: %+v", records)
			}
			if c.client.creates != 1 || c.client.rootCalls != 2 {
				t.Fatalf("creates=%d roots=%d after the retry", c.client.creates, c.client.rootCalls)
			}
		})
	}
}

// With a fallback budget, the call whose root PVE refused settles the
// attempt itself and creates the VM on a fresh VMID in the same call.
func TestCreateVMSettlesRefusedRootInCallWithFallback(t *testing.T) {
	for _, tc := range qualifyingRootRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			one := 1
			c := newRetryRootCase(t, &one, tc.err)
			resp := c.dispatchCreate(t)
			if resp.Error != nil {
				t.Fatalf("the call did not settle the refused root and continue: %+v", resp.Error)
			}
			raw, ok := resp.Result.(json.RawMessage)
			var values []any
			if !ok || json.Unmarshal(raw, &values) != nil || len(values) == 0 {
				t.Fatalf("unexpected result %v", resp.Result)
			}
			vmid, err := returnedVMID(values[0])
			if err != nil {
				t.Fatal(err)
			}
			record := c.record(t)
			if record.State != aj.ReadyToReturn {
				t.Fatalf("record = %s, want ready_to_return", record.State)
			}
			requireAttemptsClosedUnsubmitted(t, aj.Record{Attempts: record.Attempts[:1], Steps: record.Steps}, 1)
			if len(record.Attempts) != 2 || record.Attempts[1].Completion != nil {
				t.Fatalf("attempts = %+v, want the second one open", record.Attempts)
			}
			first := -1
			for _, step := range record.Steps {
				if step.Attempt == 0 {
					first = step.Target.VMID
				}
			}
			if first < 0 || vmid == first || (vmid != 8000 && vmid != 8001) {
				t.Fatalf("second attempt reused or left the range: first %d returned %d", first, vmid)
			}
			if c.client.creates != 1 || c.client.rootCalls != 2 {
				t.Fatalf("creates=%d roots=%d", c.client.creates, c.client.rootCalls)
			}
		})
	}
}

// A root failure with no qualifying evidence keeps today's answer on every
// budget: a CloudError the Director does not retry, the record left for an
// operator in reconciliation_required, and no absence reads.
func TestCreateVMKeepsUnqualifiedRootFailureForOperator(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"bare 500", &sdkerrors.APIError{HTTPCode: 500, Message: "Internal Server Error"}},
		{"502", &sdkerrors.APIError{HTTPCode: 502, Message: "Bad Gateway"}},
	} {
		for _, fallback := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s fallback %d", tc.name, fallback), func(t *testing.T) {
				c := newRetryRootCase(t, &fallback, tc.err)
				resp := c.dispatchCreate(t)
				if resp.Error == nil || resp.Error.Type != wireCloudError || resp.Error.OkToRetry {
					t.Fatalf("answer = %+v, want a CloudError without ok_to_retry", resp.Error)
				}
				record := c.record(t)
				if record.State != aj.ReconciliationRequired || len(record.Steps) != 1 ||
					record.Steps[0].State != aj.Planned || managedVMAttemptClosed(record) {
					t.Fatalf("record = %s with %+v", record.State, record.Attempts)
				}
				if len(c.client.taskReads) != 0 || c.client.haReads != 0 {
					t.Fatalf("an unqualified failure read PVE for absence: tasks %v ha %d",
						c.client.taskReads, c.client.haReads)
				}
				if c.client.creates != 0 || c.client.rootCalls != 1 {
					t.Fatalf("creates=%d roots=%d", c.client.creates, c.client.rootCalls)
				}
			})
		}
	}
}

// A qualifying refusal whose absence proof fails in the call keeps today's
// answer: a CloudError the Director does not retry, with the attempt left
// open and its charges held in reconciliation_required.
func TestCreateVMKeepsRootRefusalWhenInCallProofFails(t *testing.T) {
	for _, fallback := range []int{0, 1} {
		t.Run(fmt.Sprintf("fallback %d", fallback), func(t *testing.T) {
			c := newRetryRootCase(t, &fallback, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
			c.client.haPresent = true
			resp := c.dispatchCreate(t)
			if resp.Error == nil || resp.Error.Type != wireCloudError || resp.Error.OkToRetry {
				t.Fatalf("answer = %+v, want a CloudError without ok_to_retry", resp.Error)
			}
			record := c.record(t)
			if record.State != aj.ReconciliationRequired || managedVMAttemptClosed(record) {
				t.Fatalf("record = %s with %+v", record.State, record.Attempts)
			}
			for _, charge := range record.Steps[0].Charges {
				if charge.OutstandingBytes == 0 {
					t.Fatalf("a failed proof released the root charge: %+v", charge)
				}
			}
			if c.client.haReads == 0 || c.client.creates != 0 || c.client.rootCalls != 1 {
				t.Fatalf("ha=%d creates=%d roots=%d", c.client.haReads, c.client.creates, c.client.rootCalls)
			}
		})
	}
}

// When every allowed attempt's root is refused, the call settles each one
// and finalizes on the last, and the Director's retry creates the VM fresh.
func TestCreateVMFinalizesWhenEveryRootAttemptIsRefused(t *testing.T) {
	one := 1
	c := newRetryRootCase(t, &one,
		&sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"},
		&sdkerrors.PermissionError{APIError: sdkerrors.APIError{HTTPCode: 403, Message: "Permission check failed"}})
	first := c.dispatchCreate(t)
	if first.Error == nil || first.Error.Type != wireVMCreationFailed || !first.Error.OkToRetry {
		t.Fatalf("first answer = %+v, want VMCreationFailed with ok_to_retry", first.Error)
	}
	records := c.generations(t)
	if len(records) != 1 || records[0].State != aj.Cleaned {
		t.Fatalf("generations = %+v, want one cleaned", records)
	}
	requireAttemptsClosedUnsubmitted(t, records[0], 2)
	if c.client.rootCalls != 2 || c.client.creates != 0 {
		t.Fatalf("creates=%d roots=%d", c.client.creates, c.client.rootCalls)
	}
	answers := c.directorRetries(t, first)
	if len(answers) != 1 || answers[0].Error != nil || c.client.creates != 1 {
		t.Fatalf("the Director's retry did not create the VM: %+v", answers)
	}
}

// A record whose first root PVE refused and whose second root failed with no
// qualifying evidence charges its siblings only for the second attempt's
// plan, because the closed first attempt released its root charge.
func TestCreateVMSettledRootChargesSiblingsOnce(t *testing.T) {
	one := 1
	c := newRetryRootCase(t, &one,
		&sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"},
		&sdkerrors.APIError{HTTPCode: 502, Message: "Bad Gateway"})
	resp := c.dispatchCreate(t)
	if resp.Error == nil || resp.Error.Type != wireCloudError || resp.Error.OkToRetry {
		t.Fatalf("answer = %+v, want a CloudError without ok_to_retry", resp.Error)
	}
	record := c.record(t)
	if record.State != aj.ReconciliationRequired || !StorageAllocationCharging(record.State) ||
		len(record.Attempts) != 2 || record.Attempts[1].Completion != nil {
		t.Fatalf("record = %s with %+v", record.State, record.Attempts)
	}
	requireRootChargesReleased(t, record, 0)
	plan, err := activeStorageAllocationPlan(record)
	if err != nil {
		t.Fatal(err)
	}
	member, domain := map[string]uint64{}, map[string]uint64{}
	if err := addSiblingRecordBytes(member, domain, record, plan, time.Now()); err != nil {
		t.Fatal(err)
	}
	want := map[string]uint64{}
	for _, charge := range plan.Charges {
		want[charge.CapacityKey] += charge.Charge.Bytes
	}
	if !maps.Equal(member, want) {
		t.Fatalf("siblings are charged %v, want only the active plan's %v", member, want)
	}
}

// The finalize error is definite and retriable when the resume path builds
// it too, so a later retry of a record an earlier build left open gets the
// same answer.
func TestFinalizeUnsubmittedRootErrorIsRetriable(t *testing.T) {
	c := retryRootFixture(t, nil, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
	resp := c.dispatchCreate(t)
	if resp.Error == nil || resp.Error.Type != wireVMCreationFailed || !resp.Error.OkToRetry {
		t.Fatalf("resume answer = %+v, want VMCreationFailed with ok_to_retry", resp.Error)
	}
	if got := c.recordByID(t); got.State != aj.Cleaned {
		t.Fatalf("record = %s, want cleaned", got.State)
	}
}
