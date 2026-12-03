package handlers

import (
	"errors"
	"strings"
	"testing"
)

// The absence proof reads the active task lists, then guests, storage, and
// HA. A root request that starts after the first task read and before the
// guest scan leaves no guest yet, so the proof reads the task lists again
// after the HA read. These tests change the task lists during the HA read.

func TestUnsubmittedRootOwnTasksScopeRereadsTasksAfterHA(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ownTasksClient)
		want   string
	}{
		{name: "create at the VMID appears", change: func(c *ownTasksClient) {
			c.active["pve-c"] = []string{unsubmittedRootUPID("pve-c", "qmcreate", "4242")}
		}, want: "qmcreate"},
		{name: "clone of the template appears", change: func(c *ownTasksClient) {
			c.active["pve-a"] = []string{unsubmittedRootUPID("pve-a", "qmclone", "9000")}
		}, want: "qmclone"},
		{name: "task list becomes unreadable", change: func(c *ownTasksClient) {
			c.failure["pve-b"] = errors.New("backend-secret")
		}, want: `"pve-b"`},
		{name: "unrelated task appears", change: func(c *ownTasksClient) {
			c.active["pve-a"] = []string{unsubmittedRootUPID("pve-a", "vzdump", "101")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			f.addRootEvidence(t, f.rootEvidenceFor(rootSubmissionRefused, 500))
			client := &ownTasksClient{unsubmittedRootClient: f.client,
				active: map[string][]string{}, failure: map[string]error{}}
			f.client.cluster.onRead = func() { tc.change(client) }
			_, err := ownTasksAbsence(t, f, client)
			if len(f.client.cluster.reads) != 1 {
				t.Fatalf("HA reads = %v, want one", f.client.cluster.reads)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("an unrelated task refused the own-task scope: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the proof missed a task that appeared after its first task read")
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "backend-secret") {
				t.Fatalf("refusal = %q, want it to name %s", err, tc.want)
			}
		})
	}
}

func TestUnsubmittedRootCleanupRereadsTasksAfterHA(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*unsubmittedRootClient)
	}{
		{name: "unrelated task appears", change: func(c *unsubmittedRootClient) {
			c.active["pve-a"] = []string{unsubmittedRootUPID("pve-a", "vzdump", "101")}
		}},
		{name: "task list becomes unreadable", change: func(c *unsubmittedRootClient) {
			c.taskListFailure["pve-c"] = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			f.client.cluster.onRead = func() { tc.change(f.client) }
			f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "active task list")
			if len(f.client.cluster.reads) != 1 {
				t.Fatalf("HA reads = %v, want one", f.client.cluster.reads)
			}
		})
	}
}
