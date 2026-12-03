package handlers

import (
	"context"
	"errors"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
)

// heldVMIDReadFailure marks a create that stopped because it could not read
// the VMIDs that open journal records hold. The read comes before the VMID
// pick, so nothing was sent to PVE and the attempt changed nothing. The retry
// loop returns it as it is, without spending a fallback attempt on it.
type heldVMIDReadFailure struct{ err error }

func (f heldVMIDReadFailure) Error() string { return f.err.Error() }
func (f heldVMIDReadFailure) Unwrap() error { return f.err }

// heldVMIDsReadKey carries a test's replacement for the held-VMID read on the
// request context.
type heldVMIDsReadKey struct{}

// withHeldVMIDsReadForTest returns a context whose held-VMID read calls read
// in place of Handle.HeldVMIDs. It rides the context rather than a package
// variable, so tests that set it can run in parallel. Production code never
// calls it.
func withHeldVMIDsReadForTest(ctx context.Context, read func(*aj.Handle) ([]int, error)) context.Context {
	return context.WithValue(ctx, heldVMIDsReadKey{}, read)
}

// managedVMHeldVMIDs reads the VMIDs that open journal records hold. When the
// read fails, no VMID can be shown to be free, so the create stops with a
// heldVMIDReadFailure. A corrupt record will not heal on its own, so that
// failure is permanent. Any other failure, such as an I/O error while the
// journal directory is listed, may pass, and since nothing was sent to PVE the
// Director may retry the call.
func managedVMHeldVMIDs(ctx context.Context, handle *aj.Handle) ([]int, error) {
	read := (*aj.Handle).HeldVMIDs
	if seam, ok := ctx.Value(heldVMIDsReadKey{}).(func(*aj.Handle) ([]int, error)); ok && seam != nil {
		read = seam
	}
	held, err := read(handle)
	if err == nil {
		return held, nil
	}
	const msg = "create_vm could not read the VMIDs that open allocations hold, so no VMID can be shown to be " +
		"free; nothing was sent to PVE"
	if errors.Is(err, aj.ErrCorrupt) {
		return nil, cpierrors.WrapAs(heldVMIDReadFailure{err}, cpierrors.TypeCloud,
			msg+"; a corrupt allocation journal record needs repair before any VM can be created")
	}
	return nil, cpierrors.WrapAs(heldVMIDReadFailure{err}, cpierrors.TypeRetriableCloud, msg)
}
