package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	sdkcluster "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/cluster"
	ns "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
)

// rootEvidenceFor builds root submission evidence for the fixture's root
// step with the given outcome and status.
func (f *unsubmittedRootFixtureState) rootEvidenceFor(
	outcome rootSubmissionOutcome, status int,
) rootSubmissionEvidence {
	step := f.record.Steps[0]
	return rootSubmissionEvidence{
		Operation: rootSubmissionOperation, AllocationID: f.record.ID, Step: step.ID,
		Call: strings.TrimPrefix(step.Kind, "vm."), Outcome: outcome, HTTPStatus: status,
		Message: "VM is locked (migrate)",
	}
}

// proxyRootEvidence is a 500 whose message is not one of PVE's pre-fork
// refusals, as a proxy in front of pveproxy might answer.
func (f *unsubmittedRootFixtureState) proxyRootEvidence() rootSubmissionEvidence {
	e := f.rootEvidenceFor(rootSubmissionRefused, 500)
	e.Message = "500 Internal Server Error: upstream connect error"
	return e
}

// addRootEvidence appends evidence to the record as the informational
// verification the guard writes at failure time, and moves the cleanup clock
// to one minute after that write, inside the quiet period.
func (f *unsubmittedRootFixtureState) addRootEvidence(t *testing.T, evidence ...rootSubmissionEvidence) {
	t.Helper()
	f.edit(t, func(record *aj.Record) {
		for _, e := range evidence {
			id, payload, err := aj.VerificationEvidence(e)
			if err != nil {
				t.Fatal(err)
			}
			record.Verifications = append(record.Verifications,
				aj.Verification{EvidenceID: id, EvidenceJSON: payload, Complete: true})
		}
	})
	f.now = f.record.UpdatedAt.Add(time.Minute)
}

func TestCleanupUnsubmittedRootQuietPeriodWaivedByRecordedRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		outcome rootSubmissionOutcome
		status  int
	}{
		{"clone refused 403", managedVMStepClone, rootSubmissionRefused, 403},
		{"clone refused 500 locked", managedVMStepClone, rootSubmissionRefused, 500},
		{"clone not sent", managedVMStepClone, rootSubmissionNotSent, 0},
		{"import refused 400", managedVMStepCreate, rootSubmissionRefused, 400},
		{"import not sent", managedVMStepCreate, rootSubmissionNotSent, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{kind: tc.kind})
			f.addRootEvidence(t, f.rootEvidenceFor(tc.outcome, tc.status))
			if _, quiet := unsubmittedRootQuietUntil(f.record, f.now); quiet {
				t.Fatal("a recorded refusal did not waive the quiet period")
			}
			got, err := f.cleanup(t)
			if err != nil {
				t.Fatalf("%s: %v", StorageAllocationDecisionFailure(err), unwrapCleanupTest(err))
			}
			requireUnsubmittedRootSettledWithEvidence(t, f, got)
			completion := got.Attempts[0].Completion.EvidenceJSON
			if !strings.Contains(completion, `"quiet_period_waived":true`) ||
				!strings.Contains(completion, `"root_submission":"`+string(tc.outcome)+`"`) {
				t.Fatalf("completion evidence does not record the waiver: %s", completion)
			}
		})
	}
}

// requireUnsubmittedRootSettledWithEvidence is requireUnsubmittedRootSettled
// for a fixture whose record gained a root submission verification after the
// fixture was built.
func requireUnsubmittedRootSettledWithEvidence(t *testing.T, f *unsubmittedRootFixtureState, got aj.Record) {
	t.Helper()
	requireUnsubmittedRootSettled(t, f, got)
	if !slices.Equal(got.Verifications[:len(f.record.Verifications)], f.record.Verifications) {
		t.Fatal("cleanup dropped the recorded root submission evidence")
	}
}

func TestCleanupUnsubmittedRootQuietPeriodKeptWithoutQualifyingRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence func(*unsubmittedRootFixtureState) []rootSubmissionEvidence
	}{
		{"no evidence", func(*unsubmittedRootFixtureState) []rootSubmissionEvidence { return nil }},
		{"unknown", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.rootEvidenceFor(rootSubmissionUnknown, 0)}
		}},
		{"answered 501", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.rootEvidenceFor(rootSubmissionRefused, 501)}
		}},
		{"answered 502", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.rootEvidenceFor(rootSubmissionRefused, 502)}
		}},
		{"answered 595", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.rootEvidenceFor(rootSubmissionRefused, 595)}
		}},
		{"not sent with a status", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.rootEvidenceFor(rootSubmissionNotSent, 500)}
		}},
		{"answered 500 by a proxy", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.proxyRootEvidence()}
		}},
		{"locked 500 then proxy 500", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{f.rootEvidenceFor(rootSubmissionRefused, 500), f.proxyRootEvidence()}
		}},
		{"refusal then unknown", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			return []rootSubmissionEvidence{
				f.rootEvidenceFor(rootSubmissionRefused, 500), f.rootEvidenceFor(rootSubmissionUnknown, 0),
			}
		}},
		{"evidence for another step", func(f *unsubmittedRootFixtureState) []rootSubmissionEvidence {
			e := f.rootEvidenceFor(rootSubmissionRefused, 500)
			e.Step = "attempt-0-step-1"
			return []rootSubmissionEvidence{e}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{age: time.Minute})
			if evidence := tc.evidence(f); len(evidence) > 0 {
				f.addRootEvidence(t, evidence...)
			}
			eligible := f.record.UpdatedAt.Add(15 * time.Minute).UTC().Format(time.RFC3339)
			text := f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "quiet period")
			if !strings.Contains(text, eligible) {
				t.Fatalf("CLI text = %q, want the eligible time %s", text, eligible)
			}
			if len(f.client.cluster.reads) != 0 {
				t.Fatal("cleanup read PVE inside the quiet period")
			}
		})
	}
}

func TestCleanupUnsubmittedRootRefusesForeignRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*rootSubmissionEvidence)
	}{
		{"another allocation", func(e *rootSubmissionEvidence) { e.AllocationID = "other-allocation" }},
		{"another call", func(e *rootSubmissionEvidence) { e.Call = managedVMCallCreate }},
	} {
		for _, age := range []time.Duration{time.Minute, 24 * time.Hour} {
			t.Run(tc.name+"/"+age.String(), func(t *testing.T) {
				f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
				e := f.rootEvidenceFor(rootSubmissionRefused, 500)
				tc.edit(&e)
				f.addRootEvidence(t, e)
				f.now = f.record.UpdatedAt.Add(age)
				f.refuseUnchanged(t, cleanupAttestedDecision(f.record.ID), "names another allocation or call")
			})
		}
	}
}

func TestRootSubmissionSettlesAcceptsNotSent(t *testing.T) {
	f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
	step := f.record.Steps[0]
	with := func(evidence ...rootSubmissionEvidence) aj.Record {
		record := f.record
		record.Verifications = slices.Clone(f.record.Verifications)
		for _, e := range evidence {
			id, payload, err := aj.VerificationEvidence(e)
			if err != nil {
				t.Fatal(err)
			}
			record.Verifications = append(record.Verifications,
				aj.Verification{EvidenceID: id, EvidenceJSON: payload, Complete: true})
		}
		return record
	}
	edited := func(outcome rootSubmissionOutcome, status int, edit func(*rootSubmissionEvidence)) aj.Record {
		e := f.rootEvidenceFor(outcome, status)
		edit(&e)
		return with(e)
	}
	for _, tc := range []struct {
		name    string
		record  aj.Record
		settles bool
		refusal bool
	}{
		{"answered 403", with(f.rootEvidenceFor(rootSubmissionRefused, 403)), true, true},
		{"answered 500 locked", with(f.rootEvidenceFor(rootSubmissionRefused, 500)), true, true},
		{"answered 500 missing config", edited(rootSubmissionRefused, 500, func(e *rootSubmissionEvidence) {
			e.Message = "API error 500: unable to find configuration file for VM 9000 on node 'pve-a'"
		}), true, true},
		{"answered 500 config exists", edited(rootSubmissionRefused, 500, func(e *rootSubmissionEvidence) {
			e.Message = "config file already exists"
		}), true, true},
		{"answered 500 by a proxy", with(f.proxyRootEvidence()), false, true},
		{"answered 500 lowercase locked", edited(rootSubmissionRefused, 500, func(e *rootSubmissionEvidence) {
			e.Message = "vm is locked"
		}), false, true},
		{"answered 500 with no message", edited(rootSubmissionRefused, 500, func(e *rootSubmissionEvidence) {
			e.Message = ""
		}), false, true},
		{"answered 403 with any message", edited(rootSubmissionRefused, 403, func(e *rootSubmissionEvidence) {
			e.Message = "Permission check failed"
		}), true, true},
		{"not sent", with(f.rootEvidenceFor(rootSubmissionNotSent, 0)), true, false},
		{"not sent and answered", with(f.rootEvidenceFor(rootSubmissionNotSent, 0),
			f.rootEvidenceFor(rootSubmissionRefused, 500)), true, false},
		{"no evidence", f.record, false, false},
		{"unknown", with(f.rootEvidenceFor(rootSubmissionUnknown, 0)), false, false},
		{"answered 501", with(f.rootEvidenceFor(rootSubmissionRefused, 501)), false, false},
		{"answered 502", with(f.rootEvidenceFor(rootSubmissionRefused, 502)), false, false},
		{"answered 595", with(f.rootEvidenceFor(rootSubmissionRefused, 595)), false, false},
		{"not sent with a status", with(f.rootEvidenceFor(rootSubmissionNotSent, 500)), false, false},
		{"not sent then unknown", with(f.rootEvidenceFor(rootSubmissionNotSent, 0),
			f.rootEvidenceFor(rootSubmissionUnknown, 0)), false, false},
		{"not sent for another allocation", edited(rootSubmissionNotSent, 0, func(e *rootSubmissionEvidence) {
			e.AllocationID = "other"
		}), false, false},
		{"not sent for another call", edited(rootSubmissionNotSent, 0, func(e *rootSubmissionEvidence) {
			e.Call = managedVMCallCreate
		}), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := rootSubmissionSettles(tc.record, step.ID); ok != tc.settles {
				t.Fatalf("rootSubmissionSettles = %t, want %t", ok, tc.settles)
			}
			if _, ok := rootSubmissionRefusal(tc.record, step.ID); ok != tc.refusal {
				t.Fatalf("rootSubmissionRefusal = %t, want %t", ok, tc.refusal)
			}
		})
	}
	withUPID := with(f.rootEvidenceFor(rootSubmissionRefused, 500))
	withUPID.Steps = slices.Clone(withUPID.Steps)
	withUPID.Steps[0].UPID = unsubmittedRootUPID("pve-a", "qmclone", "9000")
	if _, ok := rootSubmissionSettles(withUPID, step.ID); ok {
		t.Fatal("a step with a UPID settles")
	}
}

// ownTasksClient adds active task lists to the operator cleanup fixture, so
// the absence proof can run in the scope a same-agent retry uses.
type ownTasksClient struct {
	*unsubmittedRootClient
	active  map[string][]string
	failure map[string]error
	reads   []string
}

func (c *ownTasksClient) Nodes() ns.Service {
	return &ownTasksNodes{unsubmittedRootNodeService: c.nodes, c: c}
}
func (c *ownTasksClient) Cluster() sdkcluster.Service { return c.cluster }

type ownTasksNodes struct {
	*unsubmittedRootNodeService
	c *ownTasksClient
}

// ListTasks answers the active list the way PVE filters it, by the task's ID
// and type, and records which node and filter each read asked for.
func (n *ownTasksNodes) ListTasks(
	_ context.Context, node string, params *ns.ListTasksParams,
) (*ns.ListTasksResponse, error) {
	return activeTaskRows(node, params, n.c.active[node], n.c.failure[node], &n.c.reads)
}

// activeTaskRows filters upids as PVE's node task list does for an active
// listing and returns them as rows.
func activeTaskRows(
	node string, params *ns.ListTasksParams, upids []string, failure error, reads *[]string,
) (*ns.ListTasksResponse, error) {
	if params == nil || params.Source == nil || *params.Source != "active" {
		return nil, errors.New("task listing is not the active list")
	}
	read := node
	if params.Vmid != nil {
		read += "/" + jsonNumber(*params.Vmid)
	}
	if params.Typefilter != nil {
		read += "/" + *params.Typefilter
	}
	*reads = append(*reads, read)
	if failure != nil {
		return nil, failure
	}
	rows := ns.ListTasksResponse{}
	for _, upid := range upids {
		parts := strings.Split(upid, ":")
		kind, id := parts[5], parts[6]
		if params.Vmid != nil && id != jsonNumber(*params.Vmid) {
			continue
		}
		if params.Typefilter != nil && kind != *params.Typefilter {
			continue
		}
		raw, err := json.Marshal(map[string]any{"upid": upid, "node": parts[1], "type": kind, "id": id,
			"user": "root@pam", "starttime": 1})
		if err != nil {
			return nil, err
		}
		rows = append(rows, raw)
	}
	return &rows, nil
}

func jsonNumber(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// ownTasksAbsence runs the absence proof in the same-agent retry's scope
// against the fixture.
func ownTasksAbsence(t *testing.T, f *unsubmittedRootFixtureState, client *ownTasksClient) (aj.Verification, error) {
	t.Helper()
	deps := f.deps
	deps.PVE = client
	ctx := f.ctx(t)
	audit, err := AuditStorageAllocations(ctx, deps, f.journal, unsubmittedRootNodes)
	if err != nil {
		t.Fatal(err)
	}
	return observeUnsubmittedRootAbsence(ctx, deps, f.record, f.record.Steps[0], unsubmittedRootNodes, audit,
		unsubmittedRootOwnTasks)
}

func TestUnsubmittedRootOwnTasksScope(t *testing.T) {
	template := "9000"
	vmid := "4242"
	for _, tc := range []struct {
		name    string
		kind    string
		active  map[string][]string
		failure map[string]error
		want    string
	}{
		{name: "busy unrelated cluster", active: map[string][]string{
			"pve-a": {unsubmittedRootUPID("pve-a", "qmigrate", template)},
			"pve-b": {unsubmittedRootUPID("pve-b", "vzdump", "101"), unsubmittedRootUPID("pve-b", "qmclone", "9001")},
			"pve-c": {unsubmittedRootUPID("pve-c", "qmcreate", "4243")},
		}},
		{name: "busy unrelated cluster for an import", kind: managedVMStepCreate, active: map[string][]string{
			"pve-a": {unsubmittedRootUPID("pve-a", "qmclone", template)},
		}},
		{name: "clone of the template", active: map[string][]string{
			"pve-a": {unsubmittedRootUPID("pve-a", "qmclone", template)},
		}, want: "qmclone"},
		{name: "clone of the template on another node", active: map[string][]string{
			"pve-c": {unsubmittedRootUPID("pve-c", "qmclone", template)},
		}, want: "pve-c"},
		{name: "create at the VMID", kind: managedVMStepCreate, active: map[string][]string{
			"pve-b": {unsubmittedRootUPID("pve-b", "qmcreate", vmid)},
		}, want: "qmcreate"},
		{name: "any task at the VMID", active: map[string][]string{
			"pve-b": {unsubmittedRootUPID("pve-b", "qmstart", vmid)},
		}, want: vmid},
		{name: "unreadable task list", failure: map[string]error{"pve-c": errors.New("backend-secret")},
			want: `"pve-c"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{kind: tc.kind})
			f.addRootEvidence(t, f.rootEvidenceFor(rootSubmissionRefused, 500))
			client := &ownTasksClient{unsubmittedRootClient: f.client, active: tc.active, failure: tc.failure}
			proof, err := ownTasksAbsence(t, f, client)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("own-task scope refused: %v", err)
				}
				if !proof.Complete || !proof.AbsenceVerified || !proof.VMAbsenceVerified ||
					!strings.Contains(proof.EvidenceJSON, `"task_scope":"root_request_tasks_absent"`) {
					t.Fatalf("proof = %+v", proof)
				}
				for _, node := range unsubmittedRootNodes {
					if !slices.Contains(client.reads, node+"/4242") {
						t.Fatalf("task reads %v skipped node %s", client.reads, node)
					}
					clone := slices.Contains(client.reads, node+"/9000/qmclone")
					if clone != (tc.kind != managedVMStepCreate) {
						t.Fatalf("task reads %v, template read on %s = %t", client.reads, node, clone)
					}
				}
				return
			}
			if err == nil {
				t.Fatal("own-task scope accepted a task that could be the root request")
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "backend-secret") {
				t.Fatalf("refusal = %q, want it to name %s", err, tc.want)
			}
		})
	}
}

func TestUnsubmittedRootOwnTasksScopeRequiresSettlingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence []rootSubmissionOutcome
	}{
		{"no evidence", nil},
		{"unknown", []rootSubmissionOutcome{rootSubmissionUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := unsubmittedRootFixture(t, unsubmittedRootOptions{})
			for _, outcome := range tc.evidence {
				f.addRootEvidence(t, f.rootEvidenceFor(outcome, 0))
			}
			f.now = f.record.UpdatedAt.Add(24 * time.Hour)
			client := &ownTasksClient{unsubmittedRootClient: f.client}
			if _, err := ownTasksAbsence(t, f, client); err == nil {
				t.Fatal("own-task scope settled without a recorded refusal")
			}
			if len(client.reads) != 0 || len(f.client.cluster.reads) != 0 {
				t.Fatal("own-task scope read PVE without a recorded refusal")
			}
		})
	}
}
