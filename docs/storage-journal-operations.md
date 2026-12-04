# Audit and recover storage allocations

Keep the allocation journal on durable storage and back it up with the Director that uses it. Each namespace has one writer authority. Before restoring or replacing that writer, stop its CPI workers and prevent them from restarting against the namespace. A second directory containing a copied journal is not an independent authority.

The commands below use the CPI binary and its effective configuration. Run them as the journal's execution user. The `cleanup` action deletes verified allocation-owned resources. The other commands inspect PVE without changing its resources. Commands that change journal state save the supporting audit before completing the transition.

## Enroll a new namespace

[Provision the private directory](storage-journal-provisioning.md), then inspect existing allocation provenance.

```sh
cpi storage-journal audit-enrollment --config /path/to/cpi.json
```

Initialization requires a complete historical absence audit. It also requires you to confirm that the previous writer is fenced and all its remote tasks have settled, including submissions whose responses were lost. For a new namespace, confirm that no previous writer or task exists. An empty storage listing cannot establish task settlement.

```sh
cpi storage-journal initialize \
  --config /path/to/cpi.json \
  --authority-id production-director \
  --previous-writer-fenced \
  --remote-tasks-settled
```

The flags record operator attestations. Supply them only after establishing the stated conditions. Initialization refuses existing enrollment or conflicting provenance. Restore retained history when resources already belong to the namespace.

The audit lists the content of every image-capable storage on every node. If it cannot finish one of those listings, `complete` stays false, since an unread storage could hold volumes the namespace already owns. A storage whose definition is disabled is the one exception. PVE refuses to list a disabled storage and refuses to allocate on it, so the audit skips it, reports it under `skipped_disabled_storages`, and stays complete. The audit never inspected the content of a storage it skipped, so run it again after re-enabling one and before relying on absence there. A disabled storage that a retained record does name is still audited, and its listing failure still keeps the audit incomplete.

## Inspect retained allocations

```sh
cpi storage-journal audit --config /path/to/cpi.json
```

The audit reports cluster continuity, generation-index health, retained record summaries, exact recorded CIDs, observed provenance, and incomplete access. A readable record does not establish a healthy index. Resolve access failures before relying on absence, including access to stores removed from current placement policy.

The journal opens only for the user that owns it, so we run the audit as that user. On a Director the owner is `vcap`, the binary lives in the job's package, and no `cpi` is on the `PATH`, so the full command is this one.

```sh
sudo -u vcap /var/vcap/packages/pve_cpi/bin/cpi storage-journal audit --summary --config /var/vcap/jobs/pve_cpi/config/cpi.json
```

Plain `sudo` runs the audit as root, and the CLI then stops with `journal <path> is owned by vcap; rerun as that user:` followed by the command to rerun. A config the current user cannot read stops it the same way, with `config <path> is not readable by <user>`. Under `bosh create-env` the CPI runs on our workstation as our own user, so we run the command as ourselves, with the binary and config paths that deployment uses. Every audit-gated refusal ends with the exact command for the host that raised it, and on a Director that command always starts with `sudo -u vcap`.

Without `--summary`, the audit prints JSON. Four lists in the `audit` object say what it found. `conflicts` holds evidence that contradicts the journal. `issues` holds every read that failed, along with every disagreement with the journal that is not a conflict, such as malformed disk provenance. `vm_scan_issues` repeats the issues that left the VM scan incomplete. Those are the issues that also block `create_vm`. `observed_moves` holds each VM, disk, or parker that the cluster operator moved to another node on shared storage and that the audit accepted. Each move carries `allocation_id`, `kind` (`vm`, `disk`, or `parker`), `vmid`, `recorded_nodes`, `observed_node`, and `volumes`, which lists every volume the audit checked before it accepted the move. The audit decides each move afresh and never writes one into the journal, so a move stays in this list only while the VM stays where it is. [Troubleshooting](troubleshooting.md#an-operation-fails-with-an-allocation-audit-refusal) lists the conditions a move has to meet.

`--summary` prints the same audit as plain text, one line per finding, for a Director that has no `jq`. The first line gives `complete`, `vm_scan_complete`, `generation_index_healthy`, `cluster_continuity`, and the record count. After it come lines that begin with `conflict:`, `vm-scan issue:`, `issue:`, and `observed move:`. When the audit raised a conflict or an issue, a `runbook:` line follows them and names the troubleshooting section for audit refusals. Next comes one `record:` line for each record that needs an operator, which means any record that is not in `ready_to_return`, `adopted`, `cleaned`, or `deleted`, and any record that is charging. The records are in ID order, and healthy records are left out. A record line gives `id`, `kind`, `state`, `charging`, the full `cid` or `none`, and the record's `reason` or `none`. Under each record line comes one `evidence:` line for every volume, VM, or parker the audit found still carrying that allocation, and each one gives `allocation`, `kind`, `volume`, `node`, and `holder_vmid`. After the record lines comes one `planned step:` line for each planned step in the journal, which gives `record`, `step`, and `kind`, and for a parker protection step also `parker_vmid` and `node`. The charging summary follows, and then any skipped disabled storages. The exit code is the same in both modes. The command exits 1 when the audit or its VM scan is incomplete, when the generation index is unhealthy, or when cluster continuity is lost, and it exits 0 otherwise. `audit-enrollment` takes `--summary` too, with an overview line of its own that gives `complete`, `vm_scan_complete`, and the evidence count. It prints the same finding lines, no runbook line, no charging line, and one `provenance:` line for each existing provenance entry, since existing provenance is what makes `initialize` refuse. It exits 1 only when the audit or its VM scan is incomplete. Every other action rejects the flag.

The audit also reads the namespace's entry bindings. They live in the `entry-binding.json` file beside the journal's records, which holds the set of cpi-config entry bindings that have admitted a create into the namespace. A binding is one entry's VM prefix, parker prefix, and VMID bands, and each one carries the time it was first seen. The JSON carries the whole set as `entry_bindings`. It adds `entry_binding_finding` when the set holds more than one binding, when its only binding differs from the configuration the command loaded, when a newer release wrote the file, or when the file can't be read. `--summary` prints one `entry binding N:` line for each binding and the finding on an `entry binding finding:` line, after the overview line and any `generation index:` line. The command loads only the job-level configuration and compares the set against that, never against a cpi-config entry, and `cpi storage-journal audit -h` says the same. In a deployment with several cpi-config entries, a binding that a correctly configured entry wrote can therefore differ from what the command loaded. A finding never changes the exit code. No record names the file and no recovery reads it, so a restore that leaves it out loses nothing, and the next create starts a fresh set. [Two cpi-config entries on one cluster](troubleshooting.md#two-cpi-config-entries-on-one-cluster) explains what a finding means and when to delete the file to reset the set.

For a proposed deployment request, `pve-ops storage-plan` explains current placement without reserving capacity or claiming allocation ownership. Use the [configuration examples](../manifests/examples/multi-storage-placement/README.md) to prepare its sanitized request file.

## Restore authority or repair its index

Restore the complete private journal, including enrollment, index, records, and audit evidence. Preserve ownership and permissions. After fencing the old writer, audit the restored copy and rotate its authority.

```sh
cpi storage-journal recover-authority \
  --config /path/to/cpi.json \
  --authority-id replacement-director \
  --previous-writer-fenced
```

A cluster-identity change cannot rebind live or unresolved allocations. Changing an API hostname does not create a new cluster identity; the CPI verifies the cluster root CA.

If the generation index is corrupt or missing, reconstruct it from retained records only after settling all previous remote tasks.

```sh
cpi storage-journal recover-index \
  --config /path/to/cpi.json \
  --authority-id replacement-director \
  --previous-writer-fenced \
  --remote-tasks-settled
```

Index repair cannot discard an indexed generation whose record is missing. The following command addresses an index-first crash only when independent evidence confirms that no allocation mutation was submitted. A missing file alone does not prove that condition.

```sh
cpi storage-journal resolve-missing-vm \
  --config /path/to/cpi.json \
  --agent-id AGENT_ID \
  --allocation-id ALLOCATION_UUID \
  --authority-id replacement-director \
  --previous-writer-fenced \
  --index-first-crash-confirmed
```

The command retains the reconstruction evidence and a cleaned tombstone for that exact generation. It refuses matching remote resources or agent provenance.

## Record adoption or completed cleanup

Use the exact CID from the audit when a completed allocation needs explicit adoption. The command checks current ownership and settled mutation evidence before recording the decision. It does not insert the CID into the Director database. It accepts a VM in `ready_to_return`, and a disk in `ready_to_return` or in `reconciliation_required` with its CID, which is the shape a disk operation leaves when it fails after the Director already holds the disk. Any other state, or a CID that differs from the record's, refuses with `adoption requires a ready_to_return record, or a disk in reconciliation_required, with the exact CID`. For every disk it adopts, in either state, the command also observes that the volume sits where its record says and that no transfer is in flight.

```sh
cpi storage-journal adopt \
  --config /path/to/cpi.json \
  --allocation-id ALLOCATION_UUID \
  --expected-cid EXACT_RECORDED_CID \
  --decision-id incident-1234-adoption
```

Use a nonsecret audit reference for `decision-id`. To finalize cleanup after resources have been removed, record a separate decision.

```sh
cpi storage-journal finalize-cleanup \
  --config /path/to/cpi.json \
  --allocation-id ALLOCATION_UUID \
  --decision-id incident-1234-cleanup
```

### What counts as settled

A step is settled when it is `observed`, or when it belongs to an earlier attempt whose completion proof covers it, including an attempt that `cleanup` closed with no submission verified for a root step PVE never started. Every other step refuses `adopt` and `finalize-cleanup`, and the refusal names the first such step with its step name and kind, as in `step attempt-0-step-7 (lifecycle_attach_disk_Pool_CreatePool) is planned`.

A planned lock step is one exception, and the command settles it first. A lock step is one whose kind is `lifecycle_<operation>_Pool_CreatePool`, `lifecycle_<operation>_Pool_DeletePool`, `park_Pool_CreatePool`, or `park_Pool_DeletePool`. It records the create or delete of a `bosh-lock-` pool, which is an empty lock marker and never holds anything the allocation owns. The command reads the lock pool of every VM that the steps of the record's active attempt target, `bosh-lock-vm-<vmid>`, because those are the pools such a step could have meant. A VM record's planned `vm.Pool.CreatePool` or `vm.Pool.DeletePool` step is settled the same way once the VM's own work has begun, as long as the step records nothing but its node and VMID. For that step the command also reads the anti-affinity lock pool that the record's instance group names, `bosh-lock-aa-<group>`, since the step meant either that pool or the deployment's shared pool, and the allocation owns neither. The record stores its instance group only when the VM resolved a deployment pool, so a VM that took the anti-affinity lock without one has no group to read, and its step settles on the read of `bosh-lock-vm-<vmid>` alone. The read of `bosh-lock-vm-<vmid>` still happens for that record, but only to confirm that PVE answers exactly. Settlement does not touch the pool step of a VM record whose own work never began. An attested `cleanup` closes such a record when it resolved a deployment pool, and otherwise the step needs the investigation that [Delete an allocation through its retained authority](#delete-an-allocation-through-its-retained-authority) describes. This settlement works whatever state a crash left the record in, not only `reconciliation_required`. When each read answers exactly, either with the pool and whatever claim it holds or with PVE's own `pool '<id>' does not exist`, the command marks the planned lock steps observed. That writes only the journal. A claim that the failed request left behind stays in place, and the next request that wants the lock takes it over once the claim's TTL passes. When a read fails, or answers with anything else, the step stays planned and the refusal says which lock pool could not be read.

Every call that readmits the record settles planned lock steps the same way first. For a disk, those calls are `attach_disk`, `detach_disk`, `delete_disk`, `resize_disk`, `snapshot_disk`, the disk attach inside `create_vm`, and the disk preservation inside `delete_vm`. For a VM, the call is `delete_vm`, and for either kind, `adopt`, `finalize-cleanup`, and `cleanup` do it too. The Director retries only `create_vm` within a task, so the next `attach_disk` or `detach_disk` is the one a rerun deploy makes. A deploy never deletes a persistent disk, because it orphans the disk instead, so `delete_disk` comes only from orphan cleanup. The Director's scheduled orphan cleanup retries a failed `delete_disk` every 30 minutes on its own once the orphan is older than `director.disks.max_orphaned_age_in_days`, so an orphan that the old lock bug stranded is settled and deleted without any action from us.

A planned configuration write on the VM that holds a disk is the other exception, and only an `adopt` that carries both `--previous-writer-fenced` and `--remote-tasks-settled` settles it. `attach_disk`, `detach_disk`, and `delete_disk` plan such a write, such as the write of the VM's provenance entry for the disk, before they send it. So does the disk preservation inside `delete_vm`, which `create_vm`'s rollback and `storage-journal cleanup` of a VM also run, on the VM it deletes. A call that stops in between leaves the write planned with nothing on PVE for a readback to find. A call that stops that way usually leaves the disk's record `planned` or `observed` as well. The command settles such a step when its kind is `lifecycle_attach_disk_Nodes_UpdateQemuConfig`, `lifecycle_detach_disk_Nodes_UpdateQemuConfig`, `lifecycle_delete_disk_Nodes_UpdateQemuConfig`, or `lifecycle_delete_vm.preserve_disk_Nodes_UpdateQemuConfig`, it belongs to the record's active attempt, it has no PVE task, it charges nothing, it records no volume, and it isn't a parker protection write. The record has to carry the exact CID and be in `reconciliation_required`, or in `planned` or `observed` under the admission of the disk call that stopped, and then the step's kind has to be that call's configuration write. The command then resolves the disk from its CID and reads back the VM the step targets. The disk has to resolve to this allocation with no transfer in flight, its holder has to be that VM on the step's node and not a parker, and a drive slot in the VM's configuration has to name the disk's volume with the disk's `bpd-` serial. When `detach_disk` or the preservation stopped after PVE deleted that slot on its way to a parker, the disk resolves to the parker's record of the transfer, so the command refuses with `found a transfer of it to parker N still in flight`. It writes nothing to PVE, so it leaves that transfer to the disk's next `attach_disk`, `detach_disk`, or `delete_disk`, or to a rerun of `delete_vm` on the VM, and each of them settles the step and finishes the transfer under the disk's allocation lock. The ownership check then accepts that VM without the disk's provenance entry, on the same proofs the CPI makes before it writes a missing entry, and it writes nothing to PVE. The command runs the audit gate and that ownership check before it saves the settlement, so when either refuses, the journal stays as it was. Once both pass, it marks the step observed with that volume, moves a `planned` or `observed` record to `reconciliation_required` in the same save, and then adopts the record. It keeps the step, VM, slot, volume, and serial in the adoption's evidence. The next `delete_vm`, `attach_disk`, or `detach_disk` writes the entry under the disk's allocation lock. When the command stops after it saves the settlement and before it saves the adoption on a record that a stopped call left `planned` or `observed`, the record stays in `reconciliation_required` with a reason that names the settled steps, and a rerun of the same attested `adopt` reads those steps back again and finishes the adoption. A record that was already in `reconciliation_required` keeps its own reason, so a rerun refuses it, and in every case the next `attach_disk`, `detach_disk`, or `delete_vm` on the VM writes the missing entry and heals the record. When the record holds another unsettled step, or any condition fails, the command settles nothing, and its refusal names the step and says which condition failed. `finalize-cleanup` never settles such a step, and `cleanup` never settles the one that `delete_vm` plans. `cleanup` does settle the ones that `attach_disk`, `detach_disk`, and `delete_disk` plan, but it then deletes what the allocation owns, so we never use it on a disk the Director still holds. [Choose the command for the record](troubleshooting.md#choose-the-command-for-the-record) says what each attestation asserts and how we check it.

Cleanup finalization does not delete resources. It requires settled mutations and a complete audit proving that the allocation's resources and provenance are absent. A remaining root volume, ISO, renamed disk, or uncertain task prevents finalization. Keep tombstones and verification history; age does not authorize purging them.

A submitted cross-node migration step is a separate case, because it carries a task that PVE already ran. `adopt` and `finalize-cleanup` refuse it, and [Settle a submitted migration](#settle-a-submitted-migration) describes the action that settles it.

## Settle a submitted migration

A cross-node attach of a journal-managed disk moves the disk to the VM's node through a migration mover, which is a parker VM that holds only that disk. The CPI records the migration as a step whose kind is `lifecycle_<operation>_Nodes_CreateQemuMigrate`. When PVE finishes the migration but the CPI cannot confirm where the mover landed, the step stays `submitted` and the disk's record stays in `reconciliation_required`. The next attach then refuses the disk until the step is settled. `settle-migration` reads the finished migration back from PVE and, when the readback proves the move, marks the step observed. It writes only the journal and never sends a write to PVE.

### When to use it

We use it when an audit shows all of the following.

- A disk record in `reconciliation_required`

  The record carries the exact CID that we pass to the command.

- A `CreateQemuMigrate` step that is `submitted`

  The step belongs to the record's open attempt and records the UPID of its task.

- A `qmigrate` task that finished with exit status `OK`

  We confirm this ourselves on the node the UPID names, as the next section shows.

When the task failed, is still running, or cannot be found, we do not settle the step. We find out where the mover is first, and we reconcile the record by another route.

### Find the step and the task

The JSON form of the audit carries every record's steps. This command lists each disk record in `reconciliation_required` along with its submitted migration steps, giving the allocation UUID, the CID, the step ID, and the task UPID of each.

```sh
sudo -u vcap /var/vcap/packages/pve_cpi/bin/cpi storage-journal audit --config /var/vcap/jobs/pve_cpi/config/cpi.json \
  | jq -r '.audit.records[] | select(.kind == "disk" and .state == "reconciliation_required") | . as $r
      | $r.steps[] | select(.state == "submitted" and (.kind | endswith("_Nodes_CreateQemuMigrate")))
      | "\($r.id) \($r.cid) \(.id) \(.upid)"'
```

The second field of the UPID is the node the migration ran on, which is the node the mover left. The step's target node is the node the mover moved to. We read the task on the node the UPID names and confirm that it has stopped with exit status `OK`.

```sh
pvesh get /nodes/<source node>/tasks/<UPID>/status
```

The status must show `status: stopped`, `exitstatus: OK`, the type `qmigrate`, and the mover's VMID as the task's `id`.

### Attestations

The command requires `--previous-writer-fenced` and `--remote-tasks-settled`, and it refuses to run without both. The first asserts that no Director task and no CPI process is still working on the disk. The second asserts that every request the stopped process sent to PVE has finished. We check both the way [Choose the command for the record](troubleshooting.md#choose-the-command-for-the-record) describes, and we keep what we checked under the decision reference.

### Run it

```sh
cpi storage-journal settle-migration \
  --config /path/to/cpi.json \
  --allocation-id ALLOCATION_UUID \
  --expected-cid EXACT_RECORDED_CID \
  --step-id STEP_ID \
  --task-upid UPID \
  --decision-id incident-1234-migration \
  --previous-writer-fenced \
  --remote-tasks-settled
```

Every flag is required. The command takes exactly `--config`, `--allocation-id`, `--decision-id`, `--expected-cid`, `--step-id`, `--task-upid`, `--previous-writer-fenced`, and `--remote-tasks-settled`. `--step-id` and `--task-upid` belong to this action alone, and the other actions refuse them. In the other direction, the command refuses every other storage-journal flag, such as `--authority-id`, `--agent-id`, `--summary`, or the `--recovered-task-*` flags, even when its value is empty or false, so no one believes it recorded something it did not. The refusal exits 2 and names the flags, as in the following example.

```text
settle-migration does not take --agent-id; it takes only --config, --allocation-id, --decision-id, --expected-cid, --step-id, --task-upid, --previous-writer-fenced, and --remote-tasks-settled, so remove the others and rerun
```

We remove the extra flags and run the command again. On a Director we run the command as `vcap`, with the full path shown under [Inspect retained allocations](#inspect-retained-allocations).

### What it checks

The command checks everything below before it saves anything, and any failed check leaves the journal as it was.

- The record

  It must be a disk record in `reconciliation_required` with the exact CID, in this namespace, and the cluster must still be the one the journal enrolled. Planned lock steps are settled first, the same way `adopt` settles them.

- The step

  It must belong to the record's open attempt, have a kind that ends in `_Nodes_CreateQemuMigrate`, be `submitted`, and carry the UPID passed in `--task-upid`. The UPID must name the step's mover VMID and a node other than the step's target.

- The rest of the record

  Every other step of the open attempt must already be observed, and the audit must report no conflicts and no issues.

- The task

  It must be `stopped` with exit status `OK`, its type must be `qmigrate`, and its `id` must be the mover's VMID. The API identity needs `Sys.Audit` on the node the UPID names. The command does not require idle nodes, so a busy cluster does not block it.

- The mover

  The source node must have no config for the mover, which PVE reports either as a 404 or as a 500 that says the configuration file does not exist. A read of the config on every cluster member must place the mover on the target node and nowhere else. The target's config must carry no `lock: migrate`. The disk's `bpd-` serial must sit on exactly one slot, and that slot must hold the volume the step recorded, on the backing the step recorded. That volume must also appear in its storage's content listing on the target.

### What it refuses

A refused run prints the reason and exits 1, except for an unused flag, which exits 2 as described above.

```text
allocation decision refused (<class>: <reason>); inspect settled outcome, identity and audit evidence
```

Besides the failed checks above, the command refuses a few cases on purpose.

- A copy-local migration

  A step that carries a capacity charge on the target's storage copied the disk to the target's own storage. The command refuses it with `settle-migration does not settle a copy-local migration`, because a settlement must also prove that the source volume is gone, and this action does not.

- A step that is already observed with that UPID

  The command refuses it with a message that there is nothing to settle. This is what a rerun after a settlement whose output was lost sees, so we inspect the record instead.

- A step that is not in the record's open attempt

  A step from an earlier attempt is refused, and so is any step of an attempt that has already completed.

- A step whose target is external

  A step must record a managed mover, node, volume, and backing for the command to observe. A step that targets an external VM does not, so the command refuses it.

- A target that still holds `lock: migrate`

  The refusal is retriable. We wait until the lock clears and run the command again.

- A mutation of any kind

  The command runs behind a guard that denies every write to PVE, so it only reads from PVE and never changes anything there.

### The success output

On success the command prints one JSON object with the keys below, and it saves the same evidence, with the time of the observation, in the record as a verification. That verification proves neither ownership nor absence, so it never reconciles the record by itself.

| Key | Meaning |
|---|---|
| `allocation_id`, `cid` | The record that was settled |
| `state` | The record's state, which stays `reconciliation_required` |
| `decision_id` | The decision reference passed in |
| `step_id`, `upid` | The step and its task |
| `task_status`, `exit_status` | What the task read back as, which are `stopped` and `OK` |
| `vmid` | The mover's VMID |
| `source_node`, `target_node` | The node the mover left and the node it reached |
| `slot`, `volume`, `serial` | Where the disk sits on the mover |

```json
{"allocation_id":"0f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0","cid":"pvz-H4sIAAAAAAAC_zTM","decision_id":"incident-1234-migration","exit_status":"OK","serial":"bpd-0123456789abcdef","slot":"scsi0","source_node":"pve02","state":"reconciliation_required","step_id":"attempt-0-step-12","target_node":"pve01","task_status":"stopped","upid":"UPID:pve02:0000A1B2:0001C3D4:6734ABCD:qmigrate:90123:root@pam:","vmid":"90123","volume":"nfs-images:90123/vm-90123-disk-0.qcow2"}
```

The step is now `observed` and the record's reason reads `migration settled by decision <decision-id>`. The record stays in `reconciliation_required` with every step observed, and the Director's next call on the disk admits it and carries on. We do not need `adopt` first, although `adopt` still accepts the record if we want it to say `adopted` before the deploy. If the record cannot show the evidence after the save, the command exits 1 with `migration settled but its evidence could not be read back (inspect the record before retrying)`, and we inspect the record before we run anything again.

### After a settlement

We take three steps once the command succeeds.

1. Check the mover's protection

   The command never changes the mover's protection. The attach turned protection off before it migrated the mover, and the failed readback kept the CPI from putting it back. On the target node, we run `qm config <mover VMID>`, and when it shows no `protection: 1` line, we run `qm set <mover VMID> --protection 1`. The mover may be the disk's only holder, so we do this first.

2. Run the audit again

   The summary should show no conflicts, and the record's steps should all be observed. A parker entry that still names the old node appears as an `observed move:` line, which is expected. The next attach corrects the entry's node.

3. Retry the deploy

   When the VM lands on the mover's node, the attach moves the disk over on that node and destroys the mover with its entry. When the VM lands on another node, the attach migrates the disk again, and the corrected migration check passes.

### An adopted mover

A mover that an earlier request created, which the journal calls an adopted mover, is not destroyed by a later attach, because that request's journal cannot prove the destroy is safe. The attach keeps the mover empty and protected, and it logs the warning `kept the migration mover because an earlier request created it, so this request's journal can't delete it`. Settlement does not change that. Once the deploy has gone through and the disk is on its VM, we remove the empty mover by hand as [A cross-node attach left its migration mover behind](troubleshooting.md#a-cross-node-attach-left-its-migration-mover-behind) describes.

## Delete an allocation through its retained authority

We use `cleanup` when we intend to remove an allocation's resources. This command performs physical deletion, so we select the full allocation UUID from the audit and record the reason in a nonsecret decision reference.

```sh
cpi storage-journal cleanup \
  --config /path/to/cpi.json \
  --allocation-id ALLOCATION_UUID \
  --decision-id incident-1234-approved-removal
```

The command requires live cluster continuity, a complete historical audit, and settled mutation evidence. Disk cleanup verifies the retained UUID and token, uses the recorded CID when available, and applies the managed disk lifecycle checks. Detach a disk from an ordinary VM through the managed lifecycle before requesting cleanup; free and parked disks can be cleaned directly. VM cleanup preserves independently owned persistent disks and removes only verified VM-owned resources. An uncertain allocation or asynchronous mutation blocks cleanup unless one of the narrowly defined proofs below applies. An empty resource listing does not establish task settlement.

A synchronous VM configuration update can remain `planned` when PVE accepted it but the CPI rejected its readback. For this case, explicit cleanup can retain the pending history and remove independently verified owned resources. First fence the previous writer and independently establish that all its remote tasks have settled, including submissions whose responses were lost. Record that investigation under the decision reference, then run:

```bash
cpi storage-journal cleanup \
  --config /path/to/cpi.json \
  --authority-id operator-writer --previous-writer-fenced \
  --remote-tasks-settled \
  --allocation-id FULL-ALLOCATION-UUID \
  --decision-id incident-1234-config-cleanup
```

This path accepts only a pending, task-less, uncharged configuration step on a recorded VM or disk parker. On a VM record, it also accepts the one planned persistent disk handoff step that a `create_vm` leaves when its disk attach fails after the disk lifecycle changed something. We settle the disk's own record before we clean up the VM, because the cleanup preserves the disk through that disk's own lifecycle, and the lifecycle refuses a record with an open step. A disk that is still bound to the VM is parked again under its own allocation before the VM is destroyed. It checks every unresolved task on its source node and requires an empty active-task list on every cluster node. The API identity needs `Sys.Audit` on those nodes, in addition to complete storage audit permissions. It also requires a complete conflict-free resource audit and independent ownership proof: the full current VM marker and recorded volumes, or the disk's full allocation UUID, namespace, and token. An unmarked clone, absent artifact, running or failed task, missing task record, incomplete visibility, or uncertain allocation remains blocked.

After a managed VM cleanup deletion task succeeds, the CPI polls read-only volume absence for up to 90 seconds, bounded by any shorter caller deadline. PVE can remove an empty ISO directory and recreate it during storage activation. NFS directory-cache defaults can delay visibility for up to 60 seconds; see the [NFS mount documentation](https://man7.org/linux/man-pages/man5/nfs.5.html). The longer window allows this convergence without repeating a deletion. It still requires a successful, complete listing and independent visibility proof. If absence remains unproven, the allocation retains its pending deletion evidence and requires explicit reconciliation.

When `delete_vm` or `has_vm` refuses because an open record ties a VM with no index row to a member the cluster reports offline, we have two ways out. We can bring the member back and retry, or, when the member is gone for good, we remove it from the cluster with `pvecm delnode <member>` and retry. Once the member leaves the cluster list, the CPI no longer consults the tie, and we close the open record with the cleanup command above.

The same command can finalize an already completed disk deletion whose success readback failed. This task-backed path requires exactly one recorded submitted `imgdel` operation. Its UPID must identify the recorded node and the volume's embedded VMID and storage, and independent task observation must report `stopped` and `OK`. The target must match earlier observed ownership. Complete historical absence and a fresh exact backing and storage-membership check must then prove that no owned artifact remains. The command records `cleaned` without issuing another remote mutation or rewriting the original planned and submitted steps. A missing UPID, unrelated task, changed target, remaining artifact, or incomplete visibility still blocks this path.

For a persistent allocation whose synchronous response was lost, the attested command accepts its original `create_persistent_volume` intent only when the birth filename contains the exact namespace and full allocation UUID, its target and untouched charges match the frozen plan, and the intent retains the exact-name absence observation made before submission. A complete historical audit must prove either owned, detached storage or complete artifact absence. The command preserves the unknown step and never retries allocation. If cleanup itself loses a deletion response, a later invocation can finalize the exact full-UUID target only after fresh task settlement, unchanged backing, and complete absence; it does not submit another delete. Known deletion UPIDs still require successful completion.

For an ephemeral allocation with a lost synchronous response, cleanup requires the full allocation UUID in the birth filename and the recorded absence check from before submission. The original target and charges must match the frozen plan. While the VM exists, its full allocation marker, the unattached volume, the exact size, and all guest references must be verified independently. The command never substitutes the older numeric ephemeral filename for UUID provenance. A preexisting name blocks allocation before the CPI submits a request; matching size does not establish ownership.

A root creation or clone whose response was lost needs the original request/response receipt as well as its recovered UPID. Retain that receipt at the forwarding boundary before interrupting the CPI. Do not reconstruct it from a task list or a matching template ID. Supply the private receipt file with the exact original step and recovered task identifiers:

```bash
cpi storage-journal cleanup \
  --config /path/to/cpi.json \
  --authority-id operator-writer --previous-writer-fenced \
  --remote-tasks-settled \
  --allocation-id FULL-ALLOCATION-UUID \
  --decision-id incident-1234-root-cleanup \
  --recovered-task-step ORIGINAL-STEP-ID \
  --recovered-task-upid ORIGINAL-UPID \
  --recovered-task-evidence /private/evidence/original-response.json
```

The receipt records its schema version, namespace, allocation UUID, exact original step, request method and path, selected request identity fields, response status, and UPID. Creation receipts must include the full allocation marker and destination VMID. Clone receipts also identify the source endpoint, destination node, clone mode, and any required storage and format settings. Upload receipts identify the intended ISO filename and content type. The CLI rejects symlinks, nonregular files, public permissions, oversized files, and trailing JSON. These are retained operator records, not signed PVE attestations. The command records them with its decision evidence and still obtains fresh task and ownership observations from PVE.

A root clone or import can also stop before PVE starts any task, because a node drain or a migration makes PVE refuse the request. When the record holds evidence of that refusal, or evidence that the CPI never sent the request, the failing `create_vm` settles the record itself, and the Director's retry creates the VM fresh. Otherwise, or when that call cannot prove that the request left nothing behind, the CPI leaves a VM record in `reconciliation_required` whose only step is a planned root step with no UPID and no volumes. No receipt exists for such a step, because PVE never answered with a task. We settle it with the same command, without the recovered-task flags.

```bash
cpi storage-journal cleanup \
  --config /path/to/cpi.json \
  --authority-id operator-writer --previous-writer-fenced \
  --remote-tasks-settled \
  --allocation-id FULL-ALLOCATION-UUID \
  --decision-id incident-1234-unstarted-root
```

The three attestations carry the same meaning as everywhere else. `--authority-id` names the operator who owns the journal write. `--previous-writer-fenced` asserts that no Director task and no CPI process is still working on this allocation. `--remote-tasks-settled` asserts that every request the stopped process sent to PVE has finished, including any whose answer was lost. We confirm both before we run the command.

The CPI accepts only a record whose single step is that planned root clone or import, and whose target and charges match the frozen plan. It then checks the cluster for itself, and it refuses at the first of these checks that fails:

- The storage audit must pass its gate and hold no evidence for the allocation.

- Every node's active task list must be readable and empty, so a running clone or a migration of the template blocks the command.

- No guest on any node may hold the VMID, whether it is a QEMU guest or a container.

- No volume named for the VMID may remain on any current or historical storage of any node, including shared pools, and the refusal names the volume, node, and storage it found.

- No HA resource may exist for `vm:<vmid>`, and an HA read that fails for any other reason also refuses.

The command refuses for 15 minutes after the record's last write, because a request that left the CPI just before the failure could still be running on PVE, and the refusal names the time to rerun. We skip that wait when the record already carries evidence that PVE refused the request before it started a task, or that the CPI never sent it. That evidence comes from a failed root creation on this release or later, and a record from an earlier release always waits. A rerun after a stop between the two writes does not wait again, as long as the closing proof came after a full quiet period.

On success the command closes the attempt with no submission verified, and it then records the allocation as `cleaned`, which releases its charges. It sends no request to PVE, and it writes only the journal. This path is not a way around the receipt rule above. It applies only when no task exists at all, so a root step that carries a UPID, a record with a second step, and any other shape still needs the recovered-task form or refuses as before.

Root allocation tasks may finish with an error and still leave an owned VM. Only the exact pending root task may use terminal failure as settlement evidence. The task must have stopped, and every cluster node must report an empty active-task list. Cleanup then requires either the full VM marker and exact root and auxiliary volume readbacks or complete VM and artifact absence. A marked VM whose root was never created can also be removed, but only after its configuration has no disk references and every current and historical backing is checked for files at its VMID. A failed deletion or ISO upload does not gain this exception. Durably observed steps do not require expired task logs to be fetched again.

An interrupted cleanup retains its original unknown steps. A later invocation may proceed after a lost stop, destruction, volume deletion, or HA purge response only when it freshly observes the required effect. It does not repeat a request whose outcome remains unknown. A remaining VM after an unknown destruction or a remaining volume after an unknown deletion blocks that path. HA recovery also verifies that other resources remain in shared rules with their existing policy.

If destruction succeeded before an unattached ephemeral volume or ISO could be removed, the earlier cleanup admission must already contain its ownership proof. Recovery combines that retained identity with fresh guest absence, unchanged backing, exact content, and a complete reference scan. It rejects unrelated files at the VMID. Cleanup preserves the original submission history and records the final disposition separately.

`--remote-tasks-settled` also attests that accepted synchronous requests have finished. An empty PVE task list cannot prove this. Retain that investigation under the decision reference before invoking cleanup.

The attested cleanup command can also close a VM generation whose only mutation intent is a planned shared-pool creation, before any VM or storage write. The frozen plan must identify a valid shared pool, not a pool-based lock; mutation charges, additional steps, and ambiguous attempt history block this path. Writer fencing, fresh task settlement, a complete historical audit, authoritative VM absence, and a scan for files at the planned VMID are required. Cleanup preserves the original planned step and the shared pool, records `cleaned`, and releases only the unused allocation generation. Outstanding reservations in the frozen plan are preserved as history; they are not evidence of an acquired resource.

After a successful VM-owned volume deletion task, normal cleanup waits up to 30 seconds for a complete absence observation, checking every 500 milliseconds. These checks read storage membership and permissions; they never repeat the deletion. Cancellation or an unproven deadline leaves the step submitted for explicit reconciliation. Logs distinguish still-present content, unavailable or malformed listings, and incomplete visibility using bounded reason codes without backend response text.

For a VM's already deleted agent ISO, the command accepts one submitted `vm.delete.volume` step whose successful `imgdel` task identifies the exact node and storage. The ISO must match an earlier observed VM-owned volume and the frozen ISO plan. Deletion from another node is allowed only on the same shared backing. Complete historical absence, current backing and node access, and fresh exact volume absence must all be verified. Cleanup then runs the existing VM and infrastructure disposition checks before recording `cleaned`. It preserves the submitted step and does not authorize ordinary lifecycle replay or another ISO deletion.

The same attested cleanup command also supports one submitted agent ISO upload whose task completed successfully but whose readback failed. It requires the exact frozen ISO target and outstanding charge, the current full VM ownership marker, unchanged backing, and exact ISO listing and detail sizes. The recorded `imgcopy` worker may run on another node in the independently observed cluster. PVE can copy the upload to its destination over SCP. Cleanup queries that exact worker node and UPID and requires `stopped` and `OK`. It also scans the worker’s task history for the exact start second and task type, through a complete bounded set of pages, and requires one matching successful task with a valid recorded start and end time. Missing, duplicate, conflicting, or unavailable task history blocks cleanup. Because the task has no file identity, the listed inode change time must fall within that recorded interval, including its endpoints. This timestamp remains corroboration, not independent ownership proof; clock differences or later inode changes can still block cleanup. Successful admission permits deletion of that exact ISO and the independently owned VM resources. It does not permit upload replay or mark the original submitted step observed.

Cleanup failures include a bounded stage code. For example, `cleanup_lock_step_settlement` means that cleanup read back a lock step or a parker protection write and the journal refused to save that settlement. The refusal names the first step the write was settling, says how many more there were, and describes the journal's failure, as in `cleanup_lock_step_settlement: the journal refused to save the lock settlement of step <step id> (<kind>): journal durability failure; reconcile before mutation (<operation> <path>: no space left on device)`. `cleanup_pending_mutation_settlement` means that cleanup could not admit an unsettled step, or that the task or fencing evidence it needs was not given. When it can't admit a step, the refusal names that step and its state, and when the step is a lock step or a parker protection write that settlement left planned, it also says why, such as the reason its lock pool read failed. When attestations are missing, the refusal names the first step cleanup admitted and the flags we need to add, as in `pending mutation cleanup requires explicit writer fencing and independently settled remote tasks; step <step id> (<kind>) is planned; rerun with --previous-writer-fenced, --remote-tasks-settled, and --authority-id`. `cleanup_historical_audit` means complete resource visibility failed, and `cleanup_vm_ha` means HA membership or purge readback could not be verified. These codes omit raw backend responses. Inspect the retained audit and task evidence before another invocation.

The command saves the attestations and task evidence without marking the old configuration step observed. Its permission to proceed exists only during this cleanup invocation. A new failed cleanup step blocks further writes; another invocation must establish fresh evidence. Allocation replay, adoption, and ordinary lifecycle operations do not inherit this permission.

Normal VM deletion may retain ephemeral storage under the configured retention policy. The journal records this as `vm_deleted_retained`. The same agent can create a new VM generation, while the retained artifacts remain auditable and prevent cluster rebinding. Later cleanup keeps the old generation closed, including when its cleanup response is uncertain. The `keep_failed_vm` policy leaves a failed allocation unresolved and does not use this retained-deletion state.

## Upgrade and roll back

The journal outlives every CPI release that writes to it, so an upgrade or a rollback has to leave each record readable by the release that runs next. The journal keeps every record for good, closed ones included, and the audit reads the plan of every record it holds. A record that the next release can't read therefore stays in front of that release's audit for as long as the namespace exists.

### Upgrade from 0.9.x

We upgrade a Director that runs 0.9.x straight to 0.10.3 or later. Releases 0.10.0, 0.10.1, and 0.10.2 wrote each plan's storage definitions under different key names, so they refused every plan a 0.9 release wrote with `invalid plan evidence; audit required`, and their audit reported each such record as `historical allocation plan could not be decoded`. Release 0.10.3 reads plans in both forms and writes the form that 0.9 releases read.

Each VM record stores a fingerprint of the job configuration that shapes its VM, and a `create_vm` that resumes or falls back on the record compares it with the current configuration. Releases 0.9.x and 0.10.0 through 0.10.2 hashed the release version into that fingerprint, because the job template renders it into the configuration. A record that one of those releases opened as a `create_vm` record and that is still open therefore can't be resumed after any release change, and that includes the upgrade to 0.10.3. A resume refuses with `VM execution defaults changed; reconciliation required`, and a fallback refuses with `frozen VM execution inputs changed; no replacement allocated`.

So before the upgrade, we drain every open VM record. We run `storage-journal audit --summary` and look at each `record:` line with `kind=vm` whose state is `planned`, `submitted`, `observed`, or `reconciliation_required`. Those four are the open states. A `create_vm` on a record in `ready_to_return` or `adopted` returns the existing VM without comparing the fingerprint, and `deleted`, `cleaned`, and `vm_deleted_retained` have no VM left to resume. For each open record, we either let the `create_vm` finish, or we clean the record up with `storage-journal cleanup` or the Director's `delete_vm`. The command `storage-journal finalize-cleanup` closes a record only after the allocation's resources are already gone, so we use it for a record whose VM and disks no longer exist, as [Record adoption or completed cleanup](#record-adoption-or-completed-cleanup) describes. A record we miss refuses its next `create_vm` after the upgrade, and we drain it then in the same way.

A deployment that set a removed `pve.placement` key whose successor lives under `pve.ha`, such as `pve.placement.anti_affinity.use_ha_rules`, `pve.placement.pin_az_via_ha_rules`, or `pve.placement.dlb.enabled`, has to add a `pve.ha` block on the deploy that upgrades it, because the job template refuses the removed keys. That deployment has to drain its open VM records before that deploy as well.

From 0.10.3 on, the fingerprint a new record stores leaves out the release version and the API transport settings. Those settings are `pve.endpoints`, `pve.endpoint_cache_dir`, and `pve.api_endpoint_discovery`, and they decide how the CPI reaches the PVE API and not what it builds. We can change the release, or set, change, or remove those settings, while VM records that 0.10.3 or later opened are open, and a resume or a fallback still matches. Adding a `pve.ha` block still refuses the resume and the fallback, because it changes what the CPI builds. A record that 0.10.0 through 0.10.2 opened stored its fingerprint with every setting included, so it matches only while all of them, the release version included, stay as they were when it opened.

Plan decoding is a separate matter, and none of this affects it. Release 0.10.3 reads the plans of every record in both key forms, closed records included, so the audit completes without any draining.

### Roll back to 0.9.7

We roll back to 0.9.7 only when the namespace holds no record that a release from 0.10.0 through 0.10.2 wrote. A 0.9.7 CPI reads the plans that 0.9 releases and 0.10.3 or later write, but it can't read a plan in the 0.10.0 through 0.10.2 form. After such a rollback, the 0.9.7 audit reports each of those records as `historical allocation plan could not be decoded` and never completes, so every call that waits on the audit is refused. A record that 0.10.0 through 0.10.2 opened also keeps that release's storage fingerprint, even after 0.10.3 adds a fallback attempt to it, so a 0.9.7 fallback on it refuses with `retry policy or frozen membership changed; no replacement allocated`.

Three more conditions apply to every rollback below 0.10.0.

1. No record of a `replicate` VM

   The journal record of a VM that runs with `pve.ha.local_policy` at `replicate` carries a `replication` section. Every release before 0.10.0 reads records with unknown fields disallowed, so it refuses that record and stops listing the journal at the first record it can't read. One such record therefore makes every journal listing in the namespace fail, not only the reads of that VM.

2. No planned HA rule update

   Release 0.10.0 added the `vm.Cluster.UpdateHaRules` step, which a 0.9.7 `storage-journal cleanup` doesn't know, so it refuses a VM record that holds that step in `planned` with `cleanup refuses unresolved allocation or asynchronous mutation`. The `audit --summary` output shows each such step as a `planned step:` line of that kind. Before we roll back, we let the Director's `delete_vm` or the current release's `storage-journal cleanup` settle each of those records.

3. No open VM record

   A 0.9.7 CPI hashes the release version into the VM execution fingerprint, and a record that 0.10.3 or later opened stores the fingerprint without it. A 0.9.7 resume or fallback therefore refuses an open VM record that a newer release wrote, and it refuses one that opened under a `pve.ha` block as well, because 0.9.7 has no such block to hash. Before we roll back, we drain every open VM record in the way the upgrade section describes, by letting the `create_vm` finish or by cleaning the record up with `storage-journal cleanup` or `delete_vm`.
