package pve

import (
	"slices"
	"testing"
)

// TestWithHeldVMIDsDropsNonPositiveValues checks the option itself, because
// NextVMID cannot show the filter: no range it accepts holds a VMID at or
// below zero, so a non-positive held value never changes its pick.
func TestWithHeldVMIDsDropsNonPositiveValues(t *testing.T) {
	t.Parallel()
	var opts allocOpts
	WithHeldVMIDs(0, 4241, -1, -4242)(&opts)
	WithHeldVMIDs(4243)(&opts)
	if want := []int{4241, 4243}; !slices.Equal(opts.heldVMIDs, want) {
		t.Fatalf("heldVMIDs = %v, want %v", opts.heldVMIDs, want)
	}
}
