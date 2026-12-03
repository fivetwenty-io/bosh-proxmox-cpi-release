package allocationjournal

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// writeHeldFixtureRecord persists a record in the given state straight into
// the namespace, so one test can cover every state without driving each
// transition through a handle.
func writeHeldFixtureRecord(t *testing.T, j *Journal, base Record, id string, state State, vmid int) {
	t.Helper()
	r := base
	r.ID = id
	r.State = state
	r.UpdatedAt = base.CreatedAt.Add(time.Second)
	st := step()
	st.Target.VMID = vmid
	st.State = Observed
	switch state {
	case Planned:
		st.State = Planned
	case Submitted:
		st.State = Submitted
		st.UPID = "UPID:node-a:clone"
	case ReconciliationRequired:
		r.Reason = "process crashed before recording UPID"
	case ReadyToReturn, Adopted:
		r.CID = "node-a/1"
	}
	r.Steps = []Step{st}
	switch state {
	case Adopted:
		r.Verifications = []Verification{{EvidenceID: "director-adoption", Complete: true, OwnershipVerified: true}}
	case Deleted, Cleaned:
		r.Verifications = []Verification{{
			EvidenceID: "verified-complete-cleanup", Complete: true, AbsenceVerified: true, ArtifactDispositionVerified: true,
		}}
	case VMDeletedRetained:
		st.VolIDs = []string{"nfs-a:101/vm-101-disk-0.qcow2"}
		r.Steps = []Step{st}
		evidenceID, evidenceJSON, err := VerificationEvidence(VMRetentionEvidence{VMID: vmid, RetainedArtifacts: []Target{{
			Node: st.Target.Node, Storage: st.Target.Storage, Backing: st.Target.Backing,
			IntendedVolume: "nfs-a:101/vm-101-disk-0.qcow2",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		r.Verifications = []Verification{{
			EvidenceID: evidenceID, Complete: true, VMAbsenceVerified: true,
			ArtifactDispositionVerified: true, EvidenceJSON: evidenceJSON,
		}}
	}
	if err := validateRecord(r); err != nil {
		t.Fatalf("fixture for %s is invalid: %v", state, err)
	}
	if err := atomicJSON(j.root, recordName(id), r, j.ops); err != nil {
		t.Fatal(err)
	}
}

func TestHandleHeldVMIDsCoversOpenStates(t *testing.T) {
	j, _ := fixture(t)
	h := acquireVM(t, j)
	defer closeHandle(t, h)
	own := h.Record()
	r := own
	st := step()
	st.Target.VMID = 4244
	r.Steps = []Step{st}
	save(t, h, r)

	states := []struct {
		id    string
		state State
		vmid  int
	}{
		{"00000000-0000-4000-8000-000000000001", Planned, 4240},
		{"00000000-0000-4000-8000-000000000002", Submitted, 4241},
		{"00000000-0000-4000-8000-000000000003", Observed, 4242},
		{"00000000-0000-4000-8000-000000000004", ReconciliationRequired, 4243},
		{"00000000-0000-4000-8000-000000000005", ReadyToReturn, 4250},
		{"00000000-0000-4000-8000-000000000006", Adopted, 4251},
		{"00000000-0000-4000-8000-000000000007", Deleted, 4252},
		{"00000000-0000-4000-8000-000000000008", Cleaned, 4253},
		{"00000000-0000-4000-8000-000000000009", VMDeletedRetained, 4254},
	}
	for _, s := range states {
		writeHeldFixtureRecord(t, j, own, s.id, s.state, s.vmid)
	}
	// A second open record repeats a VMID, and a disk record uses a synthetic one.
	writeHeldFixtureRecord(t, j, own, "00000000-0000-4000-8000-00000000000a", Planned, 4240)
	disk := own
	disk.ID = "00000000-0000-4000-8000-00000000000b"
	disk.Kind = "disk"
	disk.AgentID = ""
	token, err := DiskCorrelationToken(disk.ID)
	if err != nil {
		t.Fatal(err)
	}
	disk.DiskToken = token
	disk.State = Planned
	dst := step()
	dst.Target.VMID = 4260
	disk.Steps = []Step{dst}
	if err = atomicJSON(j.root, recordName(disk.ID), disk, j.ops); err != nil {
		t.Fatal(err)
	}

	got, err := h.HeldVMIDs()
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{4240, 4241, 4242, 4243, 4244}; !reflect.DeepEqual(got, want) {
		t.Fatalf("held VMIDs = %v, want %v", got, want)
	}
}

func TestHandleHeldVMIDsFailsOnCorruptRecord(t *testing.T) {
	j, dir := fixture(t)
	h := acquireVM(t, j)
	defer closeHandle(t, h)
	own := h.Record()
	id := "00000000-0000-4000-8000-000000000001"
	writeHeldFixtureRecord(t, j, own, id, Planned, 4240)
	if got, err := h.HeldVMIDs(); err != nil || !reflect.DeepEqual(got, []int{4240}) {
		t.Fatalf("before corruption: %v %v", got, err)
	}
	path := filepath.Join(dir, pathKey("namespace"), recordName(id))
	if err := os.WriteFile(path, []byte(`{"version":1,"id"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := h.HeldVMIDs(); err == nil {
		t.Fatalf("corrupt record read as %v", got)
	}
}
