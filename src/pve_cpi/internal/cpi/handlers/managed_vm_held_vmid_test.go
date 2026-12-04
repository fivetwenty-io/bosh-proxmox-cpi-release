package handlers

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/config"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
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

// heldVMIDReadCase runs a managed create whose held-VMID read fails the way
// read describes, with one fallback attempt in the budget so a spent attempt
// would show. read receives the journal directory and the create's handle.
func heldVMIDReadCase(t *testing.T,
	read func(directory string, h *aj.Handle) ([]int, error)) (*managedVMEntryClient, aj.Record, error) {
	t.Helper()
	deps, client, directory, args := heldVMIDFixture(t, 8001)
	fallback := 1
	deps.Config.Placement.FallbackMax = &fallback
	seam := func(h *aj.Handle) ([]int, error) { return read(directory, h) }
	_, err := createVM(withHeldVMIDsReadForTest(t.Context(), seam), deps, args)
	record, found, inspectErr := client.journal.InspectVM("entry-agent")
	if inspectErr != nil || !found {
		t.Fatalf("own record: found=%t err=%v", found, inspectErr)
	}
	return client, record, err
}

// checkHeldVMIDReadFailure checks what every failed held-VMID read leaves:
// no create sent, no attempt spent, and an error that names the read.
func checkHeldVMIDReadFailure(t *testing.T, err error, client *managedVMEntryClient, record aj.Record) {
	t.Helper()
	if err == nil {
		t.Fatal("create picked a VMID without reading the held set")
	}
	if !strings.Contains(err.Error(), "VMIDs that open allocations hold") {
		t.Fatalf("error does not come from the held-VMID read: %v", err)
	}
	var failure heldVMIDReadFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error is not a held-VMID read failure: %#v", err)
	}
	// A rollback would add its own outcome to the error, and a refused one
	// would leave the attempt open, so the text is what shows it never ran.
	if !strings.HasPrefix(err.Error(), "create_vm could not read the VMIDs") || strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("the create rolled back an attempt that changed nothing: %v", err)
	}
	if client.creates != 0 {
		t.Fatalf("creates = %d, want 0", client.creates)
	}
	if record.ActiveAttempt() != 0 || len(record.Attempts) > 1 ||
		(len(record.Attempts) == 1 && record.Attempts[0].Completion != nil) {
		t.Fatalf("a failed held-VMID read spent an attempt: %+v", record.Attempts)
	}
	if record.State == aj.ReconciliationRequired {
		t.Fatalf("a read that changed nothing moved the record to %s", record.State)
	}
}

// A corrupt journal record cannot heal on a retry, so the create fails with
// a permanent error. The read corrupts another agent's record and then runs
// the real HeldVMIDs, so the journal's own corruption error drives the case.
func TestManagedVMCreateFailsWhenHeldVMIDsAreCorrupt(t *testing.T) {
	client, record, err := heldVMIDReadCase(t, func(directory string, h *aj.Handle) ([]int, error) {
		paths, globErr := filepath.Glob(filepath.Join(directory, "*", "allocation-*.json"))
		if globErr != nil {
			return nil, globErr
		}
		// The damage lasts only for the read, so the checks that follow can
		// still inspect the journal.
		var restores []func()
		defer func() {
			for _, restore := range restores {
				restore()
			}
		}()
		for _, path := range paths {
			if strings.Contains(path, h.Record().ID) {
				continue
			}
			original, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil, readErr
			}
			if writeErr := os.WriteFile(path, []byte(`{"version":1,"id"`), 0o600); writeErr != nil {
				return nil, writeErr
			}
			restores = append(restores, func() {
				if restoreErr := os.WriteFile(path, original, 0o600); restoreErr != nil {
					t.Error(restoreErr)
				}
			})
		}
		return h.HeldVMIDs()
	})
	checkHeldVMIDReadFailure(t, err, client, record)
	if !errors.Is(err, aj.ErrCorrupt) {
		t.Fatalf("error lost the journal's corruption error: %v", err)
	}
	var typed *cpierrors.Error
	if !errors.As(err, &typed) || typed.OkToRetry() || !cpierrors.IsType(err, cpierrors.TypeCloud) {
		t.Fatalf("a corrupt journal must fail permanently: %#v", err)
	}
}

// An I/O failure while listing the journal may pass, and nothing was sent,
// so the create fails with a retriable error.
func TestManagedVMCreateRetriesWhenHeldVMIDsCannotBeRead(t *testing.T) {
	ioErr := &fs.PathError{Op: "readdirent", Path: ".", Err: syscall.EIO}
	client, record, err := heldVMIDReadCase(t, func(string, *aj.Handle) ([]int, error) { return nil, ioErr })
	checkHeldVMIDReadFailure(t, err, client, record)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("error lost the I/O cause: %v", err)
	}
	var typed *cpierrors.Error
	if !errors.As(err, &typed) || !typed.OkToRetry() {
		t.Fatalf("an I/O failure must be retriable: %#v", err)
	}
}
