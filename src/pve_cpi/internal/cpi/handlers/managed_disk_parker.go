package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	sdknodes "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"

	aj "github.com/fivetwenty-io/bosh-proxmox-cpi/internal/allocationjournal"
	"github.com/fivetwenty-io/bosh-proxmox-cpi/internal/pve"
)

// park parks the volume this request's create call returned. created names
// it, and the park carries it in ParkContext.Created, so a holder scan that
// can't read a node the cluster reports offline doesn't refuse a volume that
// no guest can hold yet.
func (m *managedDiskRequest) park(ctx context.Context, handle *aj.Handle, cid string, created pve.CreatedVolume) error {
	volume := created.Volid()
	cfg := parkerWriteConfigFor(m.deps)
	cfg.DiskStorage = m.plan.Targets[0].StorageID
	pctx := pve.ParkContext{DiskCID: cid, StableID: m.token, Opts: m.opts, AllocationID: m.id, AllocationNamespace: m.plan.Namespace, AllocationBacking: m.plan.Targets[0].BackingKey, Created: created}
	guard, err := NewManagedAllocationGuard(m.deps.PVE, ManagedAllocationHooks{
		Before: func(ctx context.Context, call ManagedAllocationMutation) (string, error) {
			if err := m.revalidate(ctx); err != nil {
				return "", err
			}
			if err := m.observeVolume(ctx, volume); err != nil {
				return "", err
			}
			node, vmid, err := managedDiskParkIdentity(call, m.plan.Node)
			if err != nil {
				return "", err
			}
			switch call.Service + "." + call.Method {
			case "QEMU.Create":
				params, ok := call.Args["params"].(map[string]any)
				if !ok {
					return "", fmt.Errorf("invalid parker creation parameters")
				}
				entry, err := json.Marshal(map[string]any{m.token: map[string]any{"disk_cid": cid, allocationEvidenceIDField: m.id, "allocation_namespace": m.plan.Namespace, "allocation_backing": m.plan.Targets[0].BackingKey, "volid": volume, resourceTypeNode: node}})
				if err != nil {
					return "", err
				}
				description, err := pve.RenderSentinel("", map[string]json.RawMessage{"bosh_parked_disks": entry})
				if err != nil {
					return "", err
				}
				params[pveConfigKeyDescription] = description
			case "QEMU.AttachDisk":
				v, ok := call.Args["volid"].(string)
				if !ok || strings.Split(v, ",")[0] != volume {
					return "", fmt.Errorf("parker attempted to attach an unplanned volume")
				}
			case "Nodes.UpdateQemuConfig":
				if _, err := managedDiskParkUpdateFields(call.Args["params"]); err != nil {
					return "", err
				}
			case "Pool.CreatePool", "Pool.DeletePool":
				pool, _ := call.Args["poolID"].(string)
				if !strings.HasPrefix(pool, "bosh-lock-") {
					return "", fmt.Errorf("unexpected parker pool mutation")
				}
			default:
				return "", fmt.Errorf("unplanned parker mutation %s.%s", call.Service, call.Method)
			}
			return storageMutationIntent(handle, "park_"+call.Service+"_"+call.Method, aj.Target{Node: node, VMID: vmid, Storage: m.plan.Targets[0].StorageID, Backing: m.plan.Targets[0].BackingKey, IntendedVolume: volume}, nil)
		},
		After: func(ctx context.Context, call ManagedAllocationMutation, step string, result any) error {
			if err := m.observeParkMutation(ctx, handle, call, step, result, volume); err != nil {
				return err
			}
			return storageMutationObserved(handle, step, nil, false)
		},
		Failed: func(_ context.Context, call ManagedAllocationMutation, _ string, _ error) error {
			return storageAllocationUncertain(handle, "parker "+call.Service+"."+call.Method)
		},
		SettleFailedWrite: func(ctx context.Context, call ManagedAllocationMutation, step string, writeErr error) bool {
			return settleRefusedParkerDescription(ctx, m.deps.PVE, handle, call, step, writeErr, m.plan.Node)
		},
	})
	if err != nil {
		return err
	}
	if err := pve.ParkDisk(ctx, guard.Client(), m.deps.Log(ctx), m.plan.Node, volume, cfg, pctx); err != nil {
		return err
	}
	if err := guard.Err(); err != nil {
		return err
	}
	if err := pve.VerifyAllocationParked(ctx, m.deps.PVE, m.deps.Log(ctx), volume, m.token, m.plan.Namespace, m.id, cfg); err != nil {
		return err
	}
	// The sweep runs here, outside the guard, on the same unguarded client the
	// verification above uses. The guard's admission hook admits a pool
	// mutation only for a bosh-lock- sentinel and refuses everything else, and
	// a refusal poisons the whole allocation, so a placement moved inside
	// ParkDisk to save a listing would turn every managed park into an
	// uncertain allocation that needs reconciliation.
	sweepParkerPool(ctx, m.deps, m.plan.Node, cfg)
	return nil
}

// settleRefusedParkerDescription settles a parker provenance write that PVE
// refused for a stale digest. The provenance writer sends each description
// write with the digest of the read it built the description from, so PVE
// refuses the write when another request wrote the parker in between, and
// qemu-server checks that digest under the VM's lock before it writes
// anything. The refusal therefore changed nothing, and the writer reads the
// parker again and retries, which it can only do while the guard stays usable.
// The step is observed with no volume once a fresh read shows the parker's
// digest has moved past the one the write carried, which is what the refusal
// says happened. Anything else, including a failure PVE may not have answered,
// stays with the guard's usual handling and makes the allocation uncertain.
func settleRefusedParkerDescription(
	ctx context.Context, client pve.Client, handle *aj.Handle,
	call ManagedAllocationMutation, step string, writeErr error, defaultNode string,
) bool {
	if ctx.Err() != nil || client == nil || handle == nil || !descriptionOnlyConfigWrite(call) || !pve.IsConfigDigestRefusal(writeErr) {
		return false
	}
	params, ok := call.Args[managedArgumentParams].(*sdknodes.UpdateQemuConfigParams)
	if !ok || params == nil || params.Digest == nil || *params.Digest == "" {
		return false
	}
	node, vmid, err := managedDiskParkIdentity(call, defaultNode)
	if err != nil {
		return false
	}
	config, err := client.QEMU().Config(ctx, node, vmid)
	if err != nil || config == nil {
		return false
	}
	current, ok := pve.ConfigString(config, "digest")
	if !ok || current == "" || current == *params.Digest {
		return false
	}
	return storageMutationObserved(handle, step, nil, false) == nil
}

func managedDiskParkIdentity(call ManagedAllocationMutation, defaultNode string) (string, int, error) {
	node, _ := call.Args[resourceTypeNode].(string)
	if node == "" {
		node = defaultNode
	}
	value := call.Args[metadataKeyVMID]
	if call.Method == "Create" {
		if p, ok := call.Args["params"].(map[string]any); ok {
			value = p[metadataKeyVMID]
		}
	}
	if value == nil && call.Service == "Pool" {
		return node, 0, nil
	}
	vmid, err := strconv.Atoi(fmt.Sprint(value))
	if err != nil || vmid <= 0 {
		return "", 0, fmt.Errorf("parker mutation lacks exact VMID")
	}
	return node, vmid, nil
}

func managedDiskParkUpdateFields(params any) (map[string]any, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("empty parker update")
	}
	for key := range fields {
		if key != pveConfigKeyDescription && key != "protection" && key != pveConfigKeyDigest {
			return nil, fmt.Errorf("unplanned parker configuration field %q", key)
		}
	}
	return fields, nil
}

func (m *managedDiskRequest) observeParkMutation(ctx context.Context, handle *aj.Handle, call ManagedAllocationMutation, step string, result any, volume string) error {
	node, vmid, err := managedDiskParkIdentity(call, m.plan.Node)
	if err != nil {
		return err
	}
	if call.Service == "Pool" {
		return observeLockPoolMutation(ctx, m.deps.PVE.Pools(), call, result, "parker")
	}
	if call.Service == managedServiceQEMU && call.Method == "Create" {
		upid, ok := result.(string)
		if !ok || upid == "" {
			return fmt.Errorf("parker creation returned no task identity")
		}
		if err := storageMutationSubmitted(handle, step, upid); err != nil {
			return err
		}
		if err := pve.AwaitTask(ctx, m.deps.PVE, node, upid); err != nil {
			return err
		}
	}
	config, err := m.deps.PVE.QEMU().Config(ctx, node, vmid)
	if err != nil {
		return err
	}
	if config == nil {
		return fmt.Errorf("nil parker mutation readback")
	}
	if call.Method == "AttachDisk" {
		slot, ok := result.(string)
		if !ok || slot == "" {
			return fmt.Errorf("parker attach returned no disk slot")
		}
		drive, ok := pve.ConfigString(config, slot)
		token, has := pve.StableIDFromDriveOptStr(drive)
		if !ok || strings.Split(drive, ",")[0] != volume || !has || token != m.token {
			return fmt.Errorf("parker attachment readback mismatch")
		}
		return nil
	}
	var fields map[string]any
	if call.Method == "Create" {
		var ok bool
		fields, ok = call.Args["params"].(map[string]any)
		if !ok || fields == nil {
			return fmt.Errorf("parker create parameters are invalid")
		}
	} else {
		fields, err = managedDiskParkUpdateFields(call.Args["params"])
		if err != nil {
			return err
		}
	}
	return m.parkFieldsReadBack(config, fields, call.Method)
}

// parkFieldsReadBack checks that the parker's config, read back after a
// create or config write sent by method, carries every field the CPI sent.
func (m *managedDiskRequest) parkFieldsReadBack(config, fields map[string]any, method string) error {
	_, sentDigest := fields["digest"]
	for key, want := range fields {
		if key == metadataKeyVMID || key == "digest" {
			continue
		}
		if key == pveConfigKeyDescription && sentDigest && method != "Create" && m.token != "" {
			// A description write that carried its digest landed exactly as
			// sent, because PVE checks the digest under the parker's lock
			// before it writes. Another request may have written the parker
			// since, so only our own record has to read back as we wrote it,
			// and every other record may read anything.
			// VerifyAllocationParked checks the record's identity afterwards.
			sent, _ := want.(string)
			current, _ := pve.ConfigString(config, pveConfigKeyDescription)
			if !pve.ParkerRecordLanded(sent, current, m.token) {
				return fmt.Errorf("parker %s readback mismatch", key)
			}
			continue
		}
		got, ok := config[key]
		if !ok && (key == "onboot" && managedDiskScalar(want) == "0") {
			continue
		}
		if !ok || !managedDiskFieldMatches(key, got, want) {
			return fmt.Errorf("parker %s readback mismatch", key)
		}
	}
	return nil
}

func managedDiskScalar(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "1"
		}
		return "0"
	}
	return fmt.Sprint(v)
}

// managedDiskFieldMatches reports whether a readback value for key matches
// the value the CPI sent. Every key compares as an exact scalar string
// except jsonKeyTags ("tags"), which is order-insensitive. PVE stores tags
// alphabetically under its default tag style, and nothing in this repository
// records that as guaranteed behavior, so the tags side of the comparison
// splits both strings on ";", sorts the tokens, and rejoins before
// comparing. A tag string that genuinely differs, not merely reorders, still
// mismatches.
func managedDiskFieldMatches(key string, got, want any) bool {
	gotStr, wantStr := managedDiskScalar(got), managedDiskScalar(want)
	if key == jsonKeyTags {
		return sortedTagString(gotStr) == sortedTagString(wantStr)
	}
	return gotStr == wantStr
}

// sortedTagString splits a PVE tags string on ";", sorts the tokens, and
// rejoins them with ";", giving a form that compares equal across any
// PVE-imposed reordering.
func sortedTagString(s string) string {
	parts := strings.Split(s, ";")
	sort.Strings(parts)
	return strings.Join(parts, ";")
}
