package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/qemu"
	sdkerrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// rootFailureClient answers every root creation call with err.
type rootFailureClient struct {
	pve.Client
	err error
}

type rootFailureQEMU struct {
	qemu.Service
	err error
}

type rootFailureNodes struct {
	nodes.Service
	err error
}

func (c *rootFailureClient) QEMU() qemu.Service {
	return &rootFailureQEMU{Service: c.Client.QEMU(), err: c.err}
}

func (c *rootFailureClient) Nodes() nodes.Service {
	return &rootFailureNodes{Service: c.Client.Nodes(), err: c.err}
}

func (q *rootFailureQEMU) Create(context.Context, string, map[string]any) (string, error) {
	return "", q.err
}

func (n *rootFailureNodes) CreateQemuClone(context.Context, string, string, *nodes.CreateQemuCloneParams) (*nodes.CreateQemuCloneResponse, error) {
	return nil, n.err
}

func rootFailureCase(t *testing.T, tc managedVMGuardCase, cause error) (*managedVMAllocation, *log.Observer) {
	t.Helper()
	m, fixture, _, _ := newManagedVMGuardCase(t, tc)
	logger, observer := log.NewObservedLogger(log.LevelDebug)
	m.deps.PVE = &rootFailureClient{Client: fixture, err: cause}
	m.deps.Logger = logger
	m.guard = nil
	if err := m.newGuard(); err != nil {
		t.Fatal(err)
	}
	return m, observer
}

func TestManagedVMRootFailureKeepsCause(t *testing.T) {
	const pveText = "VM is locked (migrate)"
	for _, tc := range []managedVMGuardCase{{}, {clone: true}} {
		cause := &sdkerrors.APIError{HTTPCode: 500, Message: pveText}
		m, observer := rootFailureCase(t, tc, cause)
		_, err := m.execute(context.Background(), nil)
		if err == nil {
			t.Fatal("root creation failure returned no error")
		}
		const phase = "requires reconciliation at VM root creation; no alternate allocation was attempted"
		if !strings.Contains(err.Error(), phase) {
			t.Fatalf("error %q lost the uncertain message", err)
		}
		if n := strings.Count(err.Error(), pveText); n != 1 {
			t.Fatalf("PVE message appears %d times in %q", n, err)
		}
		if strings.Count(err.Error(), "requires reconciliation") != 1 {
			t.Fatalf("uncertain message repeats inside %q", err)
		}
		if status, ok := pve.AnsweredStatus(err); !ok || status != 500 {
			t.Fatalf("AnsweredStatus = %d, %v; want 500, true", status, ok)
		}
		var typed *cpierrors.Error
		if !errors.As(err, &typed) || !cpierrors.IsType(err, cpierrors.TypeCloud) || typed.OkToRetry() || !cpierrors.IsDefinite(err) {
			t.Fatalf("error lost its type or marks: %#v", err)
		}
		record := m.handle.Record()
		if record.State != aj.ReconciliationRequired || record.Reason != "outcome requires reconciliation at VM root creation" {
			t.Fatalf("record = %s, %q", record.State, record.Reason)
		}
		warns := 0
		for _, entry := range observer.All() {
			if entry.Level != log.LevelWarn || !strings.Contains(entry.Message, "managed VM mutation failed") {
				continue
			}
			warns++
			for _, key := range []string{"allocation", "step", "call", "error"} {
				if _, ok := entry.Attrs[key]; !ok {
					t.Errorf("warning lacks %s: %+v", key, entry.Attrs)
				}
			}
			if !strings.Contains(fmt.Sprint(entry.Attrs["error"]), pveText) {
				t.Errorf("warning does not carry the PVE message: %+v", entry.Attrs)
			}
		}
		if warns != 1 {
			t.Fatalf("got %d mutation warnings, want 1", warns)
		}
	}
}

func TestManagedVMRootRefusedBeforeSendKeepsCause(t *testing.T) {
	m, _ := rootFailureCase(t, managedVMGuardCase{}, errors.New("must not be sent"))
	// A frozen shape that no longer matches the planned root target makes
	// createManagedVMRoot refuse before it reaches the guard.
	m.shape.vmStorage = "elsewhere"
	_, err := m.execute(context.Background(), nil)
	if err == nil {
		t.Fatal("refused root creation returned no error")
	}
	if !strings.Contains(err.Error(), "requires reconciliation at VM root creation") ||
		!strings.Contains(err.Error(), "managed root does not match frozen VM shape") {
		t.Fatalf("error %q does not name the refusal", err)
	}
	if !cpierrors.IsDefinite(err) {
		t.Fatalf("error lost the Definite mark: %v", err)
	}
}

// rootStepFailureClient lets the root call succeed and fails a later write
// inside createManagedVMRoot: the pool create before the root call, or the
// config write that follows a clone.
type rootStepFailureClient struct {
	pve.Client
	poolErr, configErr error
}

type rootStepFailurePools struct {
	pve.PoolService
	err error
}

type rootStepFailureNodes struct {
	nodes.Service
	err error
}

// Pools answers only CreatePool; the guard fixture has no pool service.
func (c *rootStepFailureClient) Pools() pve.PoolService {
	return &rootStepFailurePools{err: c.poolErr}
}

func (c *rootStepFailureClient) Nodes() nodes.Service {
	return &rootStepFailureNodes{Service: c.Client.Nodes(), err: c.configErr}
}

func (p *rootStepFailurePools) CreatePool(context.Context, string, string) error { return p.err }

// GetPoolComment reports the pool as missing, so the guard sends the create.
func (p *rootStepFailurePools) GetPoolComment(context.Context, string) (string, bool, error) {
	return "", false, nil
}

func (n *rootStepFailureNodes) UpdateQemuConfig(ctx context.Context, node, vmid string,
	params *nodes.UpdateQemuConfigParams) error {
	if n.err != nil {
		return n.err
	}
	return n.Service.UpdateQemuConfig(ctx, node, vmid, params)
}

// TestManagedVMRootStepFailureNamesReconciliationOnce covers a failure in a
// guarded write that is not the root call itself. The guard flattens that
// failure into its own reconciliation error, so the root creation error must
// not wrap it in a second "requires reconciliation" phrase.
func TestManagedVMRootStepFailureNamesReconciliationOnce(t *testing.T) {
	unanswered := &sdkerrors.APIError{HTTPCode: 596, Message: "Connection timed out"}
	for _, tc := range []struct {
		name  string
		root  managedVMGuardCase
		pool  string
		fails rootStepFailureClient
	}{
		{name: "config write after clone", root: managedVMGuardCase{clone: true},
			fails: rootStepFailureClient{configErr: unanswered}},
		{name: "pool create before import", pool: "bosh-pool",
			fails: rootStepFailureClient{poolErr: unanswered}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, fixture, _, _ := newManagedVMGuardCase(t, tc.root)
			m.shape.vmPool = tc.pool
			client := tc.fails
			client.Client = fixture
			m.deps.PVE = &client
			m.guard = nil
			if err := m.newGuard(); err != nil {
				t.Fatal(err)
			}
			_, err := m.execute(context.Background(), nil)
			if err == nil {
				t.Fatal("root step failure returned no error")
			}
			if n := strings.Count(err.Error(), "requires reconciliation"); n != 1 {
				t.Fatalf("\"requires reconciliation\" appears %d times in %q", n, err)
			}
			if !strings.Contains(err.Error(), "Connection timed out") {
				t.Fatalf("error %q lost the PVE cause", err)
			}
			var typed *cpierrors.Error
			if !errors.As(err, &typed) || typed.OkToRetry() || !cpierrors.IsDefinite(err) {
				t.Fatalf("error lost its type or marks: %#v", err)
			}
			if record := m.handle.Record(); record.State != aj.ReconciliationRequired {
				t.Fatalf("record = %s, want reconciliation_required", record.State)
			}
		})
	}
}
