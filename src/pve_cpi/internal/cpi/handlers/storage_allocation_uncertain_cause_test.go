package handlers

import (
	"errors"
	"strings"
	"testing"

	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
)

func TestStorageAllocationUncertainCauseKeepsTypeAndMark(t *testing.T) {
	cause := cpierrors.Retriable("pve busy")
	err := storageAllocationUncertainCause(nil, "VM root creation", cause)
	var typed *cpierrors.Error
	if !errors.As(err, &typed) {
		t.Fatalf("error is not a CPI error: %T", err)
	}
	if !cpierrors.IsType(err, cpierrors.TypeCloud) {
		t.Fatalf("error type is not Cloud: %v", err)
	}
	if typed.OkToRetry() {
		t.Fatal("a retriable cause made the uncertain error retriable")
	}
	if !cpierrors.IsDefinite(err) {
		t.Fatal("uncertain error lost the Definite mark")
	}
	if !errors.Is(err, cause) {
		t.Fatal("error chain does not reach the cause")
	}
	old := storageAllocationUncertain(nil, "VM root creation").Error()
	if !strings.HasPrefix(err.Error(), old+": ") || !strings.HasSuffix(err.Error(), "pve busy") {
		t.Fatalf("message %q does not extend %q with the cause", err.Error(), old)
	}
}

func TestStorageAllocationUncertainCauseBoundsText(t *testing.T) {
	long := strings.Repeat("x", 4096)
	err := storageAllocationUncertainCause(nil, "VM root creation", errors.New("first line "+long+"\nsecond\nthird"))
	text := err.Error()
	if strings.Contains(text, "\n") || strings.Contains(text, "second") {
		t.Fatalf("text keeps more than the first line: %q", text)
	}
	old := storageAllocationUncertain(nil, "VM root creation").Error() + ": "
	if !strings.HasPrefix(text, old+"first line ") {
		t.Fatalf("text lost the first line: %q", text)
	}
	if got := len(text) - len(old); got != 512 {
		t.Fatalf("cause text is %d bytes, want 512", got)
	}
	short := storageAllocationUncertainCause(nil, "VM root creation", errors.New("one line\nsecond"))
	if !strings.HasSuffix(short.Error(), ": one line") {
		t.Fatalf("short cause not cut at its first line: %q", short.Error())
	}
}

func TestStorageAllocationUncertainNilCauseUnchanged(t *testing.T) {
	const want = "storage allocation requires reconciliation at VM root creation"
	for name, got := range map[string]error{
		"plain":     storageAllocationUncertain(nil, "VM root creation"),
		"nil cause": storageAllocationUncertainCause(nil, "VM root creation", nil),
	} {
		if got.Error() != want {
			t.Errorf("%s: message %q, want %q", name, got.Error(), want)
		}
		if !cpierrors.IsDefinite(got) {
			t.Errorf("%s: lost the Definite mark", name)
		}
	}
}
