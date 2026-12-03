package pve_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkcluster "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/cluster"
	sdknodes "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"

	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
)

// stubNodesService satisfies sdknodes.Service via embedding; only
// ListStorageContent and ListQemu are implemented. All other methods panic
// if called.
type stubNodesService struct {
	sdknodes.Service
	listStorageContentFn func(ctx context.Context, node, storage string, params *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error)
	listQemuFn           func(ctx context.Context, node string, params *sdknodes.ListQemuParams) (*sdknodes.ListQemuResponse, error)
}

func (s *stubNodesService) ListStorageContent(ctx context.Context, node, storage string, params *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
	if s.listStorageContentFn != nil {
		return s.listStorageContentFn(ctx, node, storage, params)
	}
	resp := sdknodes.ListStorageContentResponse{}
	return &resp, nil
}

// ListQemu delegates to listQemuFn when scripted; the default empty listing
// makes the allocator's authoritative leg contribute nothing, so suites that
// script only the index fixture keep their exact used-sets.
func (s *stubNodesService) ListQemu(ctx context.Context, node string, params *sdknodes.ListQemuParams) (*sdknodes.ListQemuResponse, error) {
	if s.listQemuFn != nil {
		return s.listQemuFn(ctx, node, params)
	}
	resp := sdknodes.ListQemuResponse{}
	return &resp, nil
}

// ListQemuPending fails the way the config read does, because mockClient
// serves no QEMU service and the nodes fake has no client to read through.
func (s *stubNodesService) ListQemuPending(context.Context, string, string) (*sdknodes.ListQemuPendingResponse, error) {
	panic("stubNodesService.ListQemuPending: mockClient serves no config read")
}

// buildStorageContent marshals volid strings into a ListStorageContentResponse.
func buildStorageContent(volids ...string) *sdknodes.ListStorageContentResponse {
	resp := make(sdknodes.ListStorageContentResponse, 0, len(volids))
	for _, v := range volids {
		entry := struct {
			VolID string `json:"volid"`
		}{VolID: v}
		raw, _ := json.Marshal(entry)
		resp = append(resp, raw)
	}
	return &resp
}

// ---- stub cluster service ----
// stubClusterService embeds a nil pointer to satisfy the full cluster.Service
// interface. Only ListResources is overridden; all other methods panic if called.

type stubClusterService struct {
	sdkcluster.Service // embed for interface satisfaction; nil — panics on other methods
	listResourcesFn    func(ctx context.Context, params *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error)
}

func (s *stubClusterService) ListResources(ctx context.Context, params *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
	if s.listResourcesFn != nil {
		return s.listResourcesFn(ctx, params)
	}
	resp := sdkcluster.ListResourcesResponse{}
	return &resp, nil
}

// ListConfigNodes reports a single-node cluster ("pve1"), the membership the
// allocator's authoritative enumeration fans out over.
func (s *stubClusterService) ListConfigNodes(context.Context) (*sdkcluster.ListConfigNodesResponse, error) {
	resp := sdkcluster.ListConfigNodesResponse{json.RawMessage(`{"name": "pve1"}`)}
	return &resp, nil
}

// ListStatus reports no offline members; the fixture cluster is fully online.
func (s *stubClusterService) ListStatus(context.Context) (*sdkcluster.ListStatusResponse, error) {
	empty := sdkcluster.ListStatusResponse{}
	return &empty, nil
}

// newVMIDClient builds a mockClient with a cluster stub wired to listFn and a
// nodes stub whose per-node listings default to empty.
func newVMIDClient(listFn func(ctx context.Context, params *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error)) *mockClient {
	return &mockClient{
		tasksSvc:   &mockTasksService{},
		clusterSvc: &stubClusterService{listResourcesFn: listFn},
		nodesSvc:   &stubNodesService{},
	}
}

// buildResources marshals a slice of vmid ints into a ListResourcesResponse.
func buildResources(vmids ...int) *sdkcluster.ListResourcesResponse {
	resp := make(sdkcluster.ListResourcesResponse, 0, len(vmids))
	for _, id := range vmids {
		id64 := int64(id)
		entry := struct {
			Vmid int64 `json:"vmid"`
		}{Vmid: id64}
		raw, _ := json.Marshal(entry)
		resp = append(resp, raw)
	}
	return &resp
}

// ---- tests ----

func TestNextVMID_FreeInRange(t *testing.T) {
	t.Parallel()
	// used: 100, 101, 103; free slots include 102, 104..8999.
	// With randomised start the returned ID is any free slot in [100,8999].
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(100, 101, 103), nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
	if id == 100 || id == 101 || id == 103 {
		t.Errorf("returned a used VMID: %d", id)
	}
}

// TestNextVMID_AuthoritativeListingAugmentsLaggingIndex pins the allocator's
// second leg: a VMID a concurrent create registered seconds ago is missing
// from the /cluster/resources index but present in the node's own qemu
// listing, and the allocator must treat it as used.
func TestNextVMID_AuthoritativeListingAugmentsLaggingIndex(t *testing.T) {
	t.Parallel()
	// The index lags: it reports only 100. The per-node listing also sees 101
	// (just created by a peer). With a range of exactly [100, 102], the only
	// allocatable ID is 102.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(100), nil
	})
	c.nodesSvc = &stubNodesService{
		listQemuFn: func(_ context.Context, _ string, _ *sdknodes.ListQemuParams) (*sdknodes.ListQemuResponse, error) {
			entry, _ := json.Marshal(struct {
				Vmid int64 `json:"vmid"`
			}{Vmid: 101})
			resp := sdknodes.ListQemuResponse{entry}
			return &resp, nil
		},
	}

	id, err := pve.NextVMID(context.Background(), c, pve.WithRange(100, 102))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != 102 {
		t.Errorf("allocator must skip the index-lagged VMID 101; got %d", id)
	}
}

func TestNextVMID_EmptyCluster(t *testing.T) {
	t.Parallel()
	// No VMs → returned VMID is somewhere in the VM range.
	// Randomised start means it is not necessarily VMIDRangeVMStart.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
}

func TestNextVMID_AllUsed(t *testing.T) {
	t.Parallel()
	// Fill entire VM range [100..8999].
	all := make([]int, 0, pve.VMIDRangeVMEnd-pve.VMIDRangeVMStart+1)
	for i := pve.VMIDRangeVMStart; i <= pve.VMIDRangeVMEnd; i++ {
		all = append(all, i)
	}
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(all...), nil
	})

	_, err := pve.NextVMID(context.Background(), c)
	if err == nil {
		t.Fatal("expected error when range exhausted, got nil")
	}
}

func TestNextVMID_CustomRange(t *testing.T) {
	t.Parallel()
	// Range [200,250], used [200,201,202]. Free slots: 203..250.
	// Randomised start means any free slot may be returned; verify in-range and not used.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(200, 201, 202), nil
	})

	id, err := pve.NextVMID(context.Background(), c, pve.WithRange(200, 250))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < 200 || id > 250 {
		t.Errorf("VMID %d outside custom range [200,250]", id)
	}
	if id == 200 || id == 201 || id == 202 {
		t.Errorf("returned a used VMID: %d", id)
	}
}

func TestNextVMID_CustomRange_AllUsed(t *testing.T) {
	t.Parallel()
	// Tiny range [200,202] all used → error.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(200, 201, 202), nil
	})

	_, err := pve.NextVMID(context.Background(), c, pve.WithRange(200, 202))
	if err == nil {
		t.Fatal("expected exhausted error, got nil")
	}
}

func TestNextVMIDSkipsHeldVMIDs(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(4240), nil
	})

	for i := range 50 {
		id, err := pve.NextVMID(context.Background(), c, pve.WithRange(4240, 4243), pve.WithHeldVMIDs(4241, 4242))
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if id != 4243 {
			t.Fatalf("call %d: got VMID %d, want 4243", i, id)
		}
	}
}

func TestNextVMIDHeldVMIDsExhaustRange(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	_, err := pve.NextVMID(context.Background(), c, pve.WithRange(4240, 4242),
		pve.WithHeldVMIDs(4240, 4241), pve.WithHeldVMIDs(4242))
	if err == nil {
		t.Fatal("expected exhausted error, got nil")
	}
	if !strings.Contains(err.Error(), "no free VMID in range") {
		t.Errorf("error %q does not carry the range-exhausted message", err.Error())
	}
}

func TestNextVMIDIgnoresNonPositiveHeldVMIDs(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(4240, 4241), nil
	})

	for i := range 20 {
		id, err := pve.NextVMID(context.Background(), c, pve.WithRange(4240, 4242), pve.WithHeldVMIDs(0, -1, -4242))
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if id != 4242 {
			t.Fatalf("call %d: got VMID %d, want 4242", i, id)
		}
	}
}

func TestNextDiskVMID_InRange(t *testing.T) {
	t.Parallel()
	// 9000 used; any ID in [9001,29999] is valid with randomised start.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(9000), nil
	})

	id, err := pve.NextDiskVMID(context.Background(), c, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeDiskStart || id > pve.VMIDRangeDiskEnd {
		t.Errorf("disk VMID %d out of range [%d,%d]", id, pve.VMIDRangeDiskStart, pve.VMIDRangeDiskEnd)
	}
	if id == 9000 {
		t.Errorf("returned used disk VMID 9000")
	}
}

// TestNextDiskVMID_WithRange verifies an operator-supplied disk range overrides
// the default band: every allocation lands inside [start,end].
func TestNextDiskVMID_WithRange(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	id, err := pve.NextDiskVMID(context.Background(), c, "", "", pve.WithRange(50000, 50010))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < 50000 || id > 50010 {
		t.Errorf("disk VMID %d outside custom range [50000,50010]", id)
	}
	// The default band must NOT be used when WithRange is supplied.
	if id >= pve.VMIDRangeDiskStart && id <= pve.VMIDRangeDiskEnd {
		t.Errorf("disk VMID %d fell in the default band despite WithRange override", id)
	}
}

// TestAllocateDiskWithRetry_ForwardsRange verifies AllocateDiskWithRetry forwards
// WithRange to NextDiskVMID so the create callback receives an in-range VMID.
func TestAllocateDiskWithRetry_ForwardsRange(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	var seen int
	id, err := pve.AllocateDiskWithRetry(context.Background(), c, "", "",
		func(vmid int) error { seen = vmid; return nil },
		func(error) bool { return false },
		3,
		pve.WithNoBackoff(),
		pve.WithRange(60000, 60020),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < 60000 || id > 60020 {
		t.Errorf("allocated disk VMID %d outside custom range [60000,60020]", id)
	}
	if seen != id {
		t.Errorf("create callback saw %d, allocator returned %d", seen, id)
	}
}

func TestNextVMID_Concurrency(t *testing.T) {
	t.Parallel()
	// 100 goroutines call NextVMID against an empty cluster. The process-level
	// globalVMIDMu serialises them, so there is no data race (verified by -race).
	// With randomised start each goroutine picks a different offset, so results
	// are scattered across [VMIDRangeVMStart, VMIDRangeVMEnd]. We verify:
	//   1. No errors.
	//   2. Every returned VMID is within the valid range.
	//   3. ListResources is called exactly once per goroutine.
	//   4. At least two distinct VMIDs are returned (scatter check; astronomically
	//      unlikely to fail on a 5900-wide range with 100 goroutines).

	var callCount int64
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		atomic.AddInt64(&callCount, 1)
		return buildResources(), nil
	})

	const goroutines = 100
	results := make(chan int, goroutines)
	errs := make(chan error, goroutines)
	var wg sync.WaitGroup

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := pve.NextVMID(context.Background(), c)
			if err != nil {
				errs <- err
				return
			}
			results <- id
		}()
	}
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Errorf("unexpected error: %v", err)
	}

	seen := make(map[int]struct{})
	for id := range results {
		if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
			t.Errorf("VMID %d outside range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
		}
		seen[id] = struct{}{}
	}
	if len(seen) < 2 {
		t.Errorf("expected scattered VMIDs (>1 distinct value), got %d distinct: %v", len(seen), seen)
	}

	if atomic.LoadInt64(&callCount) != goroutines {
		t.Errorf("expected %d ListResources calls, got %d", goroutines, callCount)
	}
}

func TestNextVMID_SDKError(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return nil, errors.New("connection refused")
	})

	_, err := pve.NextVMID(context.Background(), c)
	if err == nil {
		t.Fatal("expected error from SDK failure, got nil")
	}
}

func TestNextVMID_NilContext(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(nil)
	//nolint:staticcheck // intentional nil ctx for validation test
	//lint:ignore SA1012 intentional nil ctx for validation test
	_, err := pve.NextVMID(nil, c)
	if err == nil {
		t.Fatal("expected error for nil context, got nil")
	}
}

func TestNextVMID_NilClient(t *testing.T) {
	t.Parallel()
	_, err := pve.NextVMID(context.Background(), nil)
	if err == nil {
		t.Fatal("expected error for nil client, got nil")
	}
}

func TestNextDiskVMID_NilClient(t *testing.T) {
	t.Parallel()
	_, err := pve.NextDiskVMID(context.Background(), nil, "", "")
	if err == nil {
		t.Fatal("expected error for nil client, got nil")
	}
}

func TestNextDiskVMID_NilCtx(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(nil)
	//nolint:staticcheck // intentional nil ctx for validation test
	//lint:ignore SA1012 intentional nil ctx for validation test
	_, err := pve.NextDiskVMID(nil, c, "", "")
	if err == nil {
		t.Fatal("expected error for nil context, got nil")
	}
}

func TestNextDiskVMID_AllUsed(t *testing.T) {
	t.Parallel()
	all := make([]int, 0, pve.VMIDRangeDiskEnd-pve.VMIDRangeDiskStart+1)
	for i := pve.VMIDRangeDiskStart; i <= pve.VMIDRangeDiskEnd; i++ {
		all = append(all, i)
	}
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(all...), nil
	})

	_, err := pve.NextDiskVMID(context.Background(), c, "", "")
	if err == nil {
		t.Fatal("expected exhausted error, got nil")
	}
}

// When NextDiskVMID is called with node+storage, an orphan volume
// "data:vm-9000-disk-0" with no matching VM must still be treated as used
// so the next call returns 9001, not 9000.
func TestNextDiskVMID_UnionsStorageVolumes(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		// No VMs in the synthetic range — cluster says 9000 is free.
		return buildResources(), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, node, storage string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			if node != "pve" || storage != "data" {
				t.Errorf("unexpected node/storage: %q/%q", node, storage)
			}
			// Orphan from a previous failed run.
			return buildStorageContent("data:vm-9000-disk-0"), nil
		},
	}

	id, err := pve.NextDiskVMID(context.Background(), c, "pve", "data")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id == 9000 {
		t.Fatal("returned 9000 despite orphan vm-9000-disk-0 on storage; orphan was not counted as used")
	}
	if id < pve.VMIDRangeDiskStart || id > pve.VMIDRangeDiskEnd {
		t.Errorf("disk VMID %d outside [%d,%d]", id, pve.VMIDRangeDiskStart, pve.VMIDRangeDiskEnd)
	}
}

// When node/storage are empty, NextDiskVMID falls back to cluster-only
// scan and never calls ListStorageContent.
func TestNextDiskVMID_EmptyStorageSkipsScan(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})
	called := false
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			called = true
			return buildStorageContent(), nil
		},
	}

	_, err := pve.NextDiskVMID(context.Background(), c, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Error("ListStorageContent invoked despite empty node/storage args")
	}
}

// Backups on the storage must NOT bleed into the used set, while the CPI's
// config-drive ISO does: vm-<N>-config.iso reserves N, because on an export
// several clusters mount it may be another cluster's live config drive.
func TestNextDiskVMID_IgnoresNonDiskVolumes(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			return buildStorageContent(
				"local:iso/vm-9000-config.iso",        // config-drive ISO → reserves 9000
				"backups:backup/vzdump-qemu-9002.tar", // backup → ignored
				"data:vm-9001-disk-0",                 // real disk → reserves 9001
			), nil
		},
	}

	id, err := pve.NextDiskVMID(context.Background(), c, "pve", "data", pve.WithRange(9000, 9002))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != 9002 {
		t.Errorf("NextDiskVMID = %d, want 9002 (9000 held by the config-drive ISO, 9001 by the disk, the backup ignored)", id)
	}
}

// A frozen stemcell template's disks are renamed by PVE to "base-<vmid>-disk-N"
// (see MakeTemplate). NextDiskVMID's storage scan must recognize this form too,
// not just "vm-<vmid>-disk-N" — otherwise a template VMID would be invisible to
// the disk-range scan and could be handed out again for a persistent disk.
func TestNextDiskVMID_UnionsBaseTemplateVolumes(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			return buildStorageContent("data:base-9500-disk-0.qcow2"), nil
		},
	}

	id, err := pve.NextDiskVMID(context.Background(), c, "pve", "data")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id == 9500 {
		t.Fatal("returned 9500 despite base-9500-disk-0.qcow2 template volume on storage; not counted as used")
	}
	if id < pve.VMIDRangeDiskStart || id > pve.VMIDRangeDiskEnd {
		t.Errorf("disk VMID %d outside [%d,%d]", id, pve.VMIDRangeDiskStart, pve.VMIDRangeDiskEnd)
	}
}

// TestNextVMID_WithStorageScan_UnionsVMVolumes verifies WithStorageScan makes
// NextVMID (the general VM range) see "vm-<vmid>-disk-N" volumes on shared
// storage, exactly as NextDiskVMID already does for the disk range.
func TestNextVMID_WithStorageScan_UnionsVMVolumes(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		// This cluster's own VM list has nothing at 200 — only the OTHER
		// cluster's VM on shared storage occupies it.
		return buildResources(), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, node, storage string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			if node != "pve-a" || storage != "nfs-images" {
				t.Errorf("unexpected node/storage: %q/%q", node, storage)
			}
			return buildStorageContent("nfs-images:vm-200-disk-0.qcow2"), nil
		},
	}

	id, err := pve.NextVMID(context.Background(), c, pve.WithRange(200, 210), pve.WithStorageScan("pve-a", "nfs-images"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id == 200 {
		t.Fatal("returned 200 despite vm-200-disk-0.qcow2 owned by another cluster on shared storage")
	}
	if id < 200 || id > 210 {
		t.Errorf("VMID %d outside range [200,210]", id)
	}
}

// TestNextVMID_WithStorageScan_UnionsBaseTemplateVolumes verifies the
// storage scan also protects against colliding with a frozen stemcell
// template ("base-<vmid>-disk-N") that a peer cluster owns on shared storage.
func TestNextVMID_WithStorageScan_UnionsBaseTemplateVolumes(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			return buildStorageContent("nfs-images:base-205-disk-0.qcow2"), nil
		},
	}

	id, err := pve.NextVMID(context.Background(), c, pve.WithRange(200, 210), pve.WithStorageScan("pve-a", "nfs-images"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id == 205 {
		t.Fatal("returned 205 despite base-205-disk-0.qcow2 template owned by another cluster on shared storage")
	}
	if id < 200 || id > 210 {
		t.Errorf("VMID %d outside range [200,210]", id)
	}
}

// TestNextVMID_WithStorageScan_EmptyArgsSkipsScan asserts that WithStorageScan
// is a complete no-op — ListStorageContent is never called — when either
// argument is empty. This is the behavior guard: every caller that does not
// opt in (including every pre-existing NextVMID call site) must see
// byte-identical behavior to before this option existed.
func TestNextVMID_WithStorageScan_EmptyArgsSkipsScan(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		node    string
		storage string
	}{
		{name: "both empty", node: "", storage: ""},
		{name: "node only", node: "pve-a", storage: ""},
		{name: "storage only", node: "", storage: "nfs-images"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
				return buildResources(), nil
			})
			called := false
			c.nodesSvc = &stubNodesService{
				listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
					called = true
					return buildStorageContent(), nil
				},
			}

			_, err := pve.NextVMID(context.Background(), c, pve.WithStorageScan(tc.node, tc.storage))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if called {
				t.Error("ListStorageContent invoked despite an empty WithStorageScan argument")
			}
		})
	}
}

// TestNextVMID_WithStorageScan_NotSuppliedSkipsScan is the same behavior
// guard for callers that don't apply the option at all (the overwhelming
// majority of NextVMID call sites, pre- and post-change).
func TestNextVMID_WithStorageScan_NotSuppliedSkipsScan(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})
	called := false
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			called = true
			return buildStorageContent(), nil
		},
	}

	_, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Error("ListStorageContent invoked despite WithStorageScan not being supplied")
	}
}

// TestNextVMID_WithStorageScan_APIFailurePropagates verifies a storage-scan
// API failure fails the allocation rather than silently proceeding blind to
// shared-storage content (matches NextDiskVMID's existing contract).
func TestNextVMID_WithStorageScan_APIFailurePropagates(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			return nil, errors.New("storage content: connection refused")
		},
	}

	_, err := pve.NextVMID(context.Background(), c, pve.WithStorageScan("pve-a", "nfs-images"))
	if err == nil {
		t.Fatal("expected error when storage-content scan fails, got nil")
	}
}

// TestNextVMID_WithStorageScan_IgnoresNonMatchingVolumes exercises the
// widened volumeVMIDRegexp: backup/snippet volumes and anchoring edge cases
// must never contribute a VMID to the used-set, for both the vm- and base-
// forms. The config-drive ISO is the one non-disk name that does reserve its
// VMID.
func TestNextVMID_WithStorageScan_IgnoresNonMatchingVolumes(t *testing.T) {
	t.Parallel()
	// Every returned VMID is withheld from the next call by adding it to the
	// cluster listing, so walking the band hands out exactly the IDs the scan
	// left free.
	var held []int
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(held...), nil
	})
	c.nodesSvc = &stubNodesService{
		listStorageContentFn: func(_ context.Context, _, _ string, _ *sdknodes.ListStorageContentParams) (*sdknodes.ListStorageContentResponse, error) {
			return buildStorageContent(
				"local:iso/vm-200-config.iso",        // config-drive ISO — reserves 200
				"backups:backup/vzdump-qemu-201.tar", // backup — different naming entirely
				"snippets:snippets/base-202-hook.pl", // snippet — no "-disk-N" segment
				"data:notvm-203-disk-0.qcow2",        // anchoring: "vm-" not preceded by "^"/"/"/":"
				"data:notbase-204-disk-0.qcow2",      // anchoring: "base-" not preceded by "^"/"/"/":"
				"data:vm-205-disk-0-old.qcow2.bak",   // trailing garbage after the disk-N segment
				"data:vm-206-disk-0",                 // real match, no extension
				"data:base-207-disk-0.qcow2",         // real match, base- form
			), nil
		},
	}

	got := map[int]bool{}
	for range 11 {
		id, err := pve.NextVMID(context.Background(), c, pve.WithRange(200, 210), pve.WithStorageScan("pve-a", "data"))
		if err != nil {
			break
		}
		got[id] = true
		held = append(held, id)
	}
	for _, reserved := range []int{200, 206, 207} {
		if got[reserved] {
			t.Errorf("VMID %d was handed out, but its volume reserves it", reserved)
		}
	}
	for _, free := range []int{201, 202, 203, 204, 205, 208, 209, 210} {
		if !got[free] {
			t.Errorf("VMID %d was never handed out, but no genuine volume reserves it", free)
		}
	}
}

func TestAllocateWithRetry_Success(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	var created int
	id, err := pve.AllocateWithRetry(context.Background(), c,
		func(vmid int) error { created = vmid; return nil },
		func(err error) bool { return false },
		3,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != created {
		t.Errorf("returned VMID %d != created VMID %d", id, created)
	}
}

func TestAllocateWithRetry_ConflictRetry(t *testing.T) {
	t.Parallel()
	// First two calls fail with conflict; third succeeds.
	attempt := 0
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	conflictErr := errors.New("already exists")
	id, err := pve.AllocateWithRetry(context.Background(), c,
		func(vmid int) error {
			attempt++
			if attempt < 3 {
				return conflictErr
			}
			return nil
		},
		func(err error) bool { return errors.Is(err, conflictErr) },
		3,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
	if attempt != 3 {
		t.Errorf("expected 3 create attempts, got %d", attempt)
	}
}

// TestAllocateWithRetry_RegeneratesDistinctVMID asserts the regenerate-identity
// collision model: when a create call returns a conflict error, AllocateWithRetry
// must call NextVMID again and present a FRESH VMID to the next create attempt.
// It must NEVER retry the same conflicted VMID.
//
// Determinism guarantee: the fake cluster-list function accumulates each
// conflicted VMID into the returned used-set on the next call. That means
// NextVMID physically cannot return a previously conflicted VMID — it sees it as
// occupied. If AllocateWithRetry were to reuse VMID N (retry-same-identity bug),
// NextVMID would return N from the still-empty list on that attempt, but the
// seen-map assertion would catch the reuse. The accumulation layer makes the
// failure deterministic: a buggy same-VMID loop would always fail, not ~0.03%
// of the time as with a pure random-collision check.
//
// Speed: WithNoBackoff() eliminates jitter sleep so -count=100 finishes in
// well under a second.
func TestAllocateWithRetry_RegeneratesDistinctVMID(t *testing.T) {
	t.Parallel()

	conflictErr := errors.New("vm already exists")

	// sequence records every VMID the create callback receives, in order.
	var (
		mu       sync.Mutex
		sequence []int
	)

	// The fake list-fn accumulates each conflicted VMID so that on the next
	// NextVMID call that VMID appears in the used-set and cannot be returned.
	// This makes distinctness enforcement deterministic rather than probabilistic.
	usedSet := make(map[int]struct{})

	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		mu.Lock()
		// Snapshot current conflicted VMIDs into the response.
		ids := make([]int, 0, len(usedSet))
		for id := range usedSet {
			ids = append(ids, id)
		}
		mu.Unlock()
		return buildResources(ids...), nil
	})

	// Only one conflict: keep maxAttempts=2 so wall-time is minimal even
	// without WithNoBackoff, and use WithNoBackoff for fast -count=N runs.
	const maxAttempts = 2
	attempt := 0
	id, err := pve.AllocateWithRetry(context.Background(), c,
		func(vmid int) error {
			mu.Lock()
			sequence = append(sequence, vmid)
			if attempt == 0 {
				// Register this VMID as conflicted so the next list-fn call
				// returns it in the used-set, forcing NextVMID to pick elsewhere.
				usedSet[vmid] = struct{}{}
			}
			mu.Unlock()
			attempt++
			if attempt < maxAttempts {
				return conflictErr
			}
			return nil
		},
		func(e error) bool { return errors.Is(e, conflictErr) },
		maxAttempts,
		pve.WithNoBackoff(),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	seq := make([]int, len(sequence))
	copy(seq, sequence)
	mu.Unlock()

	if len(seq) != maxAttempts {
		t.Fatalf("expected %d create calls, got %d", maxAttempts, len(seq))
	}

	// Core invariant: every VMID across all attempts must be distinct.
	// Because the conflicted VMID is in the used-set for attempt 1, NextVMID
	// cannot return it — so if this assertion fires, the allocator skipped the
	// NextVMID call entirely (retry-same-identity bug).
	seen := make(map[int]int) // vmid → first attempt index
	for i, v := range seq {
		if prev, dup := seen[v]; dup {
			t.Errorf("regenerate-identity violated: VMID %d (attempt %d) reused at attempt %d", v, prev, i)
		}
		seen[v] = i
	}

	// The returned VMID must differ from the one that conflicted.
	if id == seq[0] {
		t.Errorf("returned VMID %d equals the conflicted VMID — regeneration failed", id)
	}
}

func TestAllocateWithRetry_ExhaustedAttempts(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	conflictErr := errors.New("already exists")
	_, err := pve.AllocateWithRetry(context.Background(), c,
		func(_ int) error { return conflictErr },
		func(err error) bool { return errors.Is(err, conflictErr) },
		3,
	)
	if err == nil {
		t.Fatal("expected error after exhausted attempts, got nil")
	}
}

func TestAllocateWithRetry_NonConflictError(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	fatalErr := errors.New("fatal error")
	_, err := pve.AllocateWithRetry(context.Background(), c,
		func(_ int) error { return fatalErr },
		func(err error) bool { return false },
		3,
	)
	if err == nil {
		t.Fatal("expected error for non-conflict create failure, got nil")
	}
}

func TestAllocateWithRetry_NilCreateFunc(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(nil)
	_, err := pve.AllocateWithRetry(context.Background(), c, nil, nil, 3)
	if err == nil {
		t.Fatal("expected error for nil create func, got nil")
	}
}

func TestNextVMID_WithRange_InvalidIgnored(t *testing.T) {
	t.Parallel()
	// Invalid range (start > end) is ignored; default VM range applies.
	// With randomised start and empty cluster, result is anywhere in default VM range.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	id, err := pve.NextVMID(context.Background(), c, pve.WithRange(5000, 200)) // invalid: start>end
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside default VM range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
}

func TestNextVMID_MalformedJSONSkipped(t *testing.T) {
	t.Parallel()
	// One malformed JSON entry must be skipped; allocation proceeds over remaining.
	// used: {101}; free: all of [100,8999] except 101.
	malformed := sdkcluster.ListResourcesResponse{
		json.RawMessage(`{bad json`),
		json.RawMessage(`{"vmid":101}`),
	}
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return &malformed, nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range", id)
	}
	if id == 101 {
		t.Errorf("returned used VMID 101")
	}
}

func TestNextVMID_GapAtStart(t *testing.T) {
	t.Parallel()
	// used: 101 only; free: 100, 102..8999.
	// Randomised start; any free slot in the VM range is valid.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(101), nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range", id)
	}
	if id == 101 {
		t.Errorf("returned used VMID 101")
	}
}

func TestNextVMID_VmidsOutsideRangeIgnored(t *testing.T) {
	t.Parallel()
	// VMIDs in the disk range (9000+) must not block the VM range.
	// All of [VMIDRangeVMStart,VMIDRangeVMEnd] is free; returned ID is anywhere in that range.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(9000, 9001), nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
}

func TestVMIDRange_VMEndIs8999(t *testing.T) {
	t.Parallel()
	if pve.VMIDRangeVMEnd != 8999 {
		t.Errorf("VMIDRangeVMEnd: expected 8999, got %d", pve.VMIDRangeVMEnd)
	}
}

// TestNextVMID_5500Allocatable verifies that VMIDs in [5500,8999], formerly in the
// stemcell sub-range, are now allocatable as regular VM VMIDs.
func TestNextVMID_5500Allocatable(t *testing.T) {
	t.Parallel()
	// Fill 100..5499; only 5500..8999 remain free.
	all := make([]int, 0, 5500-100)
	for i := 100; i < 5500; i++ {
		all = append(all, i)
	}
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(all...), nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Randomised start: result is somewhere in [5500,8999].
	if id < 5500 || id > pve.VMIDRangeVMEnd {
		t.Errorf("expected free VMID in [5500,%d], got %d", pve.VMIDRangeVMEnd, id)
	}
}

func TestAllocateWithRetry_ZeroAttempts(t *testing.T) {
	t.Parallel()
	// maxAttempts ≤ 0 is normalized to 3; conflict on every call → exhausted.
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	conflictErr := errors.New("already exists")
	var callCount int
	_, err := pve.AllocateWithRetry(context.Background(), c,
		func(_ int) error {
			callCount++
			return conflictErr
		},
		func(err error) bool { return errors.Is(err, conflictErr) },
		0, // normalized to 3
	)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if callCount != 3 {
		t.Errorf("expected 3 calls (default), got %d", callCount)
	}
}

func TestNextVMID_NilListResourcesResponse(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return nil, nil
	})

	_, err := pve.NextVMID(context.Background(), c)
	if err == nil {
		t.Fatal("expected error for nil ListResources response, got nil")
	}
}

// WithNoBackoff exercises the deterministic, no-sleep retry path.
func TestAllocateWithRetry_NoBackoff(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	conflictErr := errors.New("already exists")
	attempts := 0
	id, err := pve.AllocateWithRetry(context.Background(), c,
		func(_ int) error {
			attempts++
			if attempts < 2 {
				return conflictErr
			}
			return nil
		},
		func(e error) bool { return errors.Is(e, conflictErr) },
		3,
		pve.WithNoBackoff(),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 2 {
		t.Errorf("expected 2 attempts, got %d", attempts)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range [%d,%d]", id, pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
}

func TestAllocateDiskWithRetry_Success(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	var created int
	id, err := pve.AllocateDiskWithRetry(context.Background(), c, "", "",
		func(vmid int) error { created = vmid; return nil },
		func(_ error) bool { return false },
		3,
		pve.WithNoBackoff(),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != created {
		t.Errorf("returned VMID %d != created VMID %d", id, created)
	}
	if id < pve.VMIDRangeDiskStart || id > pve.VMIDRangeDiskEnd {
		t.Errorf("disk VMID %d outside [%d,%d]", id, pve.VMIDRangeDiskStart, pve.VMIDRangeDiskEnd)
	}
}

func TestAllocateDiskWithRetry_ConflictThenSuccess(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	conflictErr := errors.New("already exists")
	attempts := 0
	id, err := pve.AllocateDiskWithRetry(context.Background(), c, "", "",
		func(_ int) error {
			attempts++
			if attempts < 3 {
				return conflictErr
			}
			return nil
		},
		func(e error) bool { return errors.Is(e, conflictErr) },
		5,
		pve.WithNoBackoff(),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 3 {
		t.Errorf("expected 3 attempts, got %d", attempts)
	}
	if id < pve.VMIDRangeDiskStart {
		t.Errorf("expected disk-range VMID, got %d", id)
	}
}

func TestAllocateDiskWithRetry_Exhausted(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	conflictErr := errors.New("already exists")
	_, err := pve.AllocateDiskWithRetry(context.Background(), c, "", "",
		func(_ int) error { return conflictErr },
		func(e error) bool { return errors.Is(e, conflictErr) },
		3,
		pve.WithNoBackoff(),
	)
	if err == nil {
		t.Fatal("expected exhausted error, got nil")
	}
}

func TestAllocateDiskWithRetry_NilCreateFunc(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(nil)
	_, err := pve.AllocateDiskWithRetry(context.Background(), c, "", "", nil, nil, 3)
	if err == nil {
		t.Fatal("expected error for nil create func, got nil")
	}
}

func TestNextVMID_VmidNullField(t *testing.T) {
	t.Parallel()
	// JSON entry where vmid is null must be skipped (pointer nil).
	// used: {100}; free: 101..8999 plus any others in the VM range.
	entry := sdkcluster.ListResourcesResponse{
		json.RawMessage(`{"vmid":null,"type":"node"}`),
		json.RawMessage(fmt.Sprintf(`{"vmid":%d}`, 100)),
	}
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return &entry, nil
	})

	id, err := pve.NextVMID(context.Background(), c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < pve.VMIDRangeVMStart || id > pve.VMIDRangeVMEnd {
		t.Errorf("VMID %d outside VM range", id)
	}
	if id == 100 {
		t.Errorf("returned used VMID 100")
	}
}

// ---- Randomised-start scatter tests ----

// TestNextVMIDInRange_AllFreeInRange verifies that with all slots free in a
// small range the returned VMID lands within that range.
func TestNextVMIDInRange_AllFreeInRange(t *testing.T) {
	t.Parallel()
	const rangeStart, rangeEnd = 100, 199
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	id, err := pve.NextVMID(context.Background(), c, pve.WithRange(rangeStart, rangeEnd))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id < rangeStart || id > rangeEnd {
		t.Errorf("VMID %d outside [%d,%d]", id, rangeStart, rangeEnd)
	}
}

// TestNextVMIDInRange_OnlyOneSlotFree verifies that when all IDs in a range
// are used except one, that one ID is always returned regardless of where
// the random scan starts. Runs multiple iterations to defeat luck.
func TestNextVMIDInRange_OnlyOneSlotFree(t *testing.T) {
	t.Parallel()
	const rangeStart, rangeEnd, freeID = 100, 199, 150
	all := make([]int, 0, rangeEnd-rangeStart)
	for i := rangeStart; i <= rangeEnd; i++ {
		if i != freeID {
			all = append(all, i)
		}
	}

	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(all...), nil
	})

	const iterations = 50
	for iter := 0; iter < iterations; iter++ {
		id, err := pve.NextVMID(context.Background(), c, pve.WithRange(rangeStart, rangeEnd))
		if err != nil {
			t.Fatalf("iter %d: unexpected error: %v", iter, err)
		}
		if id != freeID {
			t.Fatalf("iter %d: expected %d (only free slot), got %d", iter, freeID, id)
		}
	}
}

// TestNextVMIDInRange_ExhaustedRange verifies that a fully-used range returns
// an error. Uses multi-element ranges so WithRange accepts them (requires end > start).
func TestNextVMIDInRange_ExhaustedRange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		used  []int
		start int
		end   int
	}{
		{
			name:  "two-element range all used",
			used:  []int{300, 301},
			start: 300,
			end:   301,
		},
		{
			name:  "three-element range all used",
			used:  []int{400, 401, 402},
			start: 400,
			end:   402,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
				return buildResources(tc.used...), nil
			})
			_, err := pve.NextVMID(context.Background(), c, pve.WithRange(tc.start, tc.end))
			if err == nil {
				t.Fatal("expected error for exhausted range, got nil")
			}
		})
	}
}

// TestNextVMIDInRange_SpreadCheck runs NextVMID 200 times on a fully-free
// [100,1099] range and asserts that more than one distinct VMID is returned,
// confirming the randomised start scatters allocations rather than always
// returning the same ID.
func TestNextVMIDInRange_SpreadCheck(t *testing.T) {
	t.Parallel()
	const rangeStart, rangeEnd = 100, 1099
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	seen := make(map[int]struct{})
	const iterations = 200
	for i := 0; i < iterations; i++ {
		id, err := pve.NextVMID(context.Background(), c, pve.WithRange(rangeStart, rangeEnd))
		if err != nil {
			t.Fatalf("iter %d: unexpected error: %v", i, err)
		}
		if id < rangeStart || id > rangeEnd {
			t.Errorf("iter %d: VMID %d outside [%d,%d]", i, id, rangeStart, rangeEnd)
		}
		seen[id] = struct{}{}
	}
	if len(seen) <= 1 {
		t.Errorf("spread check failed: all %d iterations returned the same VMID (scatter not working)", iterations)
	}
}

// TestVMIDRangeTemplate_NoOverlapAndOrdered asserts that the template range
// [VMIDRangeTemplateStart, VMIDRangeTemplateEnd] does not overlap the VM range
// [VMIDRangeVMStart, VMIDRangeVMEnd] or the disk range
// [VMIDRangeDiskStart, VMIDRangeDiskEnd], and that Start < End for each range.
func TestVMIDRangeTemplate_NoOverlapAndOrdered(t *testing.T) {
	t.Parallel()

	// Each range must be internally ordered.
	if pve.VMIDRangeTemplateStart >= pve.VMIDRangeTemplateEnd {
		t.Errorf("template range not ordered: Start=%d >= End=%d",
			pve.VMIDRangeTemplateStart, pve.VMIDRangeTemplateEnd)
	}
	if pve.VMIDRangeVMStart >= pve.VMIDRangeVMEnd {
		t.Errorf("VM range not ordered: Start=%d >= End=%d",
			pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}
	if pve.VMIDRangeDiskStart >= pve.VMIDRangeDiskEnd {
		t.Errorf("disk range not ordered: Start=%d >= End=%d",
			pve.VMIDRangeDiskStart, pve.VMIDRangeDiskEnd)
	}

	// Template vs VM: no overlap ↔ template starts after VM ends, or template ends before VM starts.
	vmVsTemplate := pve.VMIDRangeTemplateStart > pve.VMIDRangeVMEnd || pve.VMIDRangeTemplateEnd < pve.VMIDRangeVMStart
	if !vmVsTemplate {
		t.Errorf("template range [%d,%d] overlaps VM range [%d,%d]",
			pve.VMIDRangeTemplateStart, pve.VMIDRangeTemplateEnd,
			pve.VMIDRangeVMStart, pve.VMIDRangeVMEnd)
	}

	// Template vs disk: no overlap.
	templateVsDisk := pve.VMIDRangeTemplateStart > pve.VMIDRangeDiskEnd || pve.VMIDRangeTemplateEnd < pve.VMIDRangeDiskStart
	if !templateVsDisk {
		t.Errorf("template range [%d,%d] overlaps disk range [%d,%d]",
			pve.VMIDRangeTemplateStart, pve.VMIDRangeTemplateEnd,
			pve.VMIDRangeDiskStart, pve.VMIDRangeDiskEnd)
	}

	// Spot-check expected values so a future refactor that changes the constants
	// is forced to update this test deliberately.
	if pve.VMIDRangeTemplateStart != 30000 {
		t.Errorf("VMIDRangeTemplateStart: expected 30000, got %d", pve.VMIDRangeTemplateStart)
	}
	if pve.VMIDRangeTemplateEnd != 30999 {
		t.Errorf("VMIDRangeTemplateEnd: expected 30999, got %d", pve.VMIDRangeTemplateEnd)
	}
}

// TestNextVMID_LockNotHeldDuringAPICall demonstrates that globalVMIDMu is NOT
// held while the PVE API call executes. A channel-blocking fake client stalls
// the API call. A second goroutine calls NextVMID concurrently and must
// complete before the first one unblocks, proving the lock is not held during
// the network round-trip.
//
// Without the B1 fix (lock held around API call), the second goroutine would
// block on the mutex until the first goroutine's stalled API call completes,
// making this test deadlock or time out.
func TestNextVMID_LockNotHeldDuringAPICall(t *testing.T) {
	t.Parallel()
	// gate controls when the first goroutine's API call unblocks.
	gate := make(chan struct{})
	// firstStarted is closed once goroutine-1's API call has begun.
	firstStarted := make(chan struct{})

	blockingClient := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		select {
		case <-firstStarted:
			// already closed by this goroutine on first invocation; a second
			// goroutine using a different client hits its own fast path.
		default:
			close(firstStarted)
		}
		// Block until gate is opened.
		<-gate
		return buildResources(), nil
	})

	fastClient := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	// Goroutine 1: starts the blocking API call.
	g1done := make(chan error, 1)
	go func() {
		_, err := pve.NextVMID(context.Background(), blockingClient)
		g1done <- err
	}()

	// Wait until goroutine-1's API call has started (first started signal).
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("goroutine-1 API call did not start within 5 s")
	}

	// Goroutine 2: must acquire the mutex and complete while goroutine-1 is
	// still blocked in its API call. If the lock were held during the API call,
	// this goroutine would block here until the gate is opened.
	g2done := make(chan error, 1)
	go func() {
		_, err := pve.NextVMID(context.Background(), fastClient)
		g2done <- err
	}()

	// Goroutine-2 must finish promptly (well before the 5 s gate).
	select {
	case err := <-g2done:
		if err != nil {
			t.Errorf("goroutine-2 NextVMID error: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(gate) // unblock goroutine-1 so the test can clean up
		t.Fatal("goroutine-2 was blocked while goroutine-1's API call was in flight; lock held during API call")
	}

	// Unblock goroutine-1 and verify it also completes cleanly.
	close(gate)
	select {
	case err := <-g1done:
		if err != nil {
			t.Errorf("goroutine-1 NextVMID error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("goroutine-1 did not complete after gate was opened")
	}
}

// TestRetryBackoff_RespectsContextCancel verifies that when the context is
// canceled during a backoff sleep, AllocateWithRetry returns immediately with
// a context error rather than sleeping for the full backoff duration. This
// validates the context-cancellation behavior of retryBackoff.
//
// The test installs a backoff function that would sleep 10s (far longer than
// the test timeout); the context is canceled within 100ms. The call must
// return well before the 10s sleep completes.
func TestRetryBackoff_RespectsContextCancel(t *testing.T) {
	t.Parallel()
	c := newVMIDClient(func(_ context.Context, _ *sdkcluster.ListResourcesParams) (*sdkcluster.ListResourcesResponse, error) {
		return buildResources(), nil
	})

	ctx, cancel := context.WithCancel(context.Background())

	conflictErr := errors.New("conflict: already exists")
	attempts := 0

	// inBackoff signals exactly once when the backoff func is invoked for
	// the first time. The cancel goroutine waits on it instead of sleeping
	// a fixed wall-clock interval, eliminating timing flakes on slow CI.
	// Buffered (cap 1) so the send never blocks even if the cancel
	// goroutine has not yet reached the receive (e.g. fast schedulers).
	inBackoff := make(chan struct{}, 1)
	var signalOnce sync.Once

	// Cancel the context the moment AllocateWithRetry enters its first
	// backoff sleep. The backoff func itself returns 10s, so if the cancel
	// path were broken the test would block for the full 10s and the
	// elapsed check below would fail.
	go func() {
		<-inBackoff
		cancel()
	}()

	start := time.Now()
	_, err := pve.AllocateWithRetry(ctx, c,
		func(_ int) error {
			attempts++
			return conflictErr // always conflict so retry is triggered
		},
		func(e error) bool { return errors.Is(e, conflictErr) },
		5,
		// Backoff of 10s: if context cancellation is not respected the test
		// would run for 10s; with the fix it returns within ~100ms.
		pve.WithBackoffFunc(func(_ error, _ int) time.Duration {
			signalOnce.Do(func() { inBackoff <- struct{}{} })
			return 10 * time.Second
		}),
	)

	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error after context cancel, got nil")
	}
	if elapsed > 30*time.Second {
		t.Errorf("AllocateWithRetry did not respect context cancel: elapsed %v (expected < 30s)", elapsed)
	}
	// The error must reflect context cancellation (wrapped or direct).
	if ctx.Err() == nil {
		t.Error("expected ctx.Err() to be non-nil after cancel")
	}
}

// ListNodes reports an empty node list; the standalone-membership
// fallback then surfaces the original corosync answer unchanged.
func (s *stubNodesService) ListNodes(context.Context) (*sdknodes.ListNodesResponse, error) {
	empty := sdknodes.ListNodesResponse{}
	return &empty, nil
}
