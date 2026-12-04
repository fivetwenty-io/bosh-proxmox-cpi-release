package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/qemu"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/tasks"
	sdkerrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// rootAnswerClient answers the VM root creation call the way a test needs.
// A set err fails the call. A set body answers it with that body and no error,
// which is a 200 whose body may not hold a UPID. With neither set, the call
// goes to the wrapped fixture. A set waitErr fails every task wait.
type rootAnswerClient struct {
	pve.Client
	err        error
	cloneBody  string
	createBody string
	waitErr    error
	rootCalls  int
}

type rootAnswerQEMU struct {
	qemu.Service
	c *rootAnswerClient
}

type rootAnswerNodes struct {
	nodes.Service
	c *rootAnswerClient
}

type rootAnswerTasks struct {
	tasks.Service
	c *rootAnswerClient
}

func (c *rootAnswerClient) QEMU() qemu.Service {
	return &rootAnswerQEMU{Service: c.Client.QEMU(), c: c}
}

func (c *rootAnswerClient) Nodes() nodes.Service {
	return &rootAnswerNodes{Service: c.Client.Nodes(), c: c}
}

func (c *rootAnswerClient) Tasks() tasks.Service {
	return &rootAnswerTasks{Service: c.Client.Tasks(), c: c}
}

func (q *rootAnswerQEMU) Create(ctx context.Context, node string, params map[string]any) (string, error) {
	q.c.rootCalls++
	switch {
	case q.c.err != nil:
		return "", q.c.err
	case q.c.createBody != "":
		return q.c.createBody, nil
	}
	return q.Service.Create(ctx, node, params)
}

func (n *rootAnswerNodes) CreateQemuClone(ctx context.Context, node, vmid string,
	p *nodes.CreateQemuCloneParams) (*nodes.CreateQemuCloneResponse, error) {
	n.c.rootCalls++
	switch {
	case n.c.err != nil:
		return nil, n.c.err
	case n.c.cloneBody != "":
		raw := json.RawMessage(n.c.cloneBody)
		return &raw, nil
	}
	return n.Service.CreateQemuClone(ctx, node, vmid, p)
}

func (s *rootAnswerTasks) Wait(ctx context.Context, node, upid string, opts *tasks.WaitOptions) (*tasks.Status, error) {
	if s.c.waitErr != nil {
		return nil, s.c.waitErr
	}
	return s.Service.Wait(ctx, node, upid, opts)
}

// rootEvidenceCase builds a managed VM allocation over a real journal whose
// PVE client is the fixture behind client.
func rootEvidenceCase(t *testing.T, tc managedVMGuardCase,
	client *rootAnswerClient) (*managedVMAllocation, *aj.Journal) {
	t.Helper()
	m, fixture, _, journal := newManagedVMGuardCase(t, tc)
	client.Client = fixture
	m.deps.PVE = client
	m.guard = nil
	if err := m.newGuard(); err != nil {
		t.Fatal(err)
	}
	return m, journal
}

// rootCaseName names a guard case by its root mechanism.
func rootCaseName(tc managedVMGuardCase) string {
	if tc.clone {
		return "clone"
	}
	return "create"
}

// rootRootStep returns the record's only root step.
func rootRootStep(t *testing.T, record aj.Record) aj.Step {
	t.Helper()
	var found []aj.Step
	for i := range record.Steps {
		if record.Steps[i].Kind == "vm."+managedVMCallClone || record.Steps[i].Kind == "vm."+managedVMCallCreate {
			found = append(found, record.Steps[i])
		}
	}
	if len(found) != 1 {
		t.Fatalf("record holds %d root steps, want 1: %+v", len(found), record.Steps)
	}
	return found[0]
}

// rootEvidenceVerifications returns the record's verifications that carry
// root submission evidence, decoded.
func rootEvidenceVerifications(t *testing.T, record aj.Record) ([]aj.Verification, []rootSubmissionEvidence) {
	t.Helper()
	var verifications []aj.Verification
	var evidence []rootSubmissionEvidence
	for _, v := range record.Verifications {
		var decoded rootSubmissionEvidence
		if json.Unmarshal([]byte(v.EvidenceJSON), &decoded) != nil || decoded.Operation != rootSubmissionOperation {
			continue
		}
		verifications = append(verifications, v)
		evidence = append(evidence, decoded)
	}
	return verifications, evidence
}

// checkRootFailureRecord checks what every root failure leaves: a record in
// reconciliation_required whose root step is still planned with every charge
// outstanding, and a Definite cloud error that is not retriable.
func checkRootFailureRecord(t *testing.T, m *managedVMAllocation, err error) (aj.Record, aj.Step) {
	t.Helper()
	if err == nil {
		t.Fatal("root creation failure returned no error")
	}
	var typed *cpierrors.Error
	if !errors.As(err, &typed) || !cpierrors.IsType(err, cpierrors.TypeCloud) || typed.OkToRetry() ||
		!cpierrors.IsDefinite(err) {
		t.Fatalf("error lost its type or marks: %#v", err)
	}
	const phase = "requires reconciliation at VM root creation; no alternate allocation was attempted"
	if !strings.Contains(err.Error(), phase) {
		t.Fatalf("error %q lost the uncertain message", err)
	}
	record := m.handle.Record()
	if record.State != aj.ReconciliationRequired || record.Reason != rootFailureReason {
		t.Fatalf("record = %s, %q", record.State, record.Reason)
	}
	step := rootRootStep(t, record)
	if step.ID != "attempt-0-step-0" {
		t.Fatalf("root step = %s, want attempt-0-step-0", step.ID)
	}
	if len(step.Charges) == 0 {
		t.Fatal("root step lost its charges")
	}
	for _, charge := range step.Charges {
		if charge.AcquiredBytes != 0 || charge.OutstandingBytes != charge.PlannedBytes || charge.PlannedBytes <= 0 {
			t.Fatalf("root charge changed: %+v", charge)
		}
	}
	return record, step
}

// checkRootEvidence checks that record carries exactly one root submission
// verification for step, and that it is informational only.
func checkRootEvidence(t *testing.T, record aj.Record, step aj.Step, call string,
	outcome rootSubmissionOutcome, status int, message string) {
	t.Helper()
	verifications, evidence := rootEvidenceVerifications(t, record)
	if len(evidence) != 1 {
		t.Fatalf("record carries %d root submission verifications, want 1: %+v", len(evidence), record.Verifications)
	}
	v, e := verifications[0], evidence[0]
	if v != record.Verifications[len(record.Verifications)-1] {
		t.Fatal("root submission evidence is not the record's last verification")
	}
	if !v.Complete || v.OwnershipVerified || v.VMAbsenceVerified || v.AbsenceVerified || v.ArtifactDispositionVerified {
		t.Fatalf("root submission verification flags = %+v, want complete and nothing verified", v)
	}
	id, payload, err := aj.VerificationEvidence(json.RawMessage(v.EvidenceJSON))
	if err != nil || id != v.EvidenceID || payload != v.EvidenceJSON {
		t.Fatalf("evidence payload is not canonical or does not match its ID: %v", err)
	}
	if e.AllocationID != record.ID || e.Step != step.ID || e.Call != call || e.Outcome != outcome ||
		e.HTTPStatus != status {
		t.Fatalf("evidence = %+v, want allocation %s step %s call %s outcome %s status %d",
			e, record.ID, step.ID, call, outcome, status)
	}
	if message != "" && !strings.Contains(e.Message, message) {
		t.Fatalf("evidence message %q lacks %q", e.Message, message)
	}
	if strings.ContainsRune(e.Message, '\n') || len(e.Message) > storageAllocationUncertainCauseMaxBytes {
		t.Fatalf("evidence message is not bounded: %q", e.Message)
	}
}

var rootCases = []managedVMGuardCase{{clone: true}, {}}

const rootFailureReason = "outcome requires reconciliation at VM root creation"

func TestManagedVMRootAnsweredRefusalRecordsEvidence(t *testing.T) {
	const missing = "unable to find configuration file for VM 9000 on node 'pve-a'"
	const locked = "VM is locked (migrate)"
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"locked for migration", &sdkerrors.APIError{HTTPCode: 500, Message: locked}, 500, locked},
		{"missing template config", &sdkerrors.APIError{HTTPCode: 500, Message: missing}, 500, missing},
		{"wrapped by the client", fmt.Errorf("API request failed: %w",
			&sdkerrors.APIError{HTTPCode: 500, Message: locked}), 500, locked},
		{"forbidden", &sdkerrors.PermissionError{APIError: sdkerrors.APIError{HTTPCode: 403,
			Message: "Permission check failed (/vms/9000, VM.Clone)"}}, 403, "Permission check failed"},
	} {
		for _, root := range rootCases {
			t.Run(tc.name+"/"+rootCaseName(root), func(t *testing.T) {
				client := &rootAnswerClient{err: tc.err}
				m, _ := rootEvidenceCase(t, root, client)
				_, err := m.execute(context.Background(), nil)
				record, step := checkRootFailureRecord(t, m, err)
				if client.rootCalls != 1 {
					t.Fatalf("root calls = %d, want 1", client.rootCalls)
				}
				if step.State != aj.Planned || step.UPID != "" {
					t.Fatalf("root step = %s %q, want planned with no UPID", step.State, step.UPID)
				}
				call := strings.TrimPrefix(step.Kind, "vm.")
				checkRootEvidence(t, record, step, call, rootSubmissionRefused, tc.status, tc.message)
			})
		}
	}
}

func TestManagedVMRootParameterRefusalRecordsEvidence(t *testing.T) {
	const text = "parameter verification failed. (storage: storage 'fast' does not support content-type 'images')"
	for _, err := range []error{
		&sdkerrors.ParameterError{APIError: sdkerrors.APIError{HTTPCode: 400, Message: text}},
		&sdkerrors.APIError{HTTPCode: 400, Message: text},
	} {
		for _, root := range rootCases {
			t.Run(fmt.Sprintf("%T/%s", err, rootCaseName(root)), func(t *testing.T) {
				m, _ := rootEvidenceCase(t, root, &rootAnswerClient{err: err})
				_, execErr := m.execute(context.Background(), nil)
				record, step := checkRootFailureRecord(t, m, execErr)
				checkRootEvidence(t, record, step, strings.TrimPrefix(step.Kind, "vm."), rootSubmissionRefused, 400,
					"parameter verification failed")
			})
		}
	}
}

func TestManagedVMRootUnansweredFailureRecordsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"context deadline", fmt.Errorf("API request failed: %w", context.DeadlineExceeded)},
		{"canceled context", fmt.Errorf("API request failed: %w", context.Canceled)},
		{"500 after the deadline", fmt.Errorf("%w: %w", context.DeadlineExceeded,
			&sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})},
		{"sdk timeout", &sdkerrors.TimeoutError{Operation: "POST /nodes/pve-a/qemu/9000/clone", Duration: "30s"}},
		{"transport error", &sdkerrors.ConnectionError{Host: "pve-a", Port: 8006, Message: "connection reset by peer"}},
		{"plain error", errors.New("connection lost")},
		{"408", &sdkerrors.APIError{HTTPCode: 408, Message: "Request Timeout"}},
		{"429", &sdkerrors.APIError{HTTPCode: 429, Message: "Too Many Requests"}},
		{"501", &sdkerrors.APIError{HTTPCode: 501, Message: "Not Implemented"}},
		{"502", &sdkerrors.APIError{HTTPCode: 502, Message: "Bad Gateway"}},
		{"503", &sdkerrors.APIError{HTTPCode: 503, Message: "Service Unavailable"}},
		{"504", &sdkerrors.APIError{HTTPCode: 504, Message: "Gateway Timeout"}},
		{"595", &sdkerrors.APIError{HTTPCode: 595, Message: "Connection refused"}},
		{"596", &sdkerrors.APIError{HTTPCode: 596, Message: "Connection timed out"}},
		{"599", &sdkerrors.APIError{HTTPCode: 599, Message: "Too many redirections"}},
		{"200 envelope failure", sdkerrors.NewEnvelopeError(200, "clone failed", nil)},
	} {
		for _, root := range rootCases {
			t.Run(tc.name+"/"+rootCaseName(root), func(t *testing.T) {
				m, _ := rootEvidenceCase(t, root, &rootAnswerClient{err: tc.err})
				_, err := m.execute(context.Background(), nil)
				record, step := checkRootFailureRecord(t, m, err)
				checkRootEvidence(t, record, step, strings.TrimPrefix(step.Kind, "vm."), rootSubmissionUnknown, 0, "")
				if _, ok := rootSubmissionRefusal(record, step.ID); ok {
					t.Fatal("an unanswered failure reads as an answered refusal")
				}
			})
		}
	}
}

func TestManagedVMRootNotSentRecordsNotSent(t *testing.T) {
	for _, root := range rootCases {
		t.Run(rootCaseName(root), func(t *testing.T) {
			cause := fmt.Errorf("client refused before sending: %w", pve.ErrMutationNotAttempted)
			m, _ := rootEvidenceCase(t, root, &rootAnswerClient{err: cause})
			_, err := m.execute(context.Background(), nil)
			record, step := checkRootFailureRecord(t, m, err)
			checkRootEvidence(t, record, step, strings.TrimPrefix(step.Kind, "vm."), rootSubmissionNotSent, 0,
				"client refused before sending")
			if _, ok := rootSubmissionRefusal(record, step.ID); ok {
				t.Fatal("a request the client never sent reads as an answered refusal")
			}
		})
	}
}

func TestManagedVMRootAfterHookFailureRecordsNothing(t *testing.T) {
	// The task wait fails with a status PVE answered, so only the step's
	// submitted state keeps it out of the evidence.
	waitErr := &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}
	for _, root := range rootCases {
		t.Run(rootCaseName(root), func(t *testing.T) {
			m, _ := rootEvidenceCase(t, root, &rootAnswerClient{waitErr: waitErr})
			_, err := m.execute(context.Background(), nil)
			if err == nil || !cpierrors.IsDefinite(err) {
				t.Fatalf("failed task wait returned %v, want a Definite error", err)
			}
			record := m.handle.Record()
			if record.State != aj.ReconciliationRequired {
				t.Fatalf("record state = %s", record.State)
			}
			step := rootRootStep(t, record)
			if step.State != aj.Submitted || step.UPID == "" {
				t.Fatalf("root step = %s %q, want submitted with its UPID", step.State, step.UPID)
			}
			if _, evidence := rootEvidenceVerifications(t, record); len(evidence) != 0 {
				t.Fatalf("submitted root step recorded evidence: %+v", evidence)
			}
			if len(record.Verifications) != 0 {
				t.Fatalf("record gained verifications: %+v", record.Verifications)
			}
		})
	}
}

func TestManagedVMRootUndecodableAnswerRecordsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client *rootAnswerClient
		root   managedVMGuardCase
	}{
		{"clone object body", &rootAnswerClient{cloneBody: `{"unexpected":true}`}, managedVMGuardCase{clone: true}},
		{"clone non-UPID string", &rootAnswerClient{cloneBody: `"queued"`}, managedVMGuardCase{clone: true}},
		{"create non-UPID string", &rootAnswerClient{createBody: "queued"}, managedVMGuardCase{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := rootEvidenceCase(t, tc.root, tc.client)
			_, err := m.execute(context.Background(), nil)
			record, step := checkRootFailureRecord(t, m, err)
			if step.State != aj.Planned || step.UPID != "" {
				t.Fatalf("root step = %s %q, want planned with no UPID", step.State, step.UPID)
			}
			checkRootEvidence(t, record, step, strings.TrimPrefix(step.Kind, "vm."), rootSubmissionUnknown, 0, "")
		})
	}
}

func TestManagedVMRootRefusedBeforeSendRecordsNothing(t *testing.T) {
	client := &rootAnswerClient{err: errors.New("must not be sent")}
	m, _ := rootEvidenceCase(t, managedVMGuardCase{}, client)
	m.shape.vmStorage = "elsewhere"
	_, err := m.execute(context.Background(), nil)
	if err == nil || !cpierrors.IsDefinite(err) {
		t.Fatalf("refused root creation returned %v", err)
	}
	if client.rootCalls != 0 {
		t.Fatalf("root calls = %d, want 0", client.rootCalls)
	}
	if _, evidence := rootEvidenceVerifications(t, m.handle.Record()); len(evidence) != 0 {
		t.Fatalf("a root the guard never ran recorded evidence: %+v", evidence)
	}
}

// requireRootEvidenceStored fails unless the journal accepted the write and
// reads it back as valid.
func requireRootEvidenceStored(t *testing.T, journal *aj.Journal, record aj.Record) {
	t.Helper()
	stored, err := journal.List()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(stored, func(r aj.Record) bool { return r.ID == record.ID })
	if index < 0 || !reflect.DeepEqual(stored[index].Verifications, record.Verifications) ||
		stored[index].State != aj.ReconciliationRequired {
		t.Fatalf("stored record does not keep the evidence: %+v", stored)
	}
}

// requireRootEvidenceKeepsReconciliation fails when the record can leave
// reconciliation_required on the strength of evidence it already holds.
func requireRootEvidenceKeepsReconciliation(t *testing.T, m *managedVMAllocation) {
	t.Helper()
	next := m.handle.Record()
	next.State = aj.Planned
	next.Reason = ""
	if err := m.handle.Save(next); !errors.Is(err, aj.ErrReconciliationRequired) {
		t.Fatalf("save out of reconciliation = %v, want ErrReconciliationRequired", err)
	}
}

// requireRootEvidenceStripped returns record without its root submission
// evidence, and fails when exactly one verification is not removed.
func requireRootEvidenceStripped(t *testing.T, record aj.Record) aj.Record {
	t.Helper()
	bare := record
	bare.Verifications = slices.DeleteFunc(slices.Clone(record.Verifications), func(v aj.Verification) bool {
		return strings.Contains(v.EvidenceJSON, rootSubmissionOperation)
	})
	if len(bare.Verifications) != len(record.Verifications)-1 {
		t.Fatal("test could not strip the evidence")
	}
	return bare
}

// requireRootEvidenceAdmitsNothing fails when any proof reader reads rec's
// root evidence as more than information.
func requireRootEvidenceAdmitsNothing(t *testing.T, rec aj.Record, step aj.Step) {
	t.Helper()
	if managedVMDisposalAdmitted(rec) {
		t.Fatal("evidence admits a VM disposal")
	}
	if cleanupVMDeletionAdmittedMove(rec, step.Target.VMID, step.Target.Node) {
		t.Fatal("evidence admits a VM move")
	}
	if cleanupPriorVMVolumeOwnership(rec, step, "fast:vm-101-disk-0") {
		t.Fatal("evidence proves volume ownership")
	}
	if cleanupPendingVMAllocation(step, rec) || storageDecisionClosedAttemptStepSettled(rec, step) {
		t.Fatal("evidence settles the root step")
	}
}

// TestRootSubmissionEvidenceIsOnlyInformational records an answered refusal
// and shows that the journal keeps it through a reload, and that it settles
// nothing. The journal still refuses to move the record out of
// reconciliation_required on it, and cleanup admission and every reader of
// prior proof answer as they do without it.
func TestRootSubmissionEvidenceIsOnlyInformational(t *testing.T) {
	for _, root := range rootCases {
		t.Run(rootCaseName(root), func(t *testing.T) {
			cause := &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}
			m, journal := rootEvidenceCase(t, root, &rootAnswerClient{err: cause})
			_, err := m.execute(context.Background(), nil)
			record, step := checkRootFailureRecord(t, m, err)
			if _, ok := rootSubmissionRefusal(record, step.ID); !ok {
				t.Fatal("recorded refusal is not readable")
			}

			requireRootEvidenceStored(t, journal, record)
			requireRootEvidenceKeepsReconciliation(t, m)
			bare := requireRootEvidenceStripped(t, record)
			for _, rec := range []aj.Record{record, bare} {
				requireRootEvidenceAdmitsNothing(t, rec, step)
			}
			decision := cleanupAttestedDecision(record.ID)
			_, withProof, withErr := admitStorageCleanupSettlement(context.Background(), m.deps, record, decision, nil)
			_, bareProof, bareErr := admitStorageCleanupSettlement(context.Background(), m.deps, bare, decision, nil)
			if fmt.Sprint(withErr) != fmt.Sprint(bareErr) || !reflect.DeepEqual(withProof, bareProof) {
				t.Fatalf("cleanup admission differs with evidence: %v %+v, without: %v %+v",
					withErr, withProof, bareErr, bareProof)
			}
		})
	}
}

// TestUncertainEvidenceRefusedStillMovesRecord offers evidence the journal
// refuses, a verification with no evidence ID. The record still moves to
// reconciliation_required in a write without it, and the error is the one a
// failure without evidence gives.
func TestUncertainEvidenceRefusedStillMovesRecord(t *testing.T) {
	m, _ := rootEvidenceCase(t, managedVMGuardCase{clone: true}, &rootAnswerClient{})
	before := len(m.handle.Record().Verifications)
	cause := &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}
	err := storageAllocationUncertainEvidence(m.handle, "VM root creation", cause, &aj.Verification{Complete: true})
	if err == nil || !cpierrors.IsDefinite(err) || strings.Contains(err.Error(), "journal persistence also failed") {
		t.Fatalf("error = %v, want the Definite uncertain error with the record saved", err)
	}
	record := m.handle.Record()
	if record.State != aj.ReconciliationRequired || record.Reason != rootFailureReason {
		t.Fatalf("record = %s, %q", record.State, record.Reason)
	}
	if len(record.Verifications) != before {
		t.Fatalf("refused evidence was kept: %+v", record.Verifications)
	}
}

func TestClassifyRootSubmissionFailure(t *testing.T) {
	for status := 400; status <= 599; status++ {
		outcome, got := classifyRootSubmissionFailure(&sdkerrors.APIError{HTTPCode: status, Message: "answer"})
		// A proxy can answer 408 or 429 after it has forwarded the request,
		// so neither is a refusal we trust.
		refused := status <= 499 && status != 408 && status != 429 || status == 500
		switch {
		case refused && (outcome != rootSubmissionRefused || got != status):
			t.Errorf("status %d = %s %d, want answered_refusal %d", status, outcome, got, status)
		case !refused && (outcome != rootSubmissionUnknown || got != 0):
			t.Errorf("status %d = %s %d, want unknown 0", status, outcome, got)
		}
	}
	for _, err := range []error{
		nil,
		&sdkerrors.APIError{HTTPCode: 200, Message: "ok"},
		&sdkerrors.APIError{HTTPCode: 302, Message: "moved"},
		fmt.Errorf("%w: %w", context.Canceled, &sdkerrors.APIError{HTTPCode: 403, Message: "denied"}),
	} {
		if outcome, status := classifyRootSubmissionFailure(err); outcome != rootSubmissionUnknown || status != 0 {
			t.Errorf("%v = %s %d, want unknown 0", err, outcome, status)
		}
	}
	notSent := fmt.Errorf("%w: %w", pve.ErrMutationNotAttempted, &sdkerrors.APIError{HTTPCode: 500, Message: "x"})
	if outcome, status := classifyRootSubmissionFailure(notSent); outcome != rootSubmissionNotSent || status != 0 {
		t.Errorf("not attempted = %s %d, want not_sent 0", outcome, status)
	}
}

// TestRootSubmissionRefusalReadsOnlyQualifyingEvidence feeds the accessor
// hand-written records, because a qualifying refusal must name this record,
// a planned root step with no UPID, and a status the ruling admits.
func TestRootSubmissionRefusalReadsOnlyQualifyingEvidence(t *testing.T) {
	m, _ := rootEvidenceCase(t, managedVMGuardCase{clone: true},
		&rootAnswerClient{err: &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}})
	_, err := m.execute(context.Background(), nil)
	record, step := checkRootFailureRecord(t, m, err)
	evidence, ok := rootSubmissionRefusal(record, step.ID)
	if !ok || evidence.HTTPStatus != 500 || evidence.Outcome != rootSubmissionRefused {
		t.Fatalf("rootSubmissionRefusal = %+v, %v", evidence, ok)
	}

	withEvidence := func(edit func(*rootSubmissionEvidence), flags func(*aj.Verification)) aj.Record {
		t.Helper()
		changed := record
		changed.Verifications = slices.Clone(record.Verifications)
		last := &changed.Verifications[len(changed.Verifications)-1]
		var e rootSubmissionEvidence
		if err := json.Unmarshal([]byte(last.EvidenceJSON), &e); err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(&e)
		}
		id, payload, err := aj.VerificationEvidence(e)
		if err != nil {
			t.Fatal(err)
		}
		*last = aj.Verification{EvidenceID: id, EvidenceJSON: payload, Complete: true}
		if flags != nil {
			flags(last)
		}
		return changed
	}
	withStep := func(edit func(*aj.Step)) aj.Record {
		changed := record
		changed.Steps = slices.Clone(record.Steps)
		for i := range changed.Steps {
			if changed.Steps[i].ID == step.ID {
				edit(&changed.Steps[i])
			}
		}
		return changed
	}
	for _, tc := range []struct {
		name   string
		record aj.Record
		step   string
	}{
		{"another step", record, "attempt-0-step-1"},
		{"status 501", withEvidence(func(e *rootSubmissionEvidence) { e.HTTPStatus = 501 }, nil), step.ID},
		{"status 595", withEvidence(func(e *rootSubmissionEvidence) { e.HTTPStatus = 595 }, nil), step.ID},
		{"status 399", withEvidence(func(e *rootSubmissionEvidence) { e.HTTPStatus = 399 }, nil), step.ID},
		{"status 408", withEvidence(func(e *rootSubmissionEvidence) { e.HTTPStatus = 408 }, nil), step.ID},
		{"status 429", withEvidence(func(e *rootSubmissionEvidence) { e.HTTPStatus = 429 }, nil), step.ID},
		{"no status", withEvidence(func(e *rootSubmissionEvidence) { e.HTTPStatus = 0 }, nil), step.ID},
		{"unknown outcome", withEvidence(func(e *rootSubmissionEvidence) {
			e.Outcome = rootSubmissionUnknown
		}, nil), step.ID},
		{"another allocation", withEvidence(func(e *rootSubmissionEvidence) { e.AllocationID = "other" }, nil), step.ID},
		{"another call", withEvidence(func(e *rootSubmissionEvidence) { e.Call = managedVMCallCreate }, nil), step.ID},
		{"verified flag", withEvidence(nil, func(v *aj.Verification) { v.OwnershipVerified = true }), step.ID},
		{"incomplete", withEvidence(nil, func(v *aj.Verification) { v.Complete = false }), step.ID},
		{"submitted step", withStep(func(s *aj.Step) { s.State = aj.Submitted; s.UPID = "UPID:n1:clone" }), step.ID},
		{"planned step with UPID", withStep(func(s *aj.Step) { s.UPID = "UPID:n1:clone" }), step.ID},
		{"step with volumes", withStep(func(s *aj.Step) { s.VolIDs = []string{"fast:vm-101-disk-0"} }), step.ID},
		{"config step kind", withStep(func(s *aj.Step) { s.Kind = "vm." + managedVMCallUpdateConfig }), step.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := rootSubmissionRefusal(tc.record, tc.step); ok {
				t.Fatalf("rootSubmissionRefusal accepted %+v", got)
			}
		})
	}
	// A second, non-qualifying record for the same step outweighs the first.
	twice := record
	twice.Verifications = slices.Clone(record.Verifications)
	second := withEvidence(func(e *rootSubmissionEvidence) { e.Outcome = rootSubmissionUnknown; e.HTTPStatus = 0 }, nil)
	twice.Verifications = append(twice.Verifications, second.Verifications[len(second.Verifications)-1])
	if _, ok := rootSubmissionRefusal(twice, step.ID); ok {
		t.Fatal("an unknown outcome for the same step did not withdraw the refusal")
	}
}
