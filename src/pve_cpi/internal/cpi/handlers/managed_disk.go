package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/config"
	cpierrors "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/errors"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	inv "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/storageinventory"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/storageplacement"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/vmcid"
)

type managedDiskRequest struct {
	deps                        Deps
	selection                   *StoragePlacementSelection
	collector                   *inv.Collector
	inventory                   *inv.Snapshot
	plan                        *StorageAllocationPlan
	ledger                      inv.Ledger
	id, token, format, hint, az string
	// requested is the explicit format the request asked for, or "" when the
	// planned pool's type decides. format is the result for the current plan.
	requested     string
	resolver      *layeredResolver
	retain        *bool
	sizeGiB       int
	opts          map[string]string
	tags          map[string]string
	iterator      *StoragePlanIterator
	journal       *aj.Journal
	budget        int
	failedTargets map[string]bool
}

func createManagedDisk(ctx context.Context, deps Deps, args []json.RawMessage, selection *StoragePlacementSelection, sizeMB int, cp createDiskCloudProperties, hint string, resolver *layeredResolver) (result any, retErr error) {
	defer func() {
		event := "allocation"
		if retErr != nil {
			event = "rejection"
		}
		deps.recordStoragePlacement(ctx, selection, event)
	}()
	defer func() {
		if retErr == nil {
			return
		}
		var cloud *cpierrors.Error
		if errors.As(retErr, &cloud) {
			return
		}
		var plan *StoragePlanError
		if errors.As(retErr, &plan) {
			retErr = plan.CPI()
			return
		}
		retErr = cpierrors.Cloud("create_disk: managed allocation failed; inspect the allocation journal and PVE read permissions")
	}()
	// storageJournalConfigError refuses every configuration that
	// ValidateStoragePlacementAllocation refuses, with text that names the
	// cause. Enrollment is checked when the journal opens below.
	if err := storageJournalConfigError(deps.Config); err != nil {
		return nil, err
	}
	// The journal opens and admission runs above planning so the plan can see
	// what in-flight siblings have already claimed. Both are scoped to every
	// node in the cluster rather than to the nodes planning discovers, which
	// costs one cluster-wide scan per disk create and widens the absence proof.
	clusterNodes, err := clusterNodeNames(ctx, deps)
	if err != nil {
		return nil, err
	}
	journal, err := openStorageAllocationJournal(ctx, deps, clusterNodes)
	if err != nil {
		return nil, err
	}
	allocation := ""
	defer func() {
		if err := journal.Close(); err != nil {
			result = nil
			retErr = managedDiskJournalCloseError(allocation)
		}
	}()
	// Admission validates retained remote provenance before a new allocation is
	// introduced. CreateDisk also checks all historical shortened-token values.
	// Its records are the one scan sibling accounting reads.
	audit, err := admitStorageAllocation(ctx, deps, journal, clusterNodes)
	if err != nil {
		return nil, err
	}
	m, err := prepareManagedDisk(ctx, deps, selection, sizeMB, cp, hint, resolver, audit.Records)
	if err != nil {
		return nil, err
	}
	allocation = m.id
	intent, err := storageJournalIntent("create_disk", args, selection, m.inventory, m.plan)
	if err != nil {
		return nil, err
	}
	handle, err := journal.CreateDisk(ctx, m.id, intent)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := handle.Close(); err != nil {
			result = nil
			retErr = cpierrors.Cloud("allocation %s ownership lock close failed; inspect retained evidence before retrying", m.id)
		}
	}()
	m.journal = journal
	return m.execute(ctx, handle)
}

// managedDiskJournalCloseError names the allocation the operator has to inspect
// after a failed journal close. The journal now opens above planning, so a
// close failure can happen before an allocation identifier exists, and the
// message says so rather than naming an empty allocation.
func managedDiskJournalCloseError(allocation string) error {
	if allocation == "" {
		return cpierrors.Cloud("create_disk: allocation journal close failed; inspect retained evidence before retrying")
	}
	return cpierrors.Cloud("allocation %s journal close failed; inspect retained evidence before retrying", allocation)
}

// prepareManagedDisk ranks a persistent allocation. siblings is the record
// slice the admission audit already read, and its in-flight claims are charged
// against every candidate before the ranking runs. A caller with no journal
// open, such as the plan diagnostic, passes nil and ranks against the snapshot
// alone.
func prepareManagedDisk(ctx context.Context, deps Deps, selection *StoragePlacementSelection, sizeMB int, cp createDiskCloudProperties, hint string, resolver *layeredResolver, siblings []aj.Record) (*managedDiskRequest, error) {
	bytes, gib, err := managedDiskSize(sizeMB)
	if err != nil {
		return nil, err
	}
	format, err := managedDiskFormat(deps, resolver)
	if err != nil {
		return nil, err
	}
	// Allocation identity and deterministic seed exist before the first rank.
	id, err := aj.NewAllocationID()
	if err != nil {
		return nil, err
	}
	token, err := aj.DiskCorrelationToken(id)
	if err != nil {
		return nil, err
	}
	seed, err := storageplacement.NewSeed()
	if err != nil {
		return nil, err
	}
	nodes, err := managedDiskNodes(ctx, deps, cp, hint)
	if err != nil {
		return nil, err
	}
	collector, err := inv.NewCollector(inv.PVESource{Client: deps.PVE}, inv.Options{})
	if err != nil {
		return nil, err
	}
	discovery := managedDiskDiscovery(selection.Persistent, nodes)
	// The collector stamps the snapshot from this process's wall clock here,
	// because no clock is injected, so reading the clock immediately before
	// discovery gives sibling accounting the moment the observation began.
	snapshotStart := time.Now().UTC()
	snapshot, err := collector.Discover(ctx, selection.Policy, discovery)
	if err != nil {
		return nil, err
	}
	siblingMember, siblingDomain, err := managedDiskSiblingBytes(siblings, id, snapshotStart)
	if err != nil {
		return nil, err
	}
	observed := &managedDiskRequest{deps: deps, selection: selection, collector: collector, inventory: snapshot}
	budget, _ := createDiskAttemptBudgets(deps)
	for attempt := 0; attempt < budget; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		planningNodes, e := managedDiskPlanningNodes(ctx, deps, hint, nodes, snapshot.Nodes())
		if e != nil {
			return nil, e
		}
		observed.inventory = snapshot
		request := StoragePlanRequest{OnCandidateRejected: deps.storageCandidateRejectionObserver(ctx, selection), Selection: selection, Inventory: snapshot, Groups: []StoragePlanNodeGroup{{AZ: cp.AvailabilityZone, Nodes: planningNodes}}, Namespace: deps.Config.StoragePlacementNamespace, AllocationKey: id, Seed: seed, SeedSet: true, PersistentBytes: bytes, SearchBudget: 10000}
		request.SiblingMemberBytes = siblingMember
		request.SiblingDomainBytes = siblingDomain
		iterator, e := NewStoragePlanIterator(request)
		if e != nil {
			return observed, e
		}
		observed.iterator = iterator
		plan, e := iterator.Next(ctx)
		if e != nil {
			return observed, e
		}
		if hint != "" {
			node, e := hintNodeBeforeSubmission(ctx, deps, hint)
			if e != nil {
				return nil, e
			}
			if node != plan.Node {
				snapshot, e = collector.Refresh(ctx, snapshot)
				if e != nil {
					return nil, e
				}
				continue
			}
		}
		ledger := inv.NewLedger()
		for chargeIndex := range plan.Charges {
			charge := &plan.Charges[chargeIndex]
			ledger, e = ledger.WithPlanned(snapshot, charge.Charge)
			if e != nil {
				return nil, e
			}
		}
		managed := &managedDiskRequest{deps: deps, selection: selection, collector: collector, inventory: snapshot, plan: plan, ledger: ledger, id: id, token: token, requested: format, resolver: resolver, retain: cp.RetainOnDelete, hint: hint, az: cp.AvailabilityZone, sizeGiB: gib, tags: cp.Tags, iterator: iterator, budget: budget}
		if e := managed.applyTargetFormat(ctx, plan); e != nil {
			return nil, e
		}
		return managed, nil
	}
	return nil, cpierrors.Cloud("create_disk: hinted VM kept migrating; no allocation submitted")
}

// managedDiskSiblingBytes turns the journal records a caller already holds into
// the two byte maps that seed a persistent ranking. A persistent allocation
// carries no instance group, so the group is empty and the scope is none. Both
// of those cut the sibling group key to empty, the counts come back nil, and
// the ranking on this path is never partitioned by sibling count. self is this
// allocation's own identifier, which is always skipped so a retry stays on the
// share it already holds.
func managedDiskSiblingBytes(records []aj.Record, self string, start time.Time) (member, domain map[string]uint64, err error) {
	member, domain, _, err = siblingCharges(records, self, "", config.StorageAntiAffinityScopeNone, start)
	if err != nil {
		return nil, nil, err
	}
	return member, domain, nil
}

func managedDiskSize(sizeMB int) (uint64, int, error) {
	if sizeMB <= 0 || uint64(sizeMB) > uint64(math.MaxInt64)/(1<<20) {
		return 0, 0, cpierrors.Cloud("create_disk: size exceeds supported allocation range")
	}
	bytes, err := inv.RoundBytes(uint64(sizeMB)*(1<<20), 1<<30)
	if err != nil || bytes > math.MaxInt64 {
		return 0, 0, cpierrors.Cloud("create_disk: rounded size exceeds supported allocation range")
	}
	return bytes, int(bytes / (1 << 30)), nil
}

// managedDiskHintNode returns the node the hinted VM lives on now. It reads
// the offline-tolerant guest listing, so a node the quorate cluster reports
// offline is left out instead of stalling every hint read through the
// listing's retries and then failing create_disk. A VM found on a listed node
// settles the answer, because a VMID names one guest.
//
// When the VM is on no listed node and a node was left out, the VM may be on
// that node. The left-out nodes are then listed again with the strict retry
// budget, which rides out a corosync blip that dropped a node whose guests
// kept running, and a VM found there settles the answer too. When the VM still
// isn't found, the call fails retriable and names the nodes, because no disk
// can be created for a VM on a node that can't answer, and because PVE HA may
// have moved the VM between the two listings. Only a listing that left
// nothing out can say the VM does not exist.
//
// The errors never say whether an allocation was submitted, because some
// callers ask after a submission. hintNodeBeforeSubmission adds that for the
// callers that ask before one.
func managedDiskHintNode(ctx context.Context, deps Deps, hint string) (string, error) {
	parsedHint, err := vmcid.Parse(hint)
	if err != nil {
		return "", cpierrors.Cloud("create_disk: vm_cid hint must identify an existing VM")
	}
	vmid := parsedHint.VMID
	guests, offline, err := pve.ListGuestsAuthoritativeTolerant(ctx, deps.PVE, deps.Log(ctx))
	if err != nil {
		return "", cpierrors.Wrap(err, "create_disk: current hinted VM location observation failed")
	}
	node, err := hintedGuestNode(guests, vmid)
	if err != nil || node != "" {
		return node, err
	}
	if len(offline) == 0 {
		return "", cpierrors.Cloud("create_disk: hinted VM does not exist")
	}
	notOnline := fmt.Sprintf("create_disk: hinted VM is not on any online node, and the cluster reports %s offline",
		strings.Join(offline, ", "))
	again, err := pve.ListMemberGuests(ctx, deps.PVE, deps.Log(ctx), offline)
	if err != nil {
		return "", cpierrors.Wrap(err, notOnline)
	}
	node, err = hintedGuestNode(again, vmid)
	if err != nil || node != "" {
		return node, err
	}
	return "", cpierrors.Retriable("%s, and listing it again did not find the VM there either", notOnline)
}

// hintedGuestNode returns the node of the guest with vmid in guests, or "" when
// none has it. Two nodes listing the same VMID make the location ambiguous.
func hintedGuestNode(guests []pve.GuestRef, vmid int) (string, error) {
	node := ""
	for _, guest := range guests {
		if guest.VMID == vmid {
			if node != "" && node != guest.Node {
				return "", cpierrors.Cloud("create_disk: hinted VM has ambiguous current location")
			}
			node = guest.Node
		}
	}
	return node, nil
}

// hintNodeBeforeSubmission is managedDiskHintNode for a caller that asks before
// any allocation is submitted, so a failure can say that nothing was.
func hintNodeBeforeSubmission(ctx context.Context, deps Deps, hint string) (string, error) {
	node, err := managedDiskHintNode(ctx, deps, hint)
	if err != nil {
		return "", cpierrors.Wrap(err, "create_disk: no allocation submitted")
	}
	return node, nil
}

func managedDiskNodes(ctx context.Context, deps Deps, cp createDiskCloudProperties, hint string) ([]string, error) {
	nodes := []string{}
	add := func(node string) {
		if node != "" && !slices.Contains(nodes, node) {
			nodes = append(nodes, node)
		}
	}
	switch {
	case hint != "":
		node, err := hintNodeBeforeSubmission(ctx, deps, hint)
		if err != nil {
			return nil, err
		}
		add(node)
	case cp.Node != "":
		add(cp.Node)
	case cp.AvailabilityZone != "":
		azNodes, ok := deps.Config.AZCandidates(cp.AvailabilityZone)
		if !ok {
			return nil, cpierrors.Cloud("create_disk: unknown availability zone %q", cp.AvailabilityZone)
		}
		for _, node := range azNodes {
			add(node)
		}
	default:
		add(deps.Config.Node)
		if deps.Config.Placement != nil {
			zones := make([]string, 0, len(deps.Config.Placement.AZMap))
			for zone := range deps.Config.Placement.AZMap {
				zones = append(zones, zone)
			}
			sort.Strings(zones)
			for _, zone := range zones {
				for _, node := range deps.Config.Placement.AZMap[zone] {
					add(node)
				}
			}
		}
	}
	// Observe the configured migration destinations at the initial generation.
	if hint != "" {
		add(deps.Config.Node)
		if deps.Config.Placement != nil {
			for _, ns := range deps.Config.Placement.AZMap {
				for _, node := range ns {
					add(node)
				}
			}
		}
	}
	if len(nodes) == 0 {
		return nil, cpierrors.Cloud("create_disk: no configured node for shared storage allocation")
	}
	return nodes, nil
}

func (m *managedDiskRequest) executeAttempt(ctx context.Context, handle *aj.Handle) (any, error) {
	if len(m.plan.Targets) != 1 || m.plan.Targets[0].Role != "persistent" {
		return nil, cpierrors.Cloud("create_disk: invalid persistent allocation plan")
	}
	target := m.plan.Targets[0]
	release, err := m.deps.Inflight.acquire(ctx, target.Node, m.deps.Config.MaxInflightPerNodeLimit())
	if err != nil {
		return nil, err
	}
	defer release()
	vmid, err := pve.NextDiskVMID(ctx, m.deps.PVE, target.Node, target.StorageID, pve.WithRange(m.deps.Config.DiskVMIDRangeStart, m.deps.Config.DiskVMIDRangeEnd))
	if err != nil {
		return nil, cpierrors.Cloud("allocation %s: allocation VMID observation failed; no mutation submitted", m.id)
	}
	name, err := pve.AllocationVolumeName(vmid, m.plan.Namespace, m.id, m.format)
	if err != nil {
		return nil, err
	}
	volume := fmt.Sprintf("%s:%d/%s", target.StorageID, vmid, name)
	cid, err := m.cid(volume)
	if err != nil {
		return nil, err
	}
	if m.deps.Config.DetachedDiskParkedEnabled() {
		// This asks whether anything names the new volume or carries the new
		// token, not which volume a disk is, so it keeps the variant that
		// matches a slot by name under any serial, and verifyBirthAbsence
		// below proves the volume itself is absent.
		identity, e := pve.ResolveDiskIdentityMatchingName(ctx, m.deps.PVE, m.deps.Log(ctx), volume, m.token, parkerReadConfigFor(m.deps))
		if e != nil {
			return nil, cpierrors.Cloud("allocation %s: shortened-token ownership observation failed; no mutation submitted", m.id)
		}
		if identity.Holder.Found || identity.Intent != nil || len(identity.Unused) > 0 {
			return nil, cpierrors.Cloud("allocation %s shortened token collision; no volume allocated", m.id)
		}
	}
	if err := m.verifyBirthAbsence(ctx, target.Node, volume); err != nil {
		return nil, err
	}
	if err := m.revalidate(ctx); err != nil {
		return nil, err
	}
	birthTarget := aj.Target{Node: target.Node, Storage: target.StorageID, Backing: target.BackingKey, VMID: vmid, IntendedVolume: volume}
	parameters, err := aj.MutationParameters(map[string]any{"version": 1, mutationKindField: "persistent_birth", "absence_verified": true})
	if err != nil {
		return nil, err
	}
	step, err := storageMutationIntent(handle, "create_persistent_volume", birthTarget, m.plan.Charges, parameters)
	if err != nil {
		return nil, err
	}
	// Check location immediately before the synchronous mutation. A change here
	// stops with retained intent, rather than falling through to legacy storage.
	if m.hint != "" {
		node, e := managedDiskHintNode(ctx, m.deps, m.hint)
		if e != nil || node != target.Node {
			return nil, storageAllocationUncertain(handle, "pre-allocation hint recheck")
		}
	}
	for chargeIndex := range m.plan.Charges {
		charge := &m.plan.Charges[chargeIndex]
		m.ledger, err = m.ledger.Submit(charge.Charge.ID)
		if err != nil {
			return nil, err
		}
	}
	returned, err := m.deps.PVE.Storage().CreateVolume(ctx, target.Node, target.StorageID, m.sizeGiB, m.format, vmid, name)
	if err != nil {
		if fields, known := managedDiskValidationRejection(err); known {
			return nil, &managedDiskRejected{volume: volume, fields: fields}
		}
		return nil, storageAllocationUncertain(handle, "persistent volume submission")
	}
	if returned != "" && returned != volume {
		return nil, storageAllocationUncertain(handle, "persistent volume identity mismatch")
	}
	if err = m.observeVolume(ctx, volume); err != nil {
		return nil, storageAllocationUncertain(handle, "persistent volume readback")
	}
	if err = storageMutationObserved(handle, step, []string{volume}, true); err != nil {
		return nil, storageAllocationUncertain(handle, "persistent acquired-charge persistence")
	}
	records := m.ledger.Records()
	for chargeIndex := range records {
		charge := &records[chargeIndex]
		proof, e := m.collector.MarkCompletion(*charge, volume, true, true)
		if e != nil {
			return nil, storageAllocationUncertain(handle, "persistent completion proof")
		}
		m.ledger, e = m.ledger.Acquire(charge.Charge.ID, proof)
		if e != nil {
			return nil, storageAllocationUncertain(handle, "persistent ledger acquisition")
		}
	}
	if m.deps.Config.DetachedDiskParkedEnabled() {
		// The volume the create call above returned and the readback
		// confirmed is the one this request made, and the park carries that.
		if err = m.park(ctx, handle, cid, pve.VolumeCreatedByThisRequest(volume)); err != nil {
			return nil, storageAllocationUncertain(handle, "persistent parker completion")
		}
	}
	if err = m.applyTags(ctx, handle, cid, volume); err != nil {
		return nil, storageAllocationUncertain(handle, "persistent VM metadata completion")
	}
	record := handle.Record()
	record.CID = cid
	record.State = aj.ReadyToReturn
	if err = handle.Save(record); err != nil {
		return nil, storageAllocationUncertain(handle, "exact disk CID persistence")
	}
	return cid, nil
}

func (m *managedDiskRequest) cid(volume string) (string, error) {
	// The canonical volid already records the storage ID. Repeating it in
	// metadata can push ordinary NFS names past the Director's CID limit.
	meta := &pve.DiskCIDMeta{AZ: m.az, Opts: m.opts, Format: m.format, Anchor: m.deps.Config.DetachedDiskParkedEnabled()}
	if meta.Anchor {
		meta.ID = m.token
	}
	cid, err := pve.EncodeDiskCIDCompressed(volume, meta)
	if err != nil {
		return "", err
	}
	if len(cid) > pve.DiskCIDLengthTarget {
		return "", cpierrors.Cloud("create_disk: encoded managed disk CID exceeds %d characters before allocation", pve.DiskCIDLengthTarget)
	}
	return cid, nil
}

func (m *managedDiskRequest) revalidate(ctx context.Context) error {
	snapshot, ledger, err := RevalidateStorageAllocationPlan(ctx, m.collector, m.inventory, m.inventory, m.selection, m.plan, m.ledger, time.Now)
	if err != nil {
		return err
	}
	m.inventory = snapshot
	m.ledger = ledger
	return nil
}

func (m *managedDiskRequest) observeVolume(ctx context.Context, volume string) error {
	locator, id, ok := pve.ParseAllocationVolumeID(volume)
	if !ok || id != m.id || locator != pve.AllocationNamespaceLocator(m.plan.Namespace) {
		return fmt.Errorf("allocation provenance mismatch")
	}
	target := m.plan.Targets[0]
	_, bare, err := pve.ParseDiskCID(volume)
	if err != nil {
		return err
	}
	info, err := m.deps.PVE.Nodes().GetStorageContent(ctx, target.Node, target.StorageID, bare)
	if err != nil {
		return err
	}
	if info == nil || info.Size <= 0 || uint64(info.Size) != target.VirtualBytes || info.Format != m.format {
		return fmt.Errorf("volume format or size readback mismatch")
	}
	return nil
}

// Atomic selection can win without activating a set-managed allocation. Keep
// legacy format/performance/profile resolution intact while passing only the
// atomic winning pool or tier into the old storage selector.
func managedDiskLegacyResolver(r *layeredResolver, selection *StoragePlacementSelection) *layeredResolver {
	if selection.Persistent == nil || !selection.Persistent.Atomic {
		return r
	}
	cloned := *r
	cloned.layers = make([]map[string]any, len(r.layers))
	for i, layer := range r.layers {
		cloned.layers[i] = map[string]any{}
		for key, value := range layer {
			if key != "storage_pool" && key != "storage" && key != "storage_tier" {
				cloned.layers[i][key] = value
			}
		}
	}
	key := "storage_pool"
	if selection.Persistent.Kind == "tier" {
		key = "storage_tier"
	}
	if len(cloned.layers) == 0 {
		cloned.layers = append(cloned.layers, map[string]any{})
	}
	cloned.layers[0][key] = strings.TrimSpace(selection.Persistent.Value)
	return &cloned
}

// managedDiskFormat returns the format a managed persistent disk's request
// asks for. An empty or "auto" disk_format at any layer, and an empty or
// "auto" job-level pve.vm_disk_format, count as unset, and the result is ""
// so the planned pool's type decides (managedDiskTargetFormat). An explicit
// format must be raw, qcow2, or vmdk, which we check before anything is
// planned.
func managedDiskFormat(deps Deps, resolver *layeredResolver) (string, error) {
	format, _ := requestedDiskFormat(resolver, deps.Config, "disk_format")
	if format != "" && format != "raw" && format != "qcow2" && format != "vmdk" {
		return "", cpierrors.Cloud("create_disk: unsupported managed disk format %q", format)
	}
	return format, nil
}

// managedDiskTargetFormat resolves a managed persistent disk's format against
// the type of the pool its plan chose, with the same rule create_disk uses:
// qcow2 on file storage when the request is unset, and an explicit format
// kept. Managed persistent disks are named in the file form
// "<storage>:<vmid>/<name>.<format>", which every release parses, and
// inventory admits only shared NFS as a storage-set member, so a plan whose
// pool is not file storage is refused before anything is recorded or
// submitted. Admitting block pools would need a block volume name that an
// older release can parse after a downgrade.
func managedDiskTargetFormat(storage, storageType, requested string) (pve.DiskFormatResolution, error) {
	if !pve.StorageUsesFileVolumes(storageType) {
		return pve.DiskFormatResolution{}, cpierrors.Cloud(
			"create_disk: storage %q has type %q, which cannot hold a journal-managed persistent disk because only file storage can; no allocation submitted",
			storage, storageType)
	}
	return pve.ResolveVolumeDiskFormat(storageType, requested), nil
}

// planPersistentTarget returns the pool the plan chose for the persistent disk
// and its type, or empty strings when the plan names none.
func planPersistentTarget(plan *StorageAllocationPlan) (storage, storageType string) {
	if plan == nil || len(plan.Targets) == 0 {
		return "", ""
	}
	storage = plan.Targets[0].StorageID
	return storage, plan.Definitions[storage].Type
}

// applyTargetFormat sets the format and the disk options for the pool plan
// chose. It runs when the first plan is chosen and again when a retry moves
// the disk to another pool, so the format we request, name, record in the
// CID, and verify on readback always suits the pool we send it to.
func (m *managedDiskRequest) applyTargetFormat(ctx context.Context, plan *StorageAllocationPlan) error {
	storage, storageType := planPersistentTarget(plan)
	res, err := managedDiskTargetFormat(storage, storageType, m.requested)
	if err != nil {
		return err
	}
	logDiskFormatResolution(m.deps.Log(ctx), "create_disk", storage, storageType, res, true)
	opts, err := managedDiskOptions(m.resolver, m.deps, res.Format, m.retain)
	if err != nil {
		return err
	}
	m.format, m.opts = res.Format, opts
	return nil
}

func managedDiskDiscovery(r *StorageRoleSelection, nodes []string) inv.Request {
	discovery := inv.Request{Nodes: nodes}
	if r.SetName != "" {
		discovery.SetNames = append(discovery.SetNames, r.SetName)
	}
	if r.BoundaryName != "" {
		discovery.SetNames = append(discovery.SetNames, r.BoundaryName)
	}
	if r.Kind == "pool" {
		discovery.CompanionStorageIDs = []string{r.Value}
	}
	if r.Kind == "tier" {
		discovery.TierNames = []string{r.Value}
	}
	return discovery
}

func managedDiskOptions(resolver *layeredResolver, deps Deps, format string, retain *bool) (map[string]string, error) {
	opts, e := resolveDiskPerfOptions(resolver, deps.Config, "nfs", format)
	if e != nil {
		return nil, e
	}
	if retain != nil && *retain {
		if opts == nil {
			opts = map[string]string{}
		}
		opts[diskOptRetainOnDelete] = "1"
	}
	return opts, nil
}

func managedDiskPlanningNodes(ctx context.Context, deps Deps, hint string, nodes, observed []string) ([]string, error) {
	if hint == "" {
		return nodes, nil
	}
	node, err := hintNodeBeforeSubmission(ctx, deps, hint)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(observed, node) {
		return nil, cpierrors.Cloud("create_disk: hinted VM %s migrated outside observed nodes: now on %s, observed %s; no allocation submitted", hint, node, strings.Join(observed, ", "))
	}
	return []string{node}, nil
}

func (m *managedDiskRequest) verifyBirthAbsence(ctx context.Context, node, volume string) error {
	// The existence probe protects against an externally introduced UUID/name
	// collision. Its absence alone is never used to resume an old planned record.
	exists, err := managedVolumePresent(ctx, m.deps, node, volume)
	if err != nil {
		return cpierrors.Cloud("allocation %s: intended volume existence observation failed; no mutation submitted", m.id)
	}
	if exists {
		return cpierrors.Cloud("allocation %s target name already exists; ownership audit required", m.id)
	}
	return nil
}
