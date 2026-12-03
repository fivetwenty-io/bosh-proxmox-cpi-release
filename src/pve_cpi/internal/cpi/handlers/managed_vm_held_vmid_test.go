package handlers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/config"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
	sdk "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
)

// heldVMIDFixture builds a managed create whose VMID range holds exactly two
// IDs, with an open record from another agent holding the first one.
func heldVMIDFixture(t *testing.T, rangeEnd int) (Deps, *managedVMEntryClient, string, []json.RawMessage) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.CPIConfig{
		Node: "n1", VMStorage: "a", EphemeralStorageSet: "E",
		StoragePlacementNamespace: "namespace", StorageAllocationJournalDir: directory,
		AgentMode: config.AgentModeNoAgent, StemcellStrategy: config.StemcellStrategyImport,
		Placement: &config.PlacementConfig{},
		StorageSets: map[string]config.StorageSet{"E": {
			Names:    []string{"a", "b"},
			Strategy: config.StoragePlacementStrategy{Name: "spread", Version: 1},
		}},
	}
	cfg.VMIDRangeStart, cfg.VMIDRangeEnd = 8000, rangeEnd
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
	holder, err := journal.AcquireVM(t.Context(), "holder-agent", aj.Intent{
		IntentFingerprint: strings.Repeat("c", 64), PolicyFingerprint: strings.Repeat("d", 64),
		PlanVersion: 1, Plan: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := holder.Close(); err != nil {
			t.Error(err)
		}
	})
	record := holder.Record()
	record.Steps = []aj.Step{{
		ID: "held-create", Kind: managedVMStepCreate, State: aj.Planned,
		Target: aj.Target{Node: "n1", Storage: "a", VMID: 8000},
	}}
	if err := holder.Save(record); err != nil {
		t.Fatal(err)
	}
	state := &managedDiskTestState{volumes: map[string]*nodes.GetStorageContentResponse{
		"a:import/stemcell.qcow2": {Size: sdk.PVEInt(1 << 30), Format: "qcow2"},
	}}
	state.configs = map[int]map[string]any{}
	client := &managedVMEntryClient{
		diagnosticVMClient: diagnosticVMClient{managedDiskTestPVE{state: state}}, journal: journal,
	}
	args := []json.RawMessage{
		json.RawMessage(`"entry-agent"`), json.RawMessage(`":heavy:a:import/stemcell.qcow2"`),
		json.RawMessage(`{"cpu":1,"ram":1024,"root_disk_size":1024}`), json.RawMessage(`{}`),
		json.RawMessage(`[]`), json.RawMessage(`{}`),
	}
	return Deps{Config: cfg, PVE: client, Logger: log.NewNopLogger()}, client, directory, args
}

// The VMID pick starts at a random offset, so one run could miss the held ID
// by luck. Repeating the create makes a missing skip near certain to show.
func TestManagedVMCreateSkipsVMIDHeldByOpenRecord(t *testing.T) {
	for i := 0; i < 12; i++ {
		deps, client, _, args := heldVMIDFixture(t, 8001)
		result, err := createVM(t.Context(), deps, args)
		if err != nil {
			t.Fatal(err)
		}
		values, ok := result.([]any)
		if !ok || len(values) == 0 || !returnedNamesVM(values[0], 8001) {
			t.Fatalf("create took a held VMID: %v", result)
		}
		if _, taken := client.state.configs[8000]; taken || client.creates != 1 {
			t.Fatalf("held VMID 8000 was used: creates=%d", client.creates)
		}
	}
}

// corruptingContext damages every journal record file the first time the
// create waits on its context after its own record exists. The wait for the
// node's in-flight slot is the last step before the VMID pick, so the damage
// lands between the allocation and the held-set read.
type corruptingContext struct {
	context.Context
	journal   *aj.Journal
	directory string
	done      bool
	t         *testing.T
}

func (c *corruptingContext) Done() <-chan struct{} {
	if _, found, err := c.journal.InspectVM("entry-agent"); !c.done && err == nil && found {
		c.done = true
		if err := filepath.WalkDir(c.directory, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasPrefix(filepath.Base(path), "allocation-") {
				return os.WriteFile(path, []byte(`{"version":1,"id"`), 0o600)
			}
			return err
		}); err != nil {
			c.t.Error(err)
		}
	}
	return c.Context.Done()
}

func TestManagedVMCreateFailsWhenHeldVMIDsCannotBeRead(t *testing.T) {
	deps, client, directory, args := heldVMIDFixture(t, 8001)
	deps.Inflight = NewInflightRegistry()
	deps.Config.MaxInflightPerNode = 1
	ctx := &corruptingContext{Context: t.Context(), journal: client.journal, directory: directory, t: t}
	_, err := createVM(ctx, deps, args)
	if !ctx.done {
		t.Fatal("the journal was never damaged")
	}
	if err == nil {
		t.Fatal("create picked a VMID without reading the held set")
	}
	if !strings.Contains(err.Error(), "VMIDs that open allocations hold") {
		t.Fatalf("error does not come from the held-VMID read: %v", err)
	}
	if client.creates != 0 {
		t.Fatalf("creates = %d, want 0", client.creates)
	}
}
