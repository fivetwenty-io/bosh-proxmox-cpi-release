package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/config"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/cpi"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/jsonrpc"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/cluster"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/qemu"
	sdk "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
	sdkerrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// retryRootClient is the managed create fixture with a root call that fails
// as a test needs, plus the LXC, task, and HA reads the retry's absence proof
// makes, each with a failure knob.
type retryRootClient struct {
	*managedVMEntryClient
	rootErrs  []error
	rootCalls int
	active    map[string][]string
	taskErr   error
	taskReads []string
	lxc       []int
	lxcErr    error
	haPresent bool
	haErr     error
	haReads   int
	// failProofAfterRoot makes every task read fail once a queued root error
	// has been returned, so the failing call's own absence proof refuses and
	// the record stays as the failed root left it.
	failProofAfterRoot bool
}

func (c *retryRootClient) QEMU() qemu.Service {
	inner, _ := c.managedVMEntryClient.QEMU().(*managedVMEntryQEMU)
	return &retryRootQEMU{managedVMEntryQEMU: inner, c: c}
}

func (c *retryRootClient) Nodes() nodes.Service {
	inner, _ := c.managedVMEntryClient.Nodes().(*managedVMEntryNodes)
	return &retryRootNodes{managedVMEntryNodes: inner, c: c}
}

func (c *retryRootClient) Cluster() cluster.Service {
	inner, _ := c.managedVMEntryClient.Cluster().(*managedVMEntryCluster)
	return &retryRootCluster{managedVMEntryCluster: inner, c: c}
}

type retryRootQEMU struct {
	*managedVMEntryQEMU
	c *retryRootClient
}

// Create fails with the next queued error, and goes to the fixture once the
// queue is empty.
func (q *retryRootQEMU) Create(ctx context.Context, node string, params map[string]any) (string, error) {
	q.c.rootCalls++
	if len(q.c.rootErrs) > 0 {
		err := q.c.rootErrs[0]
		q.c.rootErrs = q.c.rootErrs[1:]
		if q.c.failProofAfterRoot {
			q.c.taskErr = errRetryRootProofBlocked
		}
		return "", err
	}
	return q.managedVMEntryQEMU.Create(ctx, node, params)
}

type retryRootNodes struct {
	*managedVMEntryNodes
	c *retryRootClient
}

func (n *retryRootNodes) ListLxc(context.Context, string) (*nodes.ListLxcResponse, error) {
	if n.c.lxcErr != nil {
		return nil, n.c.lxcErr
	}
	rows := nodes.ListLxcResponse{}
	for _, vmid := range n.c.lxc {
		raw, err := json.Marshal(map[string]any{"vmid": vmid, "status": "stopped"})
		if err != nil {
			return nil, err
		}
		rows = append(rows, raw)
	}
	return &rows, nil
}

func (n *retryRootNodes) ListTasks(
	_ context.Context, node string, params *nodes.ListTasksParams,
) (*nodes.ListTasksResponse, error) {
	return activeTaskRows(node, params, n.c.active[node], n.c.taskErr, &n.c.taskReads)
}

type retryRootCluster struct {
	*managedVMEntryCluster
	c *retryRootClient
}

func (r *retryRootCluster) GetHaResources(ctx context.Context, sid string) (*cluster.GetHaResourcesResponse, error) {
	r.c.haReads++
	if r.c.haErr != nil {
		return nil, r.c.haErr
	}
	if r.c.haPresent {
		return &cluster.GetHaResourcesResponse{}, nil
	}
	return r.managedVMEntryCluster.GetHaResources(ctx, sid)
}

// errRetryRootProofBlocked is the task read failure failProofAfterRoot sets.
var errRetryRootProofBlocked = errors.New("task list blocked by the test")

type retryRootCase struct {
	deps       Deps
	client     *retryRootClient
	journal    *aj.Journal
	directory  string
	args       []json.RawMessage
	failed     aj.Record
	dispatcher *cpi.Dispatcher
}

// retryRootFixture builds the case newRetryRootCase builds and runs the first
// create_vm through the dispatcher, with its root call failing with rootErr.
// The task reads fail once the root call has failed, so that call's own
// absence proof refuses. The response must be a CloudError the Director does
// not retry, and the record must keep the failed root step in
// reconciliation_required. The task knob and read counters are reset before
// the case returns.
func retryRootFixture(t *testing.T, fallback *int, rootErr error) *retryRootCase {
	t.Helper()
	c := newRetryRootCase(t, fallback, rootErr)
	c.client.failProofAfterRoot = true
	resp := c.dispatchCreate(t)
	if resp.Error == nil || resp.Error.Type != string(cpierrors.TypeCloud) || resp.Error.OkToRetry {
		t.Fatalf("the first create_vm answered %+v, want a CloudError the Director does not retry", resp.Error)
	}
	c.client.failProofAfterRoot = false
	c.client.taskErr = nil
	c.client.taskReads = nil
	c.client.haReads = 0
	c.failed = c.record(t)
	if c.failed.State != aj.ReconciliationRequired || len(c.failed.Steps) != 1 ||
		c.failed.Steps[0].State != aj.Planned || c.failed.Steps[0].UPID != "" ||
		c.failed.Steps[0].Kind != managedVMStepCreate || c.client.creates != 0 || c.client.rootCalls != 1 {
		t.Fatalf("failed root call left %+v, creates=%d roots=%d", c.failed, c.client.creates, c.client.rootCalls)
	}
	return c
}

// newRetryRootCase builds a managed import create whose VMID range holds
// exactly two IDs, with root calls that fail in turn with rootErrs and then
// succeed. fallback is the placement fallback budget, and nil leaves the
// default of no fallback. It sends no request.
func newRetryRootCase(t *testing.T, fallback *int, rootErrs ...error) *retryRootCase {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.CPIConfig{
		Node: "n1", VMStorage: "a", EphemeralStorageSet: "E",
		StoragePlacementNamespace: "namespace", StorageAllocationJournalDir: directory,
		AgentMode: config.AgentModeNoAgent, StemcellStrategy: config.StemcellStrategyImport,
		Placement: &config.PlacementConfig{FallbackMax: fallback},
		StorageSets: map[string]config.StorageSet{"E": {
			Names:    []string{"a", "b"},
			Strategy: config.StoragePlacementStrategy{Name: "spread", Version: 1},
		}},
	}
	cfg.VMIDRangeStart, cfg.VMIDRangeEnd = 8000, 8001
	enrollment := aj.Enrollment{
		ClusterID: "pve-root-ca-sha256:" + strings.Repeat("ab", 32), AuthorityID: "authority", AuditID: "audit",
		CompleteHistoricalAudit: true, PreviousWriterFenced: true,
	}
	journal, err := aj.Initialize(t.Context(), directory, cfg.StoragePlacementNamespace, enrollment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := journal.Close(); err != nil {
			t.Error(err)
		}
	})
	state := &managedDiskTestState{volumes: map[string]*nodes.GetStorageContentResponse{
		"a:import/stemcell.qcow2": {Size: sdk.PVEInt(1 << 30), Format: "qcow2"},
	}}
	state.configs = map[int]map[string]any{}
	client := &retryRootClient{
		managedVMEntryClient: &managedVMEntryClient{
			diagnosticVMClient: diagnosticVMClient{managedDiskTestPVE{state: state}}, journal: journal,
		},
		rootErrs: rootErrs,
		active:   map[string][]string{},
	}
	args := []json.RawMessage{
		json.RawMessage(`"entry-agent"`), json.RawMessage(`":heavy:a:import/stemcell.qcow2"`),
		json.RawMessage(`{"cpu":1,"ram":1024,"root_disk_size":1024}`), json.RawMessage(`{}`),
		json.RawMessage(`[]`), json.RawMessage(`{}`),
	}
	c := &retryRootCase{
		deps:   Deps{Config: cfg, PVE: client, Logger: log.NewNopLogger()},
		client: client, journal: journal, directory: directory, args: args,
	}
	c.dispatcher = cpi.NewDispatcher(log.NewNopLogger())
	RegisterAll(c.dispatcher, c.deps)
	return c
}

// dispatchCreate sends create_vm through the dispatcher with every handler
// the CPI registers, so the response carries the wire type and retry flag the
// Director reads.
func (c *retryRootCase) dispatchCreate(t *testing.T) *jsonrpc.Response {
	t.Helper()
	return c.dispatcher.Handle(t.Context(), &jsonrpc.Request{
		Method: "create_vm", Arguments: c.args, Context: jsonrpc.Context{RequestID: "retry-root"},
	})
}

func (c *retryRootCase) record(t *testing.T) aj.Record {
	t.Helper()
	record, found, err := c.journal.InspectVM("entry-agent")
	if err != nil || !found {
		t.Fatalf("record not found: %v", err)
	}
	return record
}

func (c *retryRootCase) vmid() int { return c.failed.Steps[0].Target.VMID }

// refuse runs create_vm again and requires a definite, non-retryable cloud
// refusal that names the cleanup command and the step, with the journal and
// PVE left as they were.
func (c *retryRootCase) refuse(t *testing.T, want ...string) string {
	t.Helper()
	before := diagnosticFiles(t, c.directory)
	creates, roots := c.client.creates, c.client.rootCalls
	_, err := createVM(t.Context(), c.deps, c.args)
	if err == nil {
		t.Fatal("create_vm retried a root step without proof")
	}
	var cloud *cpierrors.Error
	if !errors.As(err, &cloud) || cloud.Type() != cpierrors.TypeCloud || cloud.OkToRetry() ||
		!cpierrors.IsDefinite(err) {
		t.Fatalf("refusal is not a definite cloud error: %T %v", err, err)
	}
	text := err.Error()
	t.Log(text)
	for _, part := range append([]string{"attempt-0-step-0", "vm.QEMU.Create"}, want...) {
		if !strings.Contains(text, part) {
			t.Fatalf("refusal %q does not name %q", text, part)
		}
	}
	if !reflect.DeepEqual(before, diagnosticFiles(t, c.directory)) {
		t.Fatal("a refused retry changed the journal")
	}
	if c.client.creates != creates || c.client.rootCalls != roots {
		t.Fatal("a refused retry sent a root call")
	}
	return text
}

func TestManagedVMResumeSettlesAnsweredRootRefusal(t *testing.T) {
	locked := &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"}
	forbidden := &sdkerrors.PermissionError{
		APIError: sdkerrors.APIError{HTTPCode: 403, Message: "Permission check failed"},
	}
	for _, tc := range []struct {
		name    string
		err     error
		outcome rootSubmissionOutcome
	}{
		{"answered 500 locked", locked, rootSubmissionRefused},
		{"answered 403", forbidden, rootSubmissionRefused},
		{"not sent", fmt.Errorf("client refused before sending: %w", pve.ErrMutationNotAttempted),
			rootSubmissionNotSent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := 1
			c := retryRootFixture(t, &one, tc.err)
			if _, ok := rootSubmissionSettles(c.failed, "attempt-0-step-0"); !ok {
				t.Fatal("the failed create did not record settling evidence")
			}
			result, err := createVM(t.Context(), c.deps, c.args)
			if err != nil {
				t.Fatalf("retry did not settle the refused root step: %v", err)
			}
			values, ok := result.([]any)
			if !ok || len(values) == 0 {
				t.Fatalf("unexpected result %v", result)
			}
			vmid, err := returnedVMID(values[0])
			if err != nil {
				t.Fatal(err)
			}
			if vmid == c.vmid() || (vmid != 8000 && vmid != 8001) {
				t.Fatalf("retry reused or left the range: old %d new %d", c.vmid(), vmid)
			}
			if c.client.creates != 1 || c.client.rootCalls != 2 {
				t.Fatalf("creates=%d roots=%d", c.client.creates, c.client.rootCalls)
			}
			record := c.record(t)
			if record.State != aj.ReadyToReturn || len(record.Attempts) != 2 {
				t.Fatalf("record %s with %d attempts", record.State, len(record.Attempts))
			}
			completion := record.Attempts[0].Completion
			if completion == nil || !completion.NoSubmissionVerified || !completion.AbsenceVerified ||
				!strings.Contains(completion.EvidenceJSON, `"task_scope":"root_request_tasks_absent"`) {
				t.Fatalf("first attempt not closed as unsubmitted: %+v", completion)
			}
			requireRootChargesReleased(t, record, 0)
			if !slices.Contains(c.client.taskReads, fmt.Sprintf("n1/%d", c.vmid())) || c.client.haReads == 0 {
				t.Fatalf("retry skipped the task or HA read: tasks %v ha %d", c.client.taskReads, c.client.haReads)
			}
			again, err := createVM(t.Context(), c.deps, c.args)
			if err != nil || !reflect.DeepEqual(again, result) || c.client.creates != 1 {
				t.Fatalf("the settled generation did not resume: %v %v", again, err)
			}
		})
	}
}

func TestManagedVMResumeRefusesWithoutAnsweredRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"answered 500 by a proxy", &sdkerrors.APIError{HTTPCode: 500, Message: "upstream connect error"}},
		{"answered 502", &sdkerrors.APIError{HTTPCode: 502, Message: "Bad Gateway"}},
		{"answered 595", &sdkerrors.APIError{HTTPCode: 595, Message: "Connection refused"}},
		{"transport", errors.New("connection reset by peer")},
		{"deadline", fmt.Errorf("root call: %w", context.DeadlineExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := 1
			c := retryRootFixture(t, &one, tc.err)
			c.refuse(t, "storage-journal cleanup")
			if c.client.haReads != 0 || len(c.client.taskReads) != 0 {
				t.Fatal("a retry with no settling evidence read PVE for absence")
			}
		})
	}
}

// stripRootEvidence rewrites the record file without its root submission
// evidence, which is the shape a release before the evidence existed left.
func (c *retryRootCase) stripRootEvidence(t *testing.T) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(c.directory, "*", "allocation-"+c.failed.ID+".json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("record file: %v %v", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Version int             `json:"version"`
		SHA256  string          `json:"sha256"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Payload))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	kept := []any{}
	verifications, _ := doc["verifications"].([]any)
	for _, v := range verifications {
		entry, _ := v.(map[string]any)
		payload, _ := entry["evidence_json"].(string)
		if !strings.Contains(payload, rootSubmissionOperation) {
			kept = append(kept, v)
		}
	}
	if len(kept) == len(verifications) {
		t.Fatal("the record held no root submission evidence to strip")
	}
	doc["verifications"] = kept
	if envelope.Payload, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(envelope.Payload)
	envelope.SHA256 = hex.EncodeToString(sum[:])
	if raw, err = json.Marshal(envelope); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := rootSubmissionSettles(c.record(t), "attempt-0-step-0"); ok {
		t.Fatal("stripped record still settles")
	}
}

func TestManagedVMResumeRefusesRecordWithoutEvidence(t *testing.T) {
	one := 1
	c := retryRootFixture(t, &one, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
	c.stripRootEvidence(t)
	c.refuse(t, "storage-journal cleanup")
	if c.client.haReads != 0 || len(c.client.taskReads) != 0 {
		t.Fatal("a retry with no evidence read PVE for absence")
	}
}

func TestManagedVMResumeRefusesRootWithRemains(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*retryRootCase)
		want  string
	}{
		{"guest at the VMID", func(c *retryRootCase) {
			c.client.state.configs[c.vmid()] = map[string]any{"name": "stranger"}
		}, ""},
		{"LXC guest at the VMID", func(c *retryRootCase) { c.client.lxc = []int{c.vmid()} }, ""},
		{"volume of the VMID", func(c *retryRootCase) {
			volume := fmt.Sprintf("a:%d/vm-%d-disk-0.qcow2", c.vmid(), c.vmid())
			c.client.state.volumes[volume] = &nodes.GetStorageContentResponse{Size: sdk.PVEInt(1 << 30),
				Format: "qcow2"}
		}, ""},
		{"HA resource", func(c *retryRootCase) { c.client.haPresent = true }, ""},
		{"create task at the VMID", func(c *retryRootCase) {
			c.client.active["n1"] = []string{unsubmittedRootUPID("n1", "qmcreate", fmt.Sprint(c.vmid()))}
		}, "qmcreate"},
		{"task list unreadable", func(c *retryRootCase) { c.client.taskErr = errors.New("backend-secret") }, ""},
		{"LXC list unreadable", func(c *retryRootCase) { c.client.lxcErr = errors.New("backend-secret") }, ""},
		{"QEMU list unreadable", func(c *retryRootCase) {
			c.client.state.guestErr = errors.New("backend-secret")
		}, ""},
		{"HA read failed", func(c *retryRootCase) { c.client.haErr = errors.New("backend-secret") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := 1
			c := retryRootFixture(t, &one, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
			tc.setup(c)
			want := []string{"storage-journal cleanup"}
			if tc.want != "" {
				want = append(want, tc.want)
			}
			text := c.refuse(t, want...)
			if strings.Contains(text, "backend-secret") {
				t.Fatalf("refusal leaked backend text: %s", text)
			}
		})
	}
}

func TestManagedVMResumeNeverSettlesStepWithUPID(t *testing.T) {
	one := 1
	c := retryRootFixture(t, &one, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
	h, err := c.journal.Acquire(t.Context(), c.failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := h.Record()
	record.Steps[0].UPID = fmt.Sprintf("UPID:n1:00001234:00005678:65000000:qmcreate:%d:root@pam:", c.vmid())
	if err := h.Save(record); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	before := diagnosticFiles(t, c.directory)
	if _, err := createVM(t.Context(), c.deps, c.args); err == nil {
		t.Fatal("a retry settled a root step that carries a UPID")
	}
	if !reflect.DeepEqual(before, diagnosticFiles(t, c.directory)) || c.client.creates != 0 ||
		c.client.rootCalls != 1 || c.client.haReads != 0 || len(c.client.taskReads) != 0 {
		t.Fatal("a retry acted on a root step that carries a UPID")
	}
}

// recordByID reads the failed generation by its ID, which still works once
// the generation is closed and InspectVM no longer returns it.
func (c *retryRootCase) recordByID(t *testing.T) aj.Record {
	t.Helper()
	record, err := c.journal.Inspect(c.failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// requireFinalizedFresh checks a retry that settled the failed generation
// with no attempt budget left. The error is a definite retriable one that
// says the Director's retry creates the VM from scratch, the generation is
// cleaned with its attempt closed and its charges released, and the next
// create_vm builds the VM in a new generation.
func (c *retryRootCase) requireFinalizedFresh(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a retry with no attempt budget planned a new attempt")
	}
	requireFinalizedRetriable(t, err, c.failed.ID)
	record := c.recordByID(t)
	if record.State != aj.Cleaned || StorageAllocationCharging(record.State) {
		t.Fatalf("settled generation = %s, want cleaned", record.State)
	}
	if len(record.Attempts) != 1 || record.Attempts[0].Completion == nil ||
		!record.Attempts[0].Completion.NoSubmissionVerified {
		t.Fatalf("the settled attempt was not closed: %+v", record.Attempts)
	}
	requireRootChargesReleased(t, record, 0)
	if c.client.creates != 0 || c.client.rootCalls != 1 {
		t.Fatalf("creates=%d roots=%d", c.client.creates, c.client.rootCalls)
	}
	if _, err := createVM(t.Context(), c.deps, c.args); err != nil {
		t.Fatalf("create_vm after the cleaned generation failed: %v", err)
	}
	fresh := c.record(t)
	if fresh.ID == c.failed.ID || c.client.creates != 1 || c.client.rootCalls != 2 {
		t.Fatalf("create_vm did not start a new generation: %s creates=%d roots=%d",
			fresh.ID, c.client.creates, c.client.rootCalls)
	}
}

// With no fallback budget, the retry settles the refused root attempt with
// the same proof that would admit a new attempt, then finalizes the
// generation to cleaned, because a cleaned generation is closed and the next
// create_vm starts a new one.
func TestManagedVMResumeRootRefusalBudgetExhausted(t *testing.T) {
	c := retryRootFixture(t, nil, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
	_, err := createVM(t.Context(), c.deps, c.args)
	if !slices.Contains(c.client.taskReads, fmt.Sprintf("n1/%d", c.vmid())) || c.client.haReads == 0 {
		t.Fatalf("retry skipped the task or HA read: tasks %v ha %d", c.client.taskReads, c.client.haReads)
	}
	c.requireFinalizedFresh(t, err)
}

// closeWithoutFinalize closes the failed attempt the way a retry does and
// stops before the write that finalizes it, which is the shape a crash
// between the two writes leaves.
func (c *retryRootCase) closeWithoutFinalize(t *testing.T) {
	t.Helper()
	h, err := c.journal.Acquire(t.Context(), c.failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	id, payload, err := aj.VerificationEvidence(map[string]any{
		allocationEvidenceOperationField: unsubmittedRootOperation, "vmid": c.vmid(), "crash": true,
	})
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
	if !cleanupClosedUnsubmittedRoot(closed) {
		t.Fatal("closing left no closed unsubmitted root")
	}
	requireRootChargesReleased(t, closed, 0)
}

// A retry that finds the attempt closed but not finalized proves absence
// again and finalizes, when the record still holds settling evidence.
func TestManagedVMResumeFinalizesClosedRootWithNoBudget(t *testing.T) {
	c := retryRootFixture(t, nil, &sdkerrors.APIError{HTTPCode: 403, Message: "Permission check failed"})
	c.closeWithoutFinalize(t)
	_, err := createVM(t.Context(), c.deps, c.args)
	if !slices.Contains(c.client.taskReads, fmt.Sprintf("n1/%d", c.vmid())) || c.client.haReads == 0 {
		t.Fatalf("retry finalized without proving absence again: tasks %v ha %d",
			c.client.taskReads, c.client.haReads)
	}
	c.requireFinalizedFresh(t, err)
}

// Without settling evidence the retry cannot prove absence itself, so a
// closed attempt with no budget still points at finalize-cleanup.
func TestManagedVMResumeClosedRootWithoutEvidenceNeedsFinalizeCleanup(t *testing.T) {
	c := retryRootFixture(t, nil, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
	c.closeWithoutFinalize(t)
	c.stripRootEvidence(t)
	before := diagnosticFiles(t, c.directory)
	_, err := createVM(t.Context(), c.deps, c.args)
	if err == nil || !strings.Contains(err.Error(), "storage-journal finalize-cleanup") ||
		!strings.Contains(err.Error(), "--allocation-id "+c.failed.ID) || !cpierrors.IsDefinite(err) {
		t.Fatalf("a closed attempt with no evidence did not point at finalize-cleanup: %v", err)
	}
	if !reflect.DeepEqual(before, diagnosticFiles(t, c.directory)) || c.client.rootCalls != 1 ||
		c.client.haReads != 0 || len(c.client.taskReads) != 0 {
		t.Fatal("a refused retry read PVE, changed the journal, or sent a root call")
	}
}

// finalizedRootText is what the finalize error must say: which allocation it
// was, that the CPI marked it cleaned, and that the Director's retry creates
// the VM from scratch.
var finalizedRootText = []string{"marked the allocation cleaned", "This call created no VM",
	"the CPI starts a new allocation and creates the VM from scratch"}

// requireFinalizedRetriable checks the error a finalized unsubmitted root
// returns. It must be definite, so the deadline never rewrites it, and
// retriable, so create_vm answers VMCreationFailed with ok_to_retry set.
func requireFinalizedRetriable(t *testing.T, err error, id string) {
	t.Helper()
	var cloud *cpierrors.Error
	if !errors.As(err, &cloud) || cloud.Type() != cpierrors.TypeRetriableCloud || !cloud.OkToRetry() ||
		!cpierrors.IsDefinite(err) {
		t.Fatalf("result is not a definite retriable error: %T %v", err, err)
	}
	for _, part := range append([]string{id}, finalizedRootText...) {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("error %q does not name %q", err, part)
		}
	}
}
