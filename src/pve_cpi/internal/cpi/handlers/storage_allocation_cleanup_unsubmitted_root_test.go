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
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	inv "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/storageinventory"
	sdkcluster "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/cluster"
	cs "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/clusterstorage"
	ns "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
)

// unsubmittedRootNodes are the three members of the fixture cluster. The
// template lives on pve-a, and the plan puts the clone on pve-b.
var unsubmittedRootNodes = []string{"pve-a", "pve-b", "pve-c"}

const (
	unsubmittedRootVMID     = 4242
	unsubmittedRootTemplate = 9000
)

// unsubmittedRootUPID builds a task ID for node of the given type and guest.
func unsubmittedRootUPID(node, kind, id string) string {
	return "UPID:" + node + ":00001234:00005678:65000000:" + kind + ":" + id + ":root@pam:"
}

// unsubmittedRootSecondStep is a planned configuration step that a record
// with more than the lone root step carries beside it.
func unsubmittedRootSecondStep() aj.Step {
	return aj.Step{ID: "attempt-0-step-1", Kind: "vm.Nodes.UpdateQemuConfig", State: aj.Planned}
}

// unsubmittedRootOptions vary the fixture. kind is the root step's kind and
// mechanism the plan's root mechanism. age is how long before the cleanup
// clock the record was last written.
type unsubmittedRootOptions struct {
	kind      string
	mechanism string
	age       time.Duration
}

// unsubmittedRootClient is the fixture's PVE. It wraps the node and cluster
// services to script LXC listings, HA answers, and mutation counts, and it
// answers the task observation the way the real reader does for a node whose
// active list is busy or unreadable.
type unsubmittedRootClient struct {
	*cleanupTaskClient
	nodes           *unsubmittedRootNodeService
	cluster         *unsubmittedRootClusterService
	active          map[string][]string
	taskListFailure map[string]bool
	observedNodes   []string
}

func (c *unsubmittedRootClient) Nodes() ns.Service           { return c.nodes }
func (c *unsubmittedRootClient) Cluster() sdkcluster.Service { return c.cluster }

func (c *unsubmittedRootClient) ObserveStorageTaskSettlement(
	ctx context.Context, nodes, upids []string,
) (pve.StorageTaskSettlementEvidence, error) {
	c.observedNodes = slices.Clone(nodes)
	for _, node := range nodes {
		if c.taskListFailure[node] {
			c.taskCalls++
			return pve.StorageTaskSettlementEvidence{}, errors.New("storage cleanup active task listing unavailable")
		}
		if len(c.active[node]) != 0 {
			c.taskCalls++
			err := errors.New("storage cleanup requires empty active task lists on every observed node")
			return pve.StorageTaskSettlementEvidence{}, err
		}
	}
	return c.cleanupTaskClient.ObserveStorageTaskSettlement(ctx, nodes, upids)
}

type unsubmittedRootNodeService struct {
	ns.Service
	lxc        map[string][]int
	lxcFailure map[string]error
	writes     int
}

func (n *unsubmittedRootNodeService) ListLxc(_ context.Context, node string) (*ns.ListLxcResponse, error) {
	if err := n.lxcFailure[node]; err != nil {
		return nil, err
	}
	rows := ns.ListLxcResponse{}
	for _, vmid := range n.lxc[node] {
		rows = append(rows, json.RawMessage(fmt.Sprintf(`{"vmid":%d}`, vmid)))
	}
	return &rows, nil
}

func (n *unsubmittedRootNodeService) UpdateQemuConfig(
	context.Context, string, string, *ns.UpdateQemuConfigParams,
) error {
	n.writes++
	return errors.New("unexpected configuration write")
}

type unsubmittedRootClusterService struct {
	sdkcluster.Service
	resource *sdkcluster.GetHaResourcesResponse
	failure  error
	reads    []string
	// onRead, when set, runs on each HA read, so a test can change the
	// cluster between the proof's first and last reads.
	onRead func()
}

func (c *unsubmittedRootClusterService) GetHaResources(
	_ context.Context, sid string,
) (*sdkcluster.GetHaResourcesResponse, error) {
	c.reads = append(c.reads, sid)
	if c.onRead != nil {
		c.onRead()
	}
	if c.failure != nil {
		return nil, c.failure
	}
	if c.resource != nil {
		return c.resource, nil
	}
	return nil, fmt.Errorf("no such resource '%s'", sid)
}

type unsubmittedRootFixtureState struct {
	deps    Deps
	journal *aj.Journal
	audit   *allocationAuditClient
	client  *unsubmittedRootClient
	record  aj.Record
	plan    StorageAllocationPlan
	now     time.Time
}

// ctx runs the cleanup against the fixture's clock.
func (f *unsubmittedRootFixtureState) ctx(t *testing.T) context.Context {
	now := f.now
	return WithSettlementClockForTest(t.Context(), func() time.Time { return now })
}

// cleanup runs the operator's cleanup with every attestation.
func (f *unsubmittedRootFixtureState) cleanup(t *testing.T) (aj.Record, error) {
	return f.cleanupWith(t, cleanupAttestedDecision(f.record.ID))
}

func (f *unsubmittedRootFixtureState) cleanupWith(t *testing.T, decision StorageAllocationDecision) (aj.Record, error) {
	return CleanupStorageAllocation(f.ctx(t), f.deps, f.journal, unsubmittedRootNodes, decision)
}

// mutations counts every PVE write the fixture can see.
func (f *unsubmittedRootFixtureState) mutations() int {
	return len(f.audit.destroyed) + len(f.audit.descWrites) + f.audit.moveCalls + f.client.nodes.writes
}

// edit rewrites the fixture's record under its handle and refreshes the
// fixture's copy.
func (f *unsubmittedRootFixtureState) edit(t *testing.T, change func(*aj.Record)) {
	t.Helper()
	h, err := f.journal.Acquire(t.Context(), f.record.ID)
	if err != nil {
		t.Fatal(err)
	}
	record := h.Record()
	change(&record)
	if err = h.Save(record); err != nil {
		t.Fatal(err)
	}
	f.record = h.Record()
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
}

// unsubmittedRootFixture builds the field shape. It is a kind=vm record in
// reconciliation_required with no CID and one attempt that holds one planned
// root step with no UPID. The step charges the plan's root bytes on pve-b's
// fast storage, and the cluster has three nodes with empty guest lists,
// storage listings, and active task lists and no HA resource.
func unsubmittedRootFixture(t *testing.T, opts unsubmittedRootOptions) *unsubmittedRootFixtureState {
	t.Helper()
	if opts.kind == "" {
		opts.kind = managedVMStepClone
	}
	if opts.mechanism == "" {
		opts.mechanism = storageMechanismFullClone
		if opts.kind == managedVMStepCreate {
			opts.mechanism = "import"
		}
	}
	if opts.age == 0 {
		opts.age = 24 * time.Hour
	}
	deps, j, audit := auditFixture(t)
	deps.Config.Node = "pve-a"
	audit.storageRead.definitions = cs.ListStorageResponse{
		json.RawMessage(`{"storage":"fast","type":"dir","path":"/fast","content":"images"}`),
		json.RawMessage(`{"storage":"shared","type":"nfs","server":"nas","export":"/shared",` +
			`"content":"images","shared":1}`),
	}
	audit.clusterRead = &allocationAuditCluster{Service: audit.idFakeClient.Cluster(), members: unsubmittedRootNodes}
	audit.nodesRead.nodeNames = unsubmittedRootNodes
	audit.nodesRead.guestNodes = map[int]string{}
	audit.nodesRead.volumesByNode = map[string][]string{}
	for _, node := range unsubmittedRootNodes {
		audit.nodesRead.volumesByNode[node] = []string{}
	}
	client := &unsubmittedRootClient{
		cleanupTaskClient: &cleanupTaskClient{Client: audit},
		nodes: &unsubmittedRootNodeService{
			Service:    audit.nodesRead,
			lxc:        map[string][]int{},
			lxcFailure: map[string]error{},
		},
		cluster:         &unsubmittedRootClusterService{Service: audit.clusterRead},
		active:          map[string][]string{},
		taskListFailure: map[string]bool{},
	}
	deps.PVE = client

	fast, err := pve.ParseStorageEntry(audit.storageRead.definitions[0])
	if err != nil {
		t.Fatal(err)
	}
	source := &StorageRootSource{
		Node:         "pve-a",
		StorageID:    "fast",
		VolumeID:     "fast:base-9000-disk-0",
		TemplateVMID: unsubmittedRootTemplate,
		VirtualBytes: 1 << 30,
	}
	if opts.mechanism == "import" {
		source = &StorageRootSource{
			Node:         "pve-b",
			StorageID:    "fast",
			VolumeID:     "fast:import/stemcell.qcow2",
			VirtualBytes: 1 << 30,
		}
	}
	root := StoragePlanTarget{
		Role:         storageRoleRoot,
		Node:         "pve-b",
		StorageID:    "fast",
		BackingKey:   fast.BackingKey(),
		VirtualBytes: 1 << 30,
		Mechanism:    opts.mechanism,
		Source:       source,
	}
	plan := StorageAllocationPlan{
		Version: 1, Namespace: "director", AllocationKey: "agent",
		PolicyFingerprint: strings.Repeat("a", 64), Node: "pve-b",
		Definitions: map[string]pve.StorageInfo{"fast": fast},
		Targets:     []StoragePlanTarget{root},
		VMExecution: &StorageVMExecution{Version: 1, Node: "pve-b", RootDevice: "virtio0", DiskFormat: "raw"},
		Charges: []inv.ChargeRecord{{
			Charge: inv.Charge{
				ID: "root", Role: storageRoleRoot, Node: "pve-b", StorageID: "fast", Bytes: 1 << 30,
			},
			CapacityKey: fast.BackingKey(),
		}},
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	intent := aj.Intent{
		IntentFingerprint:       strings.Repeat("b", 64),
		PolicyFingerprint:       plan.PolicyFingerprint,
		FrozenInputsFingerprint: strings.Repeat("c", 64),
		PlanVersion:             1,
		Plan:                    payload,
	}
	h, err := j.AcquireVM(t.Context(), "agent", intent)
	if err != nil {
		t.Fatal(err)
	}
	target := aj.Target{Node: "pve-b", Storage: "fast", Backing: fast.BackingKey(), VMID: unsubmittedRootVMID}
	if _, err = storageMutationIntent(h, opts.kind, target, plan.Charges); err != nil {
		t.Fatal(err)
	}
	record := h.Record()
	record.State = aj.ReconciliationRequired
	record.Reason = "VM root creation failed before PVE started a task"
	if err = h.Save(record); err != nil {
		t.Fatal(err)
	}
	record = h.Record()
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
	return &unsubmittedRootFixtureState{
		deps:    deps,
		journal: j,
		audit:   audit,
		client:  client,
		record:  record,
		plan:    plan,
		now:     record.UpdatedAt.Add(opts.age),
	}
}

// refuseUnchanged runs cleanup, requires a refusal whose CLI text contains
// want, and requires that the journal and PVE are untouched.
func (f *unsubmittedRootFixtureState) refuseUnchanged(
	t *testing.T, decision StorageAllocationDecision, want string,
) string {
	t.Helper()
	before := diagnosticFiles(t, f.deps.Config.StorageAllocationJournalDir)
	_, err := f.cleanupWith(t, decision)
	if err == nil {
		t.Fatal("unsafe unsubmitted root cleanup accepted")
	}
	text := StorageAllocationDecisionFailure(err)
	t.Log(text)
	if !strings.Contains(text, want) {
		t.Fatalf("CLI text = %q, want it to contain %q", text, want)
	}
	if !reflect.DeepEqual(before, diagnosticFiles(t, f.deps.Config.StorageAllocationJournalDir)) {
		t.Fatal("refused cleanup changed the journal")
	}
	if f.mutations() != 0 {
		t.Fatal("refused cleanup sent a PVE mutation")
	}
	return text
}

func requireUnsubmittedRootSettled(t *testing.T, f *unsubmittedRootFixtureState, got aj.Record) {
	t.Helper()
	if got.State != aj.Cleaned || got.CID != "" {
		t.Fatalf("state = %s, want cleaned", got.State)
	}
	if StorageAllocationCharging(got.State) || !StorageAllocationCharging(f.record.State) {
		t.Fatal("cleanup did not release the record's charges")
	}
	if !reflect.DeepEqual(got.Steps, releasedRootSteps(f.record.Steps, 0)) {
		t.Fatalf("cleanup changed the recorded root step beyond releasing its charges: %+v", got.Steps)
	}
	if len(got.Attempts) != 1 || got.Attempts[0].Completion == nil {
		t.Fatalf("attempts = %+v, want one closed attempt", got.Attempts)
	}
	completion := got.Attempts[0].Completion
	if !completion.NoSubmissionVerified || !completion.OutcomesKnown || completion.RetainedArtifacts {
		t.Fatalf("completion = %+v, want no submission and known outcomes", completion)
	}
	absent := completion.Complete && completion.AbsenceVerified && completion.VMAbsenceVerified
	if !absent || !completion.ArtifactDispositionVerified {
		t.Fatalf("completion verification = %+v, want complete absence", completion.Verification)
	}
	evidence := completion.EvidenceJSON
	if !strings.Contains(evidence, `"operation":"unsubmitted root absence"`) ||
		!strings.Contains(evidence, `"vmid":4242`) {
		t.Fatalf("completion evidence = %s", completion.EvidenceJSON)
	}
	last := got.Verifications[len(got.Verifications)-1]
	if !last.Complete || !last.AbsenceVerified || !last.ArtifactDispositionVerified ||
		last.EvidenceID == completion.EvidenceID {
		t.Fatalf("final verification = %+v, want its own complete absence", last)
	}
	if f.mutations() != 0 {
		t.Fatal("cleanup sent a PVE mutation")
	}
	if !slices.Equal(f.client.observedNodes, unsubmittedRootNodes) {
		t.Fatalf("task observation covered %v, want every node", f.client.observedNodes)
	}
	if !slices.Contains(f.client.cluster.reads, "vm:4242") {
		t.Fatal("cleanup never read the VM's HA resource")
	}
	listed := f.audit.nodesRead.listedStorages()
	if !slices.Contains(listed, "pve-c/shared") || !slices.Contains(listed, "pve-b/fast") {
		t.Fatalf("storage scan covered %v, want every node's storages", listed)
	}
}

func TestCleanupUnsubmittedCloneSettlesWhenProvenAbsent(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	step := f.record.Steps[0]
	if f.record.Kind != "vm" || f.record.CID != "" || len(f.record.Steps) != 1 || step.ID != "attempt-0-step-0" ||
		step.Kind != managedVMStepClone || step.State != aj.Planned || step.UPID != "" || len(step.Charges) != 1 {
		t.Fatalf("fixture is not the field shape: %+v", f.record)
	}
	got, err := f.cleanup(t)
	if err != nil {
		t.Fatalf("%s: %v", StorageAllocationDecisionFailure(err), unwrapCleanupTest(err))
	}
	requireUnsubmittedRootSettled(t, f, got)
	linked := unsubmittedRootFixture(t, unsubmittedRootOptions{mechanism: storageMechanismLinkedClone})
	got, err = linked.cleanup(t)
	if err != nil {
		t.Fatalf("linked clone: %s", StorageAllocationDecisionFailure(err))
	}
	requireUnsubmittedRootSettled(t, linked, got)
}

func TestCleanupUnsubmittedImportSettlesWhenProvenAbsent(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{kind: managedVMStepCreate})
	got, err := f.cleanup(t)
	if err != nil {
		t.Fatalf("%s: %v", StorageAllocationDecisionFailure(err), unwrapCleanupTest(err))
	}
	requireUnsubmittedRootSettled(t, f, got)
}

func TestCleanupUnsubmittedRootRequiresAttestations(t *testing.T) {
	for _, flag := range []string{"--previous-writer-fenced", "--remote-tasks-settled", "--authority-id"} {
		t.Run(flag, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			decision := cleanupAttestedDecision(f.record.ID)
			switch flag {
			case "--previous-writer-fenced":
				decision.PreviousWriterFenced = false
			case "--remote-tasks-settled":
				decision.RemoteTasksSettled = false
			case "--authority-id":
				decision.AuthorityID = ""
			}
			text := f.refuseUnchanged(t, decision, "rerun with "+flag)
			if !strings.Contains(text, "attempt-0-step-0") {
				t.Fatalf("CLI text = %q, want the root step named", text)
			}
			if f.client.taskCalls != 0 {
				t.Fatal("cleanup read tasks without attestations")
			}
		})
	}
}

func TestCleanupUnsubmittedRootRefusesGuestAtVMID(t *testing.T) {
	for _, tc := range []struct {
		name, node string
		config     map[string]any
		lxc        bool
	}{
		{name: "QEMU guest on the template node", node: "pve-a", config: map[string]any{"name": "other"}},
		{name: "QEMU guest on the planned node", node: "pve-b", config: map[string]any{"name": "other"}},
		{name: "QEMU guest on a third node", node: "pve-c", config: map[string]any{"name": "other"}},
		{name: "clone still holding its lock", node: "pve-a", config: map[string]any{"lock": "clone"}},
		{name: "LXC guest", node: "pve-c", lxc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			if tc.lxc {
				f.client.nodes.lxc[tc.node] = []int{unsubmittedRootVMID}
			} else {
				f.audit.configs[unsubmittedRootVMID] = tc.config
				f.audit.nodesRead.guestNodes[unsubmittedRootVMID] = tc.node
			}
			f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "4242")
		})
	}
}

func TestCleanupUnsubmittedRootRefusesActiveTask(t *testing.T) {
	for _, tc := range []struct{ name, node, task string }{
		{name: "the clone of the template", node: "pve-a", task: unsubmittedRootUPID("pve-a", "qmclone", "9000")},
		{name: "a migration of the template", node: "pve-c", task: unsubmittedRootUPID("pve-c", "qmigrate", "9000")},
		{name: "an unrelated backup", node: "pve-b", task: unsubmittedRootUPID("pve-b", "vzdump", "101")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			f.client.active[tc.node] = []string{tc.task}
			text := f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "active task list")
			if !strings.Contains(text, "attempt-0-step-0") {
				t.Fatalf("CLI text = %q, want the root step named", text)
			}
		})
	}
}

func TestCleanupUnsubmittedRootRefusesVolume(t *testing.T) {
	for _, tc := range []struct{ name, node, volume, storage string }{
		{name: "root disk on the planned storage", node: "pve-b", storage: "fast",
			volume: "fast:4242/vm-4242-disk-0.raw"},
		{name: "disk on a shared pool the plan never named", node: "pve-c", storage: "shared",
			volume: "shared:4242/vm-4242-disk-0.qcow2"},
		{name: "cloud-init drive on the planned storage", node: "pve-b", storage: "fast",
			volume: "fast:4242/vm-4242-cloudinit.qcow2"},
		{name: "local disk on the template node", node: "pve-a", storage: "fast",
			volume: "fast:4242/vm-4242-disk-0.raw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			f.audit.nodesRead.volumesByNode[tc.node] = []string{tc.volume}
			text := f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), tc.volume)
			if !strings.Contains(text, "node "+tc.node) || !strings.Contains(text, "storage "+tc.storage) {
				t.Fatalf("CLI text = %q, want node %s and storage %s named", text, tc.node, tc.storage)
			}
		})
	}
}

func TestCleanupUnsubmittedRootRefusesHAResource(t *testing.T) {
	t.Run("resource present", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.client.cluster.resource = &sdkcluster.GetHaResourcesResponse{}
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "HA resource vm:4242")
	})
	t.Run("read failed", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.client.cluster.failure = errors.New("500 Internal Server Error: secret-token=abc")
		text := f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "HA resource vm:4242")
		if strings.Contains(text, "secret-token") {
			t.Fatalf("CLI text = %q carries the backend's text", text)
		}
	})
}

func TestCleanupUnsubmittedRootRefusesUnreadableNode(t *testing.T) {
	t.Run("QEMU guest list", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.audit.nodesRead.qemuFailure = map[string]error{"pve-c": errors.New("node offline")}
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "could not list guests on node(s) pve-c")
	})
	t.Run("LXC guest list", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.client.nodes.lxcFailure["pve-c"] = errors.New("node offline")
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "LXC inventory unavailable")
	})
	t.Run("active task list", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.client.taskListFailure["pve-c"] = true
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "active task list")
	})
	t.Run("storage listing", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.audit.nodesRead.failureByNode = map[string]error{"pve-c": errors.New("storage offline")}
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), `on node "pve-c" could not be inspected`)
	})
}

func TestCleanupUnsubmittedRootRefusesInsideQuietPeriod(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{age: time.Minute})
	eligible := f.record.UpdatedAt.Add(15 * time.Minute).UTC().Format(time.RFC3339)
	text := f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "quiet period")
	if !strings.Contains(text, eligible) || !strings.Contains(text, "attempt-0-step-0") {
		t.Fatalf("CLI text = %q, want the step and the eligible time %s", text, eligible)
	}
	if len(f.client.cluster.reads) != 0 {
		t.Fatal("cleanup read PVE inside the quiet period")
	}
	edge := unsubmittedRootFixture(t, unsubmittedRootOptions{age: 15 * time.Minute})
	got, err := edge.cleanup(t)
	if err != nil {
		t.Fatalf("record at the end of the quiet period refused: %s", StorageAllocationDecisionFailure(err))
	}
	requireUnsubmittedRootSettled(t, edge, got)
}

func TestUnsubmittedRootQuietUntil(t *testing.T) {
	updated := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	record := aj.Record{UpdatedAt: updated}
	for _, tc := range []struct {
		now   time.Time
		quiet bool
	}{
		{now: updated, quiet: true},
		{now: updated.Add(14*time.Minute + 59*time.Second), quiet: true},
		{now: updated.Add(15 * time.Minute), quiet: false},
		{now: updated.Add(24 * time.Hour), quiet: false},
		{now: updated.Add(-time.Hour), quiet: true},
	} {
		until, quiet := unsubmittedRootQuietUntil(record, tc.now)
		if !until.Equal(updated.Add(15*time.Minute)) || quiet != tc.quiet {
			t.Fatalf("unsubmittedRootQuietUntil(%s) = %s, %t", tc.now, until, quiet)
		}
	}
}

func TestCleanupUnsubmittedRootRefusesAuditEvidence(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	f.audit.configs[unsubmittedRootVMID] = map[string]any{"description": moveMarker(t, f.record.ID, "agent")}
	f.audit.nodesRead.guestNodes[unsubmittedRootVMID] = "pve-b"
	f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "has allocation artifacts in the audit")
}

func TestCleanupUnsubmittedRootRefusesOtherShapes(t *testing.T) {
	const head = "cleanup_pending_mutation_settlement: cleanup refuses unresolved allocation " +
		"or asynchronous mutation; step attempt-0-step-0"
	t.Run("a planned step with a UPID", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.edit(t, func(r *aj.Record) {
			r.Steps[0].UPID = unsubmittedRootUPID("pve-a", "qmclone", "9000")
		})
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), head)
	})
	t.Run("a second step beside the root step", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		f.edit(t, func(r *aj.Record) {
			second := unsubmittedRootSecondStep()
			second.Target = aj.Target{Node: "pve-b", VMID: unsubmittedRootVMID}
			r.Steps = append(r.Steps, second)
		})
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), head)
	})
}

func TestCleanupUnsubmittedRootPredicateRefusesOtherShapes(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	if !cleanupUnsubmittedRoot(f.record.Steps[0], f.record) {
		t.Fatal("field shape refused")
	}
	imported := unsubmittedRootFixture(t, unsubmittedRootOptions{kind: managedVMStepCreate})
	if !cleanupUnsubmittedRoot(imported.record.Steps[0], imported.record) {
		t.Fatal("import shape refused")
	}
	original := f.record
	cases := map[string]func(*aj.Record){
		"submitted":       func(r *aj.Record) { r.Steps[0].State = aj.Submitted },
		"observed":        func(r *aj.Record) { r.Steps[0].State = aj.Observed },
		"upid":            func(r *aj.Record) { r.Steps[0].UPID = unsubmittedRootUPID("pve-a", "qmclone", "9000") },
		"volume IDs":      func(r *aj.Record) { r.Steps[0].VolIDs = []string{"fast:4242/vm-4242-disk-0.raw"} },
		"intended volume": func(r *aj.Record) { r.Steps[0].Target.IntendedVolume = "fast:4242/vm-4242-disk-0.raw" },
		"acquired bytes":  func(r *aj.Record) { r.Steps[0].Charges[0].AcquiredBytes = 1 },
		"no charges":      func(r *aj.Record) { r.Steps[0].Charges = nil },
		"charges differ":  func(r *aj.Record) { r.Steps[0].Charges[0].PlannedBytes-- },
		"cid":             func(r *aj.Record) { r.CID = "vm-4242" },
		"disk record":     func(r *aj.Record) { r.Kind = "disk" },
		"ready to return": func(r *aj.Record) { r.State = aj.ReadyToReturn },
		"second step": func(r *aj.Record) {
			r.Steps = append(r.Steps, unsubmittedRootSecondStep())
		},
		"config kind":          func(r *aj.Record) { r.Steps[0].Kind = "vm.QEMU.Config" },
		"other node":           func(r *aj.Record) { r.Steps[0].Target.Node = "pve-c" },
		"other storage":        func(r *aj.Record) { r.Steps[0].Target.Storage = "shared" },
		"other backing":        func(r *aj.Record) { r.Steps[0].Target.Backing = "other" },
		"no VMID":              func(r *aj.Record) { r.Steps[0].Target.VMID = 0 },
		"external":             func(r *aj.Record) { r.Steps[0].Target.External = true },
		"parameters":           func(r *aj.Record) { r.Steps[0].Parameters = json.RawMessage(`{"version":1}`) },
		"mechanism differs":    func(r *aj.Record) { r.Steps[0].Kind = managedVMStepCreate },
		"earlier attempt step": func(r *aj.Record) { r.Steps[0].Attempt = 1 },
		"closed attempt": func(r *aj.Record) {
			r.Attempts = []aj.Attempt{{Completion: &aj.AttemptVerification{NoSubmissionVerified: true}}}
		},
		"second attempt opened": func(r *aj.Record) { r.Attempts = []aj.Attempt{{}, {Number: 1}} },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			record := original
			record.Steps = slices.Clone(original.Steps)
			record.Steps[0].Charges = slices.Clone(original.Steps[0].Charges)
			change(&record)
			if cleanupUnsubmittedRoot(record.Steps[0], record) {
				t.Fatal("shape admitted")
			}
		})
	}
	t.Run("clone without a template", func(t *testing.T) {
		g := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		plan := g.plan
		plan.Targets = slices.Clone(plan.Targets)
		source := *plan.Targets[0].Source
		source.TemplateVMID = 0
		plan.Targets[0].Source = &source
		record := unsubmittedRootWithPlan(t, g.record, plan)
		if cleanupUnsubmittedRoot(record.Steps[0], record) {
			t.Fatal("clone without a template admitted")
		}
	})
	t.Run("import without a source", func(t *testing.T) {
		g := unsubmittedRootFixture(t, unsubmittedRootOptions{kind: managedVMStepCreate})
		plan := g.plan
		plan.Targets = slices.Clone(plan.Targets)
		plan.Targets[0].Source = nil
		record := unsubmittedRootWithPlan(t, g.record, plan)
		if cleanupUnsubmittedRoot(record.Steps[0], record) {
			t.Fatal("import without a source admitted")
		}
	})
}

// unsubmittedRootWithPlan returns record with plan as its frozen intent, for
// predicate checks that never reach the journal.
func unsubmittedRootWithPlan(t *testing.T, record aj.Record, plan StorageAllocationPlan) aj.Record {
	t.Helper()
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	record.Intent.Plan = payload
	record.Attempts = slices.Clone(record.Attempts)
	if len(record.Attempts) > 0 {
		record.Attempts[len(record.Attempts)-1].Plan.Plan = payload
	}
	active, err := activeStorageAllocationPlan(record)
	if err != nil || !reflect.DeepEqual(active.Targets, plan.Targets) {
		t.Fatalf("plan rewrite did not take: %v", err)
	}
	return record
}

// closeAttempt writes the first of cleanup's two journal writes, the way a
// cleanup that stopped before it finalized leaves the record.
func (f *unsubmittedRootFixtureState) closeAttempt(t *testing.T) {
	t.Helper()
	h, err := f.journal.Acquire(t.Context(), f.record.ID)
	if err != nil {
		t.Fatal(err)
	}
	id, payload, err := aj.VerificationEvidence(map[string]any{
		allocationEvidenceOperationField: "unsubmitted root absence",
		"vmid":                           unsubmittedRootVMID,
		"crash":                          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	proof := aj.Verification{
		EvidenceID:                  id,
		EvidenceJSON:                payload,
		Complete:                    true,
		AbsenceVerified:             true,
		VMAbsenceVerified:           true,
		ArtifactDispositionVerified: true,
	}
	attempt := aj.AttemptVerification{Verification: proof, NoSubmissionVerified: true, OutcomesKnown: true}
	if err = h.CompleteUnsubmittedAttempt(attempt); err != nil {
		t.Fatal(err)
	}
	f.record = h.Record()
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
	f.now = f.record.UpdatedAt.Add(24 * time.Hour)
}

func TestCleanupUnsubmittedRootFinishesAfterCrash(t *testing.T) {
	closeAttempt := func(t *testing.T, f *unsubmittedRootFixtureState) { t.Helper(); f.closeAttempt(t) }
	t.Run("cleanup", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		closeAttempt(t, f)
		if f.record.State != aj.ReconciliationRequired || !cleanupClosedUnsubmittedRoot(f.record) ||
			cleanupUnsubmittedRoot(f.record.Steps[0], f.record) {
			t.Fatal("crash shape not recognized as a closed unsubmitted root")
		}
		got, err := f.cleanup(t)
		if err != nil {
			t.Fatalf("%s: %v", StorageAllocationDecisionFailure(err), unwrapCleanupTest(err))
		}
		if got.State != aj.Cleaned || !reflect.DeepEqual(got.Attempts, f.record.Attempts) ||
			!reflect.DeepEqual(got.Steps, f.record.Steps) {
			t.Fatalf("rerun did not finalize the closed attempt: %+v", got)
		}
		if f.mutations() != 0 || !slices.Contains(f.client.cluster.reads, "vm:4242") {
			t.Fatal("rerun skipped the absence observation or mutated PVE")
		}
	})
	t.Run("cleanup inside the quiet period", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		closeAttempt(t, f)
		f.now = f.record.UpdatedAt.Add(time.Minute)
		f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "quiet period")
	})
	t.Run("finalize-cleanup", func(t *testing.T) {
		f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
		closeAttempt(t, f)
		decision := cleanupAttestedDecision(f.record.ID)
		decision.Action = "finalize-cleanup"
		got, err := ApplyStorageAllocationDecision(f.ctx(t), f.deps, f.journal, unsubmittedRootNodes, decision)
		if err != nil {
			t.Fatalf("%s: %v", StorageAllocationDecisionFailure(err), unwrapCleanupTest(err))
		}
		if got.State != aj.Cleaned || f.mutations() != 0 {
			t.Fatalf("finalize-cleanup state = %s", got.State)
		}
	})
}

func TestCleanupClosedUnsubmittedRootShape(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	if cleanupClosedUnsubmittedRoot(f.record) {
		t.Fatal("open attempt read as closed")
	}
	f.closeAttempt(t)
	closed := f.record
	if !cleanupClosedUnsubmittedRoot(closed) {
		t.Fatal("closed unsubmitted root refused")
	}
	for name, change := range map[string]func(*aj.Record){
		"outcomes only": func(r *aj.Record) { r.Attempts[0].Completion.NoSubmissionVerified = false },
		"retained":      func(r *aj.Record) { r.Attempts[0].Completion.RetainedArtifacts = true },
		"later attempt": func(r *aj.Record) {
			r.Attempts = append(r.Attempts, aj.Attempt{Number: 1, Plan: r.Attempts[0].Plan})
		},
		"upid":       func(r *aj.Record) { r.Steps[0].UPID = unsubmittedRootUPID("pve-a", "qmclone", "9000") },
		"cid":        func(r *aj.Record) { r.CID = "vm-4242" },
		"incomplete": func(r *aj.Record) { r.Attempts[0].Completion.Complete = false },
		"second step": func(r *aj.Record) {
			r.Steps = append(r.Steps, unsubmittedRootSecondStep())
		},
		"terminal record": func(r *aj.Record) { r.State = aj.Cleaned },
		"partly released charge": func(r *aj.Record) {
			r.Steps[0].Charges = slices.Clone(r.Steps[0].Charges)
			r.Steps[0].Charges[0].PlannedBytes, r.Steps[0].Charges[0].OutstandingBytes = 1, 1
		},
		"released charge on another backing": func(r *aj.Record) {
			r.Steps[0].Charges = slices.Clone(r.Steps[0].Charges)
			r.Steps[0].Charges[0].Backing = "elsewhere"
		},
		"released charge dropped": func(r *aj.Record) { r.Steps[0].Charges = nil },
	} {
		t.Run(name, func(t *testing.T) {
			record := closed
			record.Steps = slices.Clone(closed.Steps)
			completion := *closed.Attempts[0].Completion
			attempt := closed.Attempts[0]
			attempt.Completion = &completion
			record.Attempts = []aj.Attempt{attempt}
			change(&record)
			if cleanupClosedUnsubmittedRoot(record) {
				t.Fatal("shape admitted")
			}
		})
	}
}

// releasedRootSteps returns steps with every charge of attempt zeroed, which
// is what closing an unsubmitted root attempt writes.
func releasedRootSteps(steps []aj.Step, attempt int) []aj.Step {
	out := slices.Clone(steps)
	for index := range out {
		if out[index].Attempt != attempt {
			continue
		}
		out[index].Charges = slices.Clone(out[index].Charges)
		for k := range out[index].Charges {
			charge := &out[index].Charges[k]
			charge.PlannedBytes, charge.AcquiredBytes, charge.OutstandingBytes = 0, 0, 0
		}
	}
	return out
}

// requireRootChargesReleased fails unless every charge of attempt's steps in
// record is zero.
func requireRootChargesReleased(t *testing.T, record aj.Record, attempt int) {
	t.Helper()
	seen := false
	for index := range record.Steps {
		step := &record.Steps[index]
		if step.Attempt != attempt {
			continue
		}
		for _, charge := range step.Charges {
			seen = true
			if charge.PlannedBytes != 0 || charge.AcquiredBytes != 0 || charge.OutstandingBytes != 0 {
				t.Fatalf("closed attempt %d step %s still charges %+v", attempt, step.ID, charge)
			}
		}
	}
	if !seen {
		t.Fatalf("closed attempt %d keeps no charge entries to name its backing", attempt)
	}
}

// A closed attempt whose charges a build before the release still holds in
// full is the same settled shape, so cleanup and a retry still finish it.
func TestCleanupClosedUnsubmittedRootAcceptsHeldCharges(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	open := f.record
	f.closeAttempt(t)
	requireRootChargesReleased(t, f.record, 0)
	held := f.record
	held.Steps = slices.Clone(open.Steps)
	if !cleanupClosedUnsubmittedRoot(held) {
		t.Fatal("a closed attempt that still holds its planned charges was refused")
	}
}
