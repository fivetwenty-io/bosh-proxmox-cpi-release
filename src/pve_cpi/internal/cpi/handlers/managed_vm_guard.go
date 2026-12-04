package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/log"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
	inv "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/storageinventory"
)

type managedVMAllocation struct {
	deps                     Deps
	parsed                   *createVMParsedArgs
	shape                    *createVMShape
	prepared                 *managedVMPlan
	handle                   *aj.Handle
	vmid                     int
	marker                   string
	guard                    *ManagedAllocationGuard
	rootCreated, needsMarker bool
	volumes                  map[string]string
	chargeSteps              map[string]string
	chargeIndices            map[string]int
	// configBefore holds, per step, the current view the guard read before a
	// config write that deletes or reverts a key, so its readback can tell a
	// pending delete that changed nothing else from any other outcome.
	configBefore map[string]map[string]any
	// haResourceStaged is set once this call has created the VM's HA resource
	// as ignored and proved the creation, so the guard admits the removal
	// that undoes the staging (see admitHAResourceDelete). A request that
	// moves the resource out of ignored clears it, because the removal of an
	// active resource undoes no staging.
	haResourceStaged bool
	// rootFailure is the raw error the guard saw when a call inside root
	// creation failed: the pool create, the root call itself, or a config
	// write that follows it. execute clears it before root creation and
	// reports it as the cause of the root failure, because the guard's own
	// answer already carries the uncertain message and would repeat it inside
	// itself.
	rootFailure error
}

// managedVMRootCall reports whether call creates the VM's root.
func managedVMRootCall(call ManagedAllocationMutation) bool {
	method := call.Service + "." + call.Method
	return method == managedVMCallCreate || method == managedVMCallClone
}

func (m *managedVMAllocation) revalidate(ctx context.Context) error {
	cfg := m.deps.Config
	snapshot, ledger, err := RevalidateStorageAllocationPlan(ctx, m.prepared.collector, m.prepared.inventory, m.prepared.inventory, m.prepared.selection, m.prepared.plan, m.prepared.ledger, time.Now, StoragePlanInfrastructurePolicy{OriginalISOStorage: cfg.OriginalISOStorage(), FollowRoot: cfg.ISOStorageFollowVMStorageEnabled(), ISO: storagePlanISOPolicy(cfg, m.parsed)})
	if err != nil {
		return err
	}
	m.prepared.inventory = snapshot
	m.prepared.ledger = ledger
	return nil
}

// managedVMAntiAffinitySentinelPrefix is the sentinel namespace of the
// anti-affinity lock, the only lock a VM allocation takes under its guard.
var managedVMAntiAffinitySentinelPrefix = pve.ClusterLockPoolName(antiAffinityLockPrefix)

func (m *managedVMAllocation) newGuard() error {
	if m.guard != nil {
		return m.guard.Err()
	}
	guard, err := NewManagedAllocationGuard(m.deps.PVE, ManagedAllocationHooks{Before: m.beforeMutation, After: m.afterMutation, Failed: func(ctx context.Context, call ManagedAllocationMutation, token string, err error) error {
		record := m.handle.Record()
		fields := []log.Field{
			log.String("allocation", record.ID), log.String("step", token),
			log.String("call", call.Service+"."+call.Method), log.Err(err),
		}
		if status, answered := pve.AnsweredStatus(err); answered {
			fields = append(fields, log.Int("http_status", status))
		}
		// A root creation step that is still planned with no UPID keeps what
		// PVE answered as informational evidence, saved in the same write that
		// moves the record to reconciliation_required.
		var evidence *aj.Verification
		m.rootFailure = err
		if managedVMRootCall(call) {
			if v, ok := rootSubmissionVerification(record, call, token, err); ok {
				evidence = &v
				outcome, _ := classifyRootSubmissionFailure(err)
				fields = append(fields, log.String("root_submission", string(outcome)))
			}
		}
		m.deps.Log(ctx).Warn("managed VM mutation failed; allocation requires reconciliation", fields...)
		return storageAllocationUncertainEvidence(m.handle, "VM "+call.Service+"."+call.Method, err, evidence)
	}, SettleFailedWrite: m.settleFailedWrite})
	if err != nil {
		return err
	}
	m.guard = guard
	return nil
}
func (m *managedVMAllocation) beforeMutation(ctx context.Context, call ManagedAllocationMutation) (string, error) {
	method := call.Service + "." + call.Method
	// An HA resource removal is admitted, or refused without locking the
	// guard, before any other check, so a refused unstage leaves the
	// allocation as it found it.
	if method == managedVMCallDeleteHAResource {
		if err := m.admitHAResourceDelete(ctx, call); err != nil {
			return "", err
		}
	}
	if err := m.revalidate(ctx); err != nil {
		return "", err
	}
	target := aj.Target{Node: m.shape.node, VMID: m.vmid}
	var role string
	switch method {
	case managedVMCallCreate, managedVMCallClone:
		if m.rootCreated {
			return "", fmt.Errorf("VM root creation already submitted")
		}
		role = storageRoleRoot
	case managedVMCallCreateVolume:
		role = storageRoleEphemeral
	case managedVMCallUpload:
		role = storageRoleISO
	case "QEMU.ResizeDisk", managedVMCallResize, managedVMCallAttach, managedVMCallDetach, managedVMCallStart, managedVMCallUpdateConfig, "Nodes.CreateQemuAgentExec", "Nodes.CreateQemuFirewallIpset", "Nodes.CreateQemuFirewallIpset2", "Nodes.CreateQemuFirewallRules", "Nodes.UpdateQemuFirewallOptions", "Cluster.CreateHaResources", "Cluster.UpdateHaResources", managedVMCallDeleteHAResource, "Cluster.CreateHaRules", "Cluster.UpdateHaRules", "Cluster.DeleteHaRules", "Cluster.CreateSdnVnetsSubnets", "Cluster.UpdateSdn", "Pool.AddVM", "Pool.MoveVMToPool", "Pool.CreatePool":
	case "Pool.DeletePool":
		// The anti-affinity lock releases its sentinel through this guard. No
		// other pool may be deleted during a VM allocation, and that includes
		// every other sentinel, such as a parker's or a VMID's.
		if pool, _ := call.Args[managedArgumentPoolID].(string); !strings.HasPrefix(pool, managedVMAntiAffinitySentinelPrefix) {
			return "", fmt.Errorf("unplanned VM allocation pool deletion")
		}
	default:
		return "", fmt.Errorf("unplanned VM allocation mutation %s", method)
	}
	if node, ok := call.Args["node"].(string); ok && node != "" && method != managedVMCallClone && node != m.shape.node {
		return "", fmt.Errorf("VM mutation changed node")
	}
	if value, ok := call.Args["vmid"]; ok && method != managedVMCallClone && fmt.Sprint(value) != strconv.Itoa(m.vmid) {
		return "", fmt.Errorf("VM mutation changed guest identity")
	}
	if err := m.validateMutationTarget(call, role); err != nil {
		return "", err
	}
	if m.rootCreated && !m.needsMarker {
		cfg, err := m.deps.PVE.QEMU().Config(ctx, m.shape.node, m.vmid)
		if err != nil {
			return "", err
		}
		if err := m.verifyMarker(cfg); err != nil {
			return "", err
		}
	}
	if m.needsMarker && method != managedVMCallUpdateConfig {
		return "", fmt.Errorf("clone provenance must be established before further mutation")
	}
	charges, err := m.prepareMutationCharges(ctx, method, role, &target)
	if err != nil {
		return "", err
	}
	parameters, err := m.infrastructureMutationParameters(ctx, call)
	if err != nil {
		return "", err
	}
	var configBefore map[string]any
	if configWriteDeletesOrReverts(call) {
		if configBefore, err = m.admitPendingConfigWrite(ctx, call); err != nil {
			return "", err
		}
	}
	if method == managedVMCallCreateVolume {
		parameters, err = aj.MutationParameters(map[string]any{"version": 1, mutationKindField: "ephemeral_birth", "absence_verified": true})
		if err != nil {
			return "", err
		}
	}
	step, err := storageMutationIntent(m.handle, "vm."+method, target, charges, parameters)
	if err != nil {
		return "", err
	}
	if configBefore != nil {
		if m.configBefore == nil {
			m.configBefore = map[string]map[string]any{}
		}
		m.configBefore[step] = configBefore
	}
	if m.prepared.iterator != nil {
		m.prepared.iterator.MarkSubmitted()
	}
	for index := range charges {
		charge := &charges[index]
		m.chargeSteps[charge.Charge.ID] = step
		m.chargeIndices[charge.Charge.ID] = index
	}
	// The call goes to PVE once its intent is recorded, so an activation ends
	// the staged admission here, whether its answer comes back or not.
	m.noteHAResourceActivation(call)
	return step, nil
}

// prepareIntendedVolume freezes deterministic file identities before the mutation
// intent is saved. A planned name alone does not establish volume ownership.
func (m *managedVMAllocation) prepareIntendedVolume(target *aj.Target, role string) error {
	switch role {
	case storageRoleEphemeral:
		definition := m.prepared.plan.Definitions[target.Storage]
		_, suffix, err := pve.ManagedEphemeralVolumeName(definition.Type, m.shape.vmDiskFormat, m.vmid, m.handle.Record().Namespace, m.handle.Record().ID)
		if err != nil {
			return err
		}
		target.IntendedVolume = target.Storage + ":" + suffix
	case storageRoleISO:
		target.IntendedVolume = fmt.Sprintf("%s:iso/vm-%d-config.iso", target.Storage, m.vmid)
	}
	return nil
}

func (m *managedVMAllocation) verifyMarker(cfg map[string]any) error {
	description, _ := pve.ConfigString(cfg, "description")
	marker, found, err := pve.ParseStorageAllocationMarker(description)
	if err != nil || !found {
		return fmt.Errorf("VM allocation provenance missing")
	}
	expected, _, err := pve.ParseStorageAllocationMarker(m.marker)
	if err != nil || marker != expected {
		return fmt.Errorf("VM allocation provenance differs")
	}
	return nil
}
func (m *managedVMAllocation) afterMutation(ctx context.Context, call ManagedAllocationMutation, step string, result any) error {
	method := call.Service + "." + call.Method
	switch method {
	case managedVMCallCreate, managedVMCallClone, "QEMU.ResizeDisk", managedVMCallResize, managedVMCallStart, managedVMCallUpload, "Nodes.CreateQemuAgentExec":
		// Agent exec returns a PID, not a task; its exact readback is handled by
		// the guest-execution observer below.
		if method != "Nodes.CreateQemuAgentExec" {
			upid, err := managedMutationUPID(result)
			if err != nil {
				return err
			}
			if err := storageMutationSubmitted(m.handle, step, upid); err != nil {
				return err
			}
			node, _ := call.Args["node"].(string)
			if err := pve.AwaitTask(ctx, m.deps.PVE, node, upid, pve.WithMaxWait(pve.StemcellMaxWait)); err != nil {
				return err
			}
		}
	}
	var volumes []string
	switch method {
	case managedVMCallCreate, managedVMCallClone:
		return m.observeCreatedRoot(ctx, method, step)
	case "QEMU.ResizeDisk", managedVMCallResize:
		target, _ := managedVMRoleTarget(m.prepared.plan, storageRoleRoot)
		volume := m.volumes[storageRoleRoot]
		if _, err := m.observeTargetVolume(ctx, target, volume, target.VirtualBytes); err != nil {
			return err
		}
		if err := m.acquireCharge(ctx, "root_growth", volume); err != nil {
			return err
		}
	case managedVMCallCreateVolume:
		return m.observeEphemeralCreation(ctx, call, step, result)
	case managedVMCallUpload:
		return m.observeISOUpload(ctx, call, step, result)
	case managedVMCallUpdateConfig:
		settled, err := m.observeConfigUpdate(ctx, call, step)
		if err != nil || settled {
			return err
		}
	case managedVMCallAttach:
		cfg, err := m.deps.PVE.QEMU().Config(ctx, m.shape.node, m.vmid)
		if err != nil {
			return err
		}
		slot, ok := result.(string)
		if !ok {
			return fmt.Errorf("attachment lacks device identity")
		}
		volume, _ := call.Args["volid"].(string)
		if err := managedAttachedVolume(cfg, slot, strings.Split(volume, ",")[0], ""); err != nil {
			return err
		}
	case managedVMCallDetach:
		cfg, err := m.deps.PVE.QEMU().Config(ctx, m.shape.node, m.vmid)
		if err != nil {
			return err
		}
		slot, _ := call.Args["diskID"].(string)
		if _, found := cfg[slot]; found {
			return fmt.Errorf("detached disk still attached")
		}
	case managedVMCallStart:
		status, err := m.deps.PVE.QEMU().Status(ctx, m.shape.node, m.vmid)
		if err != nil {
			return err
		}
		if status["status"] != "running" {
			return fmt.Errorf("VM start not observed")
		}
	default:
		if err := m.observePolicyMutation(ctx, call, step, result); err != nil {
			return err
		}
		if method == "Cluster.CreateHaResources" {
			m.noteStagedHAResource(call)
		}
	}
	return storageMutationObserved(m.handle, step, volumes, false)
}
func (m *managedVMAllocation) observeTargetVolume(ctx context.Context, target StoragePlanTarget, volume string, minimum uint64) (uint64, error) {
	storage, bare, err := pve.ParseDiskCID(volume)
	if err != nil || storage != target.StorageID {
		return 0, fmt.Errorf("actual volume differs from frozen target")
	}
	response, err := m.deps.PVE.Nodes().GetStorageContent(ctx, target.Node, storage, bare)
	if err != nil {
		return 0, err
	}
	if response == nil || response.Size <= 0 || uint64(response.Size) < minimum {
		return 0, fmt.Errorf("actual volume size not proven")
	}
	if target.Role == storageRoleISO {
		if (response.Format != "raw" && response.Format != storageRoleISO) || uint64(response.Size) != target.VirtualBytes {
			return 0, fmt.Errorf("actual ISO format or exact size differs from frozen artifact")
		}
		if _, err := pve.ObserveStorageISOContent(ctx, m.deps.PVE, target.Node, volume, target.VirtualBytes); err != nil {
			return 0, err
		}
	} else if response.Format != "qcow2" && response.Format != "raw" {
		return 0, fmt.Errorf("actual disk format is unsupported")
	}
	return uint64(response.Size), nil
}
func (m *managedVMAllocation) acquireCharge(_ context.Context, id, volume string) error {
	var record inv.ChargeRecord
	found := false
	ledgerRecords := m.prepared.ledger.Records()
	for i := range ledgerRecords {
		candidate := &ledgerRecords[i]
		if candidate.Charge.ID == id {
			record = *candidate
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	if record.Acquired {
		return nil
	}
	proof, err := m.prepared.collector.MarkCompletion(record, volume, true, true)
	if err != nil {
		return err
	}
	ledger, err := m.prepared.ledger.Acquire(id, proof)
	if err != nil {
		return err
	}
	m.prepared.ledger = ledger
	entry := m.handle.Record()
	stepID := m.chargeSteps[id]

	for i := range entry.Steps {
		if entry.Steps[i].ID != stepID {
			continue
		}
		index, ok := m.chargeIndices[id]
		if !ok || index < 0 || index >= len(entry.Steps[i].Charges) {
			return fmt.Errorf("allocated charge index is absent")
		}
		charge := &entry.Steps[i].Charges[index]
		if charge.Backing != record.CapacityKey || charge.PlannedBytes <= 0 || uint64(charge.PlannedBytes) != record.Charge.Bytes {
			return fmt.Errorf("allocated charge identity changed")
		}
		charge.AcquiredBytes = charge.PlannedBytes
		charge.OutstandingBytes = 0
		entry.Steps[i].State = aj.Observed
		entry.State = aj.Observed
		return m.handle.Save(entry)
	}
	return fmt.Errorf("allocated charge has no durable intent")
}

func (m *managedVMAllocation) observeCreatedRoot(ctx context.Context, method, step string) error {
	cfg, err := m.deps.PVE.QEMU().Config(ctx, m.shape.node, m.vmid)
	if err != nil {
		return err
	}
	root, ok := pve.ConfigString(cfg, m.shape.rootDiskKey)
	if !ok {
		return fmt.Errorf("created VM root missing")
	}
	volume := strings.Split(root, ",")[0]
	target, _ := managedVMRoleTarget(m.prepared.plan, storageRoleRoot)
	actualSize, err := m.observeTargetVolume(ctx, target, volume, target.Source.VirtualBytes)
	if err != nil {
		return err
	}
	if method == managedVMCallCreate {
		if err := m.verifyMarker(cfg); err != nil {
			return err
		}
	} else {
		m.needsMarker = true
	}
	m.rootCreated = true
	m.volumes[storageRoleRoot] = volume
	auxiliaries, err := m.observeRootAuxiliary(ctx, cfg, target)
	if err != nil {
		return err
	}
	volumes := make([]string, 0, 1+len(auxiliaries))
	volumes = append(volumes, volume)
	volumes = append(volumes, auxiliaries...)
	if err := storageMutationObserved(m.handle, step, volumes, false); err != nil {
		return err
	}
	if len(auxiliaries) > 0 {
		if err := m.acquireCharge(ctx, "root_auxiliary", auxiliaries[0]); err != nil {
			return err
		}
	}

	if err := m.acquireCharge(ctx, "root_base", volume); err != nil {
		return err
	}
	if actualSize >= target.VirtualBytes {
		if err := m.acquireCharge(ctx, "root_growth", volume); err != nil {
			return err
		}
	}
	return nil
}

func (m *managedVMAllocation) observeEphemeralCreation(ctx context.Context, _ ManagedAllocationMutation, step string, result any) error {
	volume, ok := result.(string)
	if !ok || volume == "" {
		return fmt.Errorf("ephemeral create lacks actual volume")
	}
	target, _ := managedVMRoleTarget(m.prepared.plan, storageRoleEphemeral)
	if _, err := m.observeTargetVolume(ctx, target, volume, target.VirtualBytes); err != nil {
		return err
	}
	m.volumes[storageRoleEphemeral] = volume
	volumes := []string{volume}
	if err := storageMutationObserved(m.handle, step, volumes, false); err != nil {
		return err
	}
	if err := m.acquireCharge(ctx, storageRoleEphemeral, volume); err != nil {
		return err
	}
	return nil
}

func (m *managedVMAllocation) observeISOUpload(ctx context.Context, call ManagedAllocationMutation, step string, _ any) error {
	target, _ := managedVMRoleTarget(m.prepared.plan, storageRoleISO)
	filename, _ := call.Args["filename"].(string)
	volume := target.StorageID + ":iso/" + filename
	size, err := m.observeTargetVolume(ctx, target, volume, 1)
	if err != nil {
		return err
	}
	if size != target.VirtualBytes {
		return fmt.Errorf("uploaded ISO differs from frozen artifact size")
	}
	m.volumes[storageRoleISO] = volume
	volumes := []string{volume}
	if err := storageMutationObserved(m.handle, step, volumes, false); err != nil {
		return err
	}
	if err := m.acquireCharge(ctx, storageRoleISO, volume); err != nil {
		return err
	}
	return nil
}

func (m *managedVMAllocation) prepareMutationCharges(ctx context.Context, method, role string, target *aj.Target) ([]inv.ChargeRecord, error) {
	var charges []inv.ChargeRecord
	if role == "" {
		return charges, nil
	}
	selected, ok := managedVMRoleTarget(m.prepared.plan, role)
	if !ok {
		return nil, fmt.Errorf("mutation attempted an unplanned storage role")
	}
	target.Storage = selected.StorageID
	target.Backing = selected.BackingKey
	if err := m.prepareIntendedVolume(target, role); err != nil {
		return nil, err
	}
	if method == managedVMCallCreateVolume {
		definition, ok := m.prepared.plan.Definitions[target.Storage]
		if !ok {
			return nil, fmt.Errorf("ephemeral birth backing unavailable")
		}
		if err := verifyManagedVMCleanupDefinition(ctx, m.deps, *target, definition); err != nil {
			return nil, err
		}
		present, err := managedVolumePresent(ctx, m.deps, target.Node, target.IntendedVolume)
		if err != nil {
			return nil, err
		}
		if present {
			return nil, fmt.Errorf("ephemeral birth name already exists before submission")
		}
	}
	ledgerRecords := m.prepared.ledger.Records()
	for i := range ledgerRecords {
		record := &ledgerRecords[i]
		if record.Charge.Role == role {
			if record.Submitted {
				return nil, fmt.Errorf("storage role already submitted")
			}
			next, err := m.prepared.ledger.Submit(record.Charge.ID)
			if err != nil {
				return nil, err
			}
			m.prepared.ledger = next
			charges = append(charges, *record)
		}
	}
	return charges, nil
}

// observeConfigUpdate observes a guarded config write. A write that deletes or
// reverts a key is checked against both views, and settled reports that its
// step is already settled as not applied. Every other write is matched field
// by field against the config read back. Either way the allocation marker has
// to read back intact.
func (m *managedVMAllocation) observeConfigUpdate(ctx context.Context, call ManagedAllocationMutation, step string) (settled bool, err error) {
	cfg, err := m.deps.PVE.QEMU().Config(ctx, m.shape.node, m.vmid)
	if err != nil {
		return false, err
	}
	if configWriteDeletesOrReverts(call) {
		settled, err := m.observePendingConfigWrite(ctx, call, step, cfg)
		if err != nil || settled {
			return settled, err
		}
	} else if err := managedConfigFieldsMatch(cfg, call.Args["params"]); err != nil {
		return false, err
	}
	if err := m.verifyMarker(cfg); err != nil {
		return false, err
	}
	m.needsMarker = false
	return false, nil
}

// admitPendingConfigWrite reads both views before a config write that deletes
// or reverts a key. A revert is admitted only for keys whose delete is
// pending. It returns the current view, which the readback compares against.
func (m *managedVMAllocation) admitPendingConfigWrite(ctx context.Context, call ManagedAllocationMutation) (map[string]any, error) {
	views, err := pve.ReadQemuViews(ctx, m.deps.PVE, m.shape.node, m.vmid)
	if err != nil {
		return nil, fmt.Errorf("cannot verify VM pending changes before mutation")
	}
	if params := configWriteParams(call); params != nil && params.Revert != nil {
		for _, key := range strings.Split(*params.Revert, ",") {
			if !views.PendingDelete(key) {
				return nil, fmt.Errorf("VM configuration revert affects a key with no pending delete")
			}
		}
	}
	return views.Current(), nil
}

// observePendingConfigWrite observes a config write that deletes or reverts a
// key against both views. A revert is observed when its keys are back in the
// config with no pending delete. A delete PVE could only record as pending is
// never observed as a delete. When it is the whole change, with every other
// key unchanged, the step is settled as not applied and settled is true.
func (m *managedVMAllocation) observePendingConfigWrite(ctx context.Context, call ManagedAllocationMutation, step string, cfg map[string]any) (settled bool, err error) {
	views, err := pve.ReadQemuViews(ctx, m.deps.PVE, m.shape.node, m.vmid)
	if err != nil {
		return false, fmt.Errorf("cannot read VM mutation pending result")
	}
	params := configWriteParams(call)
	if params == nil {
		return false, fmt.Errorf("VM configuration mutation is malformed")
	}
	if params.Revert != nil {
		for _, key := range strings.Split(*params.Revert, ",") {
			if _, present := cfg[key]; !present || views.PendingDelete(key) {
				return false, fmt.Errorf("VM config revert not observed for %s", key)
			}
		}
	}
	fields, err := lifecycleMutationFields(params)
	if err != nil {
		return false, err
	}
	// A write that carries a revert and no other field has nothing left for
	// the readback to match, and the revert check above has already observed
	// it. Every other write goes through the matcher.
	rest := withoutRevert(fields)
	if params.Revert != nil && len(rest) == 0 {
		return false, nil
	}
	err = managedConfigFieldsMatchPending(cfg, views.PendingDelete, rest)
	if !errors.Is(err, errManagedConfigDeletePending) {
		return false, err
	}
	deleted := splitPVEList(*params.Delete)
	if !pendingDeleteOnlyChange(m.configBefore[step], views, deleted) {
		return false, fmt.Errorf("VM config deletion is pending alongside another change")
	}
	if err := storageMutationObserved(m.handle, step, nil, false); err != nil {
		return false, err
	}
	delete(m.configBefore, step)
	return true, nil
}

// settleFailedConfigDelete is the VM guard's settle for a slot delete that PVE
// answered with an error after it recorded the delete as pending, the way the
// disk lifecycle guard settles one. When the only change both views show is a
// pending delete of the slots the write named, the step is settled as not
// applied and the guard stays usable. Anything else leaves the failure to
// poison the guard.
func (m *managedVMAllocation) settleFailedConfigDelete(ctx context.Context, call ManagedAllocationMutation, step string, _ error) bool {
	deleted := configWriteDeletedSlots(call)
	before, ok := m.configBefore[step]
	if len(deleted) == 0 || !ok {
		return false
	}
	views, err := pve.ReadQemuViews(ctx, m.deps.PVE, m.shape.node, m.vmid)
	if err != nil || !pendingDeleteOnlyChange(before, views, deleted) {
		return false
	}
	if err := storageMutationObserved(m.handle, step, nil, false); err != nil {
		return false
	}
	delete(m.configBefore, step)
	return true
}
