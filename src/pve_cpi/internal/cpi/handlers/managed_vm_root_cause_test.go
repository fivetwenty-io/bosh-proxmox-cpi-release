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
