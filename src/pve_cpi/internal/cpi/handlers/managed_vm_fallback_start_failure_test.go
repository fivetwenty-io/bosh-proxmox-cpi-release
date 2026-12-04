package handlers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/cpi"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
	sdkerrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

var errFallbackStartBlocked = errors.New("node list blocked once the first attempt closed")

// closedAttemptBlockClient fails every node list read once the record's first
// attempt is closed, which is after the in-call settlement has proved the
// root absent and before the fallback start can prove the closed attempt
// absent.
type closedAttemptBlockClient struct {
	*retryRootClient
	journal *aj.Journal
	blocked int
}

func (c *closedAttemptBlockClient) Nodes() nodes.Service {
	return &closedAttemptBlockNodes{Service: c.retryRootClient.Nodes(), c: c}
}

type closedAttemptBlockNodes struct {
	nodes.Service
	c *closedAttemptBlockClient
}

func (n *closedAttemptBlockNodes) ListNodes(ctx context.Context) (*nodes.ListNodesResponse, error) {
	record, found, err := n.c.journal.InspectVM("entry-agent")
	if err == nil && found && len(record.Attempts) > 0 && record.Attempts[0].Completion != nil {
		n.c.blocked++
		return nil, errFallbackStartBlocked
	}
	return n.Service.ListNodes(ctx)
}

// A qualifying root refusal settles inside the call with fallback budget
// left, and then the fallback start fails after the old attempt has closed.
// The call must not leave the record claiming a live attempt that has no
// step PVE knows about, and the Director may retry only a cleaned record.
func TestCreateVMFailedFallbackStartAfterInCallSettleIsSafe(t *testing.T) {
	one := 1
	c := newRetryRootCase(t, &one, &sdkerrors.APIError{HTTPCode: 500, Message: "VM is locked (migrate)"})
	blocking := &closedAttemptBlockClient{retryRootClient: c.client, journal: c.journal}
	c.deps.PVE = blocking
	c.dispatcher = cpi.NewDispatcher(log.NewNopLogger())
	RegisterAll(c.dispatcher, c.deps)

	resp := c.dispatchCreate(t)
	if resp.Error == nil || resp.Error.Type != wireCloudError || resp.Error.OkToRetry {
		t.Fatalf("answer = %+v, want a CloudError the Director does not retry", resp.Error)
	}
	if blocking.blocked == 0 {
		t.Fatal("the seam never blocked a read after the attempt closed")
	}
	record := c.record(t)
	// The record is not cleaned, so the Director must not retry. It holds
	// the closed attempt only, with no live attempt and no second VMID.
	if record.State != aj.ReconciliationRequired || len(record.Attempts) != 1 || !managedVMAttemptClosed(record) {
		t.Fatalf("record = %s with %+v, want reconciliation_required with one closed attempt", record.State, record.Attempts)
	}
	requireAttemptsClosedUnsubmitted(t, record, 1)
	if len(record.Steps) != 1 || record.Steps[0].Attempt != 0 {
		t.Fatalf("steps = %+v, want only the first attempt's step", record.Steps)
	}
	plan, err := activeStorageAllocationPlan(record)
	if err != nil {
		t.Fatal(err)
	}
	member, domain := map[string]uint64{}, map[string]uint64{}
	if err := addSiblingRecordBytes(member, domain, record, plan, time.Now()); err != nil {
		t.Fatal(err)
	}
	for key, bytes := range member {
		// The active plan is the closed attempt's, so it is counted once
		// through the plan and never again through the released step.
		want := uint64(0)
		for _, charge := range plan.Charges {
			if charge.CapacityKey == key {
				want += charge.Charge.Bytes
			}
		}
		if bytes != want {
			t.Fatalf("siblings are charged %d for %s, want %d once", bytes, key, want)
		}
	}
	if c.client.creates != 0 || c.client.rootCalls != 1 {
		t.Fatalf("creates=%d roots=%d, want the one refused root only", c.client.creates, c.client.rootCalls)
	}
}

// A root clone PVE answers with 408 or 429 may still have started a task, so
// it never qualifies for settlement. The Director gets a CloudError it does
// not retry, and the record stays in reconciliation_required with its attempt
// open and its charge held.
func TestCreateVMKeeps408And429RootAnswersForOperator(t *testing.T) {
	for _, code := range []int{408, 429} {
		for _, fallback := range []int{0, 1} {
			t.Run(fmt.Sprintf("%d fallback %d", code, fallback), func(t *testing.T) {
				c := newRetryRootCase(t, &fallback, &sdkerrors.APIError{HTTPCode: code, Message: "try again"})
				resp := c.dispatchCreate(t)
				if resp.Error == nil || resp.Error.Type != wireCloudError || resp.Error.OkToRetry {
					t.Fatalf("answer = %+v, want a CloudError without ok_to_retry", resp.Error)
				}
				record := c.record(t)
				if record.State != aj.ReconciliationRequired || len(record.Attempts) != 1 || managedVMAttemptClosed(record) {
					t.Fatalf("record = %s with %+v", record.State, record.Attempts)
				}
				for _, charge := range record.Steps[0].Charges {
					if charge.OutstandingBytes == 0 {
						t.Fatalf("the root charge was released: %+v", charge)
					}
				}
				if len(c.client.taskReads) != 0 || c.client.haReads != 0 || c.client.creates != 0 || c.client.rootCalls != 1 {
					t.Fatalf("tasks %v ha %d creates=%d roots=%d", c.client.taskReads, c.client.haReads,
						c.client.creates, c.client.rootCalls)
				}
			})
		}
	}
}
