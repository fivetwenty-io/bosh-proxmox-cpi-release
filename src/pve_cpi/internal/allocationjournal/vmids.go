package allocationjournal

import "sort"

// HeldVMIDs returns the target VMIDs of every step in every VM record of this
// namespace whose state is planned, submitted, observed, or
// reconciliation_required, including the handle's own record. The set covers
// targets on every node, but only the records this journal keeps: a CPI that
// writes another namespace or another journal directory holds VMIDs this read
// cannot see, so the set is not cluster-wide. It is sorted and free of
// duplicates and non-positive values. Disk records are left out because their
// VMIDs come from a separate synthetic range. A corrupt record fails the read,
// because a partial scan cannot show that a VMID is free.
func (h *Handle) HeldVMIDs() ([]int, error) {
	records, err := h.journal.List()
	if err != nil {
		return nil, err
	}
	held := map[int]bool{}
	for i := range records {
		r := &records[i]
		if r.Kind != "vm" || !holdsVMIDs(r.State) {
			continue
		}
		for s := range r.Steps {
			if id := r.Steps[s].Target.VMID; id > 0 {
				held[id] = true
			}
		}
	}
	ids := make([]int, 0, len(held))
	for id := range held {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids, nil
}

// holdsVMIDs reports whether a record in this state still owns its VMIDs.
func holdsVMIDs(s State) bool {
	switch s {
	case Planned, Submitted, Observed, ReconciliationRequired:
		return true
	default:
		return false
	}
}
