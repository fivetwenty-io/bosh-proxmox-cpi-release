# Troubleshooting

This is a symptom-first triage runbook. Start from the failure you see, follow the diagnosis steps, apply the fix. For log access commands, ISO verification, orphan cleanup procedures, and preflight checks, see the [Operations Runbook](operations.md).

## Reading CPI errors

The CPI surfaces three error shapes in BOSH task output:

- **`Bosh::Clouds::CloudError`** (`ok_to_retry: false`), which is a terminal failure. The Director will not retry, and operator action is required.

- **`Bosh::Clouds::VMCreationFailed`** (`ok_to_retry: true`): transient `create_vm` failure. The Director retries the create with identical arguments, up to its `max_vm_create_tries` budget (default 5). If those retries also exhaust, the error escalates to the task log as a permanent failure.

- **`Bosh::Clouds::CloudError`** (`ok_to_retry: true`): transient fault from a method the Director has no retry loop for. The CPI already exhausted its internal retry budget before surfacing it; retrying the deploy usually succeeds once the underlying fault clears.

Errors appear in the BOSH task debug log. To view them:

```bash
bosh task <id> --debug
bosh task <id> --debug 2>&1 | grep -E '"method":"|"error":|pve:'
```

For instructions on accessing the CPI log file on the Director VM, see the [Operations Runbook](operations.md).

## Authentication and permission failures

### 401 Unauthorized or token rejected

**Symptom**

A failed call wrapped by the CPI. The text after the `PVE API error:` prefix is the message PVE returned and varies by PVE version:

```text
PVE API error: <PVE 401 authentication message>
```

A transient worker recycle during login instead surfaces as `auto-login failed` or `failed to parse login response`; those are retried automatically and covered in [PVE Transient Transport Faults](pve-transient-transport.md).

**Diagnosis**

The token format must be `PVEAPIToken=<user>!<tokenid>=<secret>`, where `<user>` includes the realm (e.g., `bosh@pve` or `root@pam`). Verify `pve.api_token` in the rendered config on the Director VM:

```bash
sudo cat /var/vcap/jobs/pve_cpi/config/cpi.json | jq '.api_token'
```

Check that privilege separation is disabled on the token:

```bash
curl -sk -H "Authorization: $PVE_TOKEN" \
  https://<pve>:8006/api2/json/access/users/<user>/token/<tokenid> | jq '.data.privsep'
# must return 0
```

**Fix**

Set `privsep=0` on the token in the PVE web UI or via `pveum token modify`. Ensure `pve.user` carries the realm suffix. See [PVE API Permissions](pve-api-permissions.md) and [PVE Settings](pve-settings.md).

### 403 Permission denied on specific operations

**Symptom**

A failed call wrapped by the CPI. The text after the `PVE API error:` prefix is the permission message PVE returned for the denied path:

```text
PVE API error: <PVE 403 permission message>
```

**Diagnosis**

The token lacks the ACL grant required for the operation. Different CPI methods require different privileges: `VM.Allocate` for create/delete, `Datastore.AllocateSpace` for disk operations, `SDN.Allocate` for SDN management.

**Fix**

Grant the missing privilege in the PVE web UI under Datacenter → Permissions. See the per-method privilege table in [PVE API Permissions](pve-api-permissions.md).

## Configuration and startup errors

### Missing required field

**Symptom**

```text
config validation failed: host is required: set pve.host or pve.endpoints; user is required; vm_storage is required; disk_storage is required; network_bridge is required
```

or

```text
config validation failed: one of password or api_token is required
```

**Diagnosis**

The rendered `cpi.json` on the Director is missing one or more required properties. View it:

```bash
sudo cat /var/vcap/jobs/pve_cpi/config/cpi.json
```

**Fix**

Add the missing values to your deployment manifest under `properties.pve.*` and redeploy. See [Configuration](configuration.md).

### Invalid agent_mode value

**Symptom**

```text
config validation failed: agent_mode must be one of cloudinit|noagent|auto, got "X"
```

**Fix**

Set `pve.agent_mode` to `cloudinit`, `noagent`, or `auto`. The default is `cloudinit`. The `auto` value selects configdrive bootstrap for all stemcells.

### agent_mode: registry or registry.* keys rejected

**Symptom**

```text
config validation failed: agent_mode "registry" is no longer supported (the BOSH registry was deprecated upstream); set agent_mode to "cloudinit"
```

or, for a leftover `registry.*` property (rendered as a `registry_*` config key):

```text
config validation failed: config key "registry_endpoint" is no longer supported (the BOSH registry was removed)
```

**Fix**

The BOSH registry agent mode has been removed in line with the upstream BOSH deprecation. Remove `pve.agent_mode: registry` and all `registry.*` properties from the CPI config. Set `pve.agent_mode: cloudinit` (or omit it, since `cloudinit` is the default). See [Configuration](configuration.md#removed-bosh-registry).

### VMID range too low

**Symptom**

```text
config validation failed: vmid_range_start must be ≥100
```

**Fix**

Set `pve.vmid_range_start` to 100 or higher in your manifest.

### Unknown field in config

**Symptom**

```text
config: decode failed: <json error>
```

**Diagnosis**

The CPI uses `DisallowUnknownFields` when parsing `cpi.json`. A typo in a property name causes an immediate decode failure.

**Fix**

Compare the failing `cpi.json` against the property list in [Configuration](configuration.md). Correct the misspelled field name and redeploy.

### A cpi-config entry has its properties at the wrong level

**Symptom**

```text
cpi: context override rejected: context carries "host", "password", "user" at the top level; cpi_config properties must sit under pve: and agent:
```

or

```text
cpi: context override rejected: context carries "pve.vmid_rang_start", which the pve_cpi job spec does not define; check the spelling
```

**Diagnosis**

The Director merges a cpi-config entry's `properties:` into the request context exactly as written. The CPI reads only the `pve:` and `agent:` maps, so a `host` and `user` written at the top level never reach it. Before this check, such an entry ran against the job-level cluster without a word. The CPI now refuses an entry that has `host` together with `user`, `password`, or `api_token` at the top level and no `pve:` map. It also refuses a key under `pve:` or `agent:` that is not a property of the job spec, which is almost always a typo.

A single warning is logged instead of a failure when a top-level key matches a spec name without its prefix, such as a lone `node`, or when an `agent:` map carries `blobstore`, which cannot be overridden per request. A top-level key the CPI does not recognize at all is logged at debug level, because a Director may add keys of its own. An entry with empty properties sends the same context as a Director without cpi-config, so it stays on the job-level cluster.

A property named `vm` replaces the Director's own `vm` key. The CPI logs an error that names the clash and ignores the extra keys, so rename the property.

A property named `stemcell` that is not a map is ignored and logged the same way, so it never fails the request.

The spelling rule covers flat `pve_*` keys as well as keys under `pve:`, so `pve_vmid_rang_start` fails the same way `vmid_rang_start` under `pve:` does.

**Fix**

Move the properties under `pve:` and `agent:`, and correct any misspelled name. Before:

```yaml
- name: az2
  type: pve
  properties:
    host: pve2.example.com
    user: bosh@pve
    api_token: ((az2_token))
```

After:

```yaml
- name: az2
  type: pve
  properties:
    pve:
      host: pve2.example.com
      api_token: ((az2_token))
```

### An entry fails with no credentials or an incomplete credential group

**Symptom**

```text
config: context entry for host "pve2.example.com" changes pve.host but supplies no credentials; set pve.api_token, or pve.user and pve.password, and pve.ca_cert if that cluster uses a private CA
```

or, when the entry keeps the job's host and port and changes only its `endpoints` list

```text
config: context entry for host "pve1.example.com" changes pve.endpoints but supplies no credentials; set pve.api_token, or pve.user and pve.password
```

or

```text
config: context entry for host "pve2.example.com" sets pve.password but its credential group is incomplete, and an entry never borrows job-level credentials to complete it; set pve.api_token, or pve.user and pve.password
```

**Diagnosis**

Credentials travel with the whole ordered endpoint list as a group of `user`, `password`, and `api_token`. An entry inherits the job-level group only when its primary endpoint and its whole `endpoints` list match the job's. An entry that changes `host` or `port`, or that adds, drops, replaces, or reorders an endpoint, inherits none of the group, and an entry that names any credential key gets only the credentials it names. The effective group must hold an `api_token`, or a `user` together with a `password`, so a bare `password` or a bare `user` fails. The message names the entry's host and the property keys, and never a credential value. The CPI does this on purpose, because an entry that inherited the job token would send it to the other cluster.

**Fix**

Set `api_token` on the entry, or set both `user` and `password`. If the cluster sits behind a private CA, set `ca_cert` on the entry too, because the job-level CA does not follow the request to another primary endpoint. An entry that keeps the job's primary and changes only its list keeps the CA but still needs its own credentials. When the entry uses `user` and the cluster's realm differs from the job's, set `realm` or write `user` as `user@realm`. [Multi-Cluster Deployments](multi-cluster.md#per-entry-credentials-and-ca) covers the full rules.

### The Director rejects a deploy with "must specify a CPI"

**Symptom**

```text
AZ 'z1' must specify a CPI when CPI config is defined
```

The Director prints this when a deploy runs against a cloud-config whose AZs don't all name a CPI.

**Diagnosis**

Once a Director has an active cpi-config, it requires every AZ in the cloud-config to carry a `cpi:` key that names one of the cpi-config entries. This is a Director check, not a CPI check, so no CPI call ever starts. The usual cause is that we applied the cpi-config with `scripts/bosh update-cpi-config` and haven't yet re-applied the cloud-config, so the old one still has AZs with no `cpi:`. We run `bosh cpi-config` to see the entry names and `bosh cloud-config` to see which AZs lack a binding.

**Fix**

1. Run `bosh cpi-config`.
   We should see one entry per cluster, such as `pve-az1` and `pve-az2`.

2. Re-apply the cloud-config through the wrapper. For the Director's own cloud-config we run `scripts/bosh ucc`, and for CF we run `scripts/cf cloud-config`.
   We should see a line saying that the cpi-config is active and that the AZ-to-CPI binding layer is applied. `scripts/bosh ucc` binds `z1` to `pve-az1`, and `scripts/cf cloud-config` binds `z1` and `z2` to `pve-az1` and `z3` to `pve-az2`.

3. If we apply the cloud-config with the BOSH CLI directly, we add `cpi: <entry name>` to every AZ ourselves, or we pass the matching `-o manifests/bosh/multi-cpi-azs.yml` or `-o manifests/cf/multi-cpi-azs.yml` layer.
   We should see the update accepted.

4. Run the deploy again.
   We should see it get past the error. We know it worked when the deploy no longer prints "must specify a CPI".

If the Director rejects the cloud-config update itself because an AZ names an entry that doesn't exist, the entry's name in `cpi:` doesn't match the cpi-config, and we correct the spelling. [Applying a cpi-config on a live Director](multi-cluster.md#applying-a-cpi-config-on-a-live-director) has the full order of steps.

### Stemcell path outside staging directory

**Symptom**

```text
create_stemcell: open <path>: path escapes staging root
```

or a similar `os.Root` path-escape error referencing the configured `stemcell_staging_dir`.

**Diagnosis**

`pve.stemcell_staging_dir` is set and the BOSH director supplied a stemcell image path that resolves outside the declared root. This is a configuration mismatch: either the staging directory is set too narrowly, or the director is supplying an unexpected path.

**Fix**

Set `pve.stemcell_staging_dir` to a directory that is a parent of all paths the director supplies (typically the BOSH blob store temp directory), or remove the property to revert to unrestricted path access. See [Configuration](configuration.md).

### PVE CA certificate parse failure

**Symptom**

```text
config validation failed: pve.ca_cert: no valid PEM certificates found
```

**Diagnosis**

`pve.ca_cert` is set but the value is not valid PEM-encoded certificate data. The CPI validates the PEM at startup using `crypto/x509`.

**Fix**

Verify the PEM block with `openssl x509 -text -noout -in <cert.pem>`. Ensure the property contains the full PEM block including `-----BEGIN CERTIFICATE-----` and `-----END CERTIFICATE-----` markers. Remove the property to fall back to the system trust pool. See [Configuration](configuration.md).

## VM creation failures

When `create_vm` fails with `create_vm refused:` and a count of audit conflicts or issues, see [An operation fails with an allocation audit refusal](#an-operation-fails-with-an-allocation-audit-refusal).

### Target node not set

**Symptom**

```text
create_vm: target node not set in cloud_properties.target_node or config.node
```

**Fix**

Set `pve.node` in the CPI config (the common case) or set `target_node` in `cloud_properties` for per-VM overrides. See [Configuration](configuration.md).

### No node in the availability zone can host the VM

**Symptom**

With `az_enforcement: strict`, `create_vm` fails with an error such as the following.

```text
create_vm: no node in availability_zone "z1" (pve1, pve2) can host the VM (pve1: node offline; pve2: storage utilization ceiling exceeded). Free capacity in the availability zone, or set az_enforcement to warn in this placement block to allow placement on pve.node
```

With the default `warn`, the same detail appears in a Warn log line that reads `no viable candidates in the requested availability zones; falling back to config.node`, and the VM lands on `pve.node`, which may be outside the AZ.

**Cause**

Every node that `az_map` lists for the AZ was rejected. The reason after each node says why, for example `node offline`, `node in maintenance`, `insufficient free memory`, or `storage utilization ceiling exceeded`. A node that only the tag in its notes puts in maintenance reads `node in maintenance (its notes carry the maintenance tag "<tag>")`, so we know to edit the node's notes rather than look for PVE HA maintenance. A node that the node health check doesn't call placeable for a reason other than maintenance reads `node not placeable (<reason>)`, and while the cluster has lost quorum every node reads `node not placeable (entry node does not report the cluster quorate)`. That case is covered in [Cluster not quorate](#cluster-not-quorate). A node reported as `node not found in the cluster` is usually a typo in `az_map`, and that error is not retriable.

**Fix**

Bring the listed nodes back, free capacity, or correct the `az_map` entry. A strict failure caused by transient reasons is retriable, so the Director retries it. If the AZ has only one node and that node is in maintenance, map the AZ to a second node or keep `az_enforcement` at `warn`. The key lives in the placement block, so a cpi-config entry that carries its own `pve_placement` block needs its own copy. See [Configuration](configuration.md).

### VMID range exhausted

**Symptom**

```text
no free VMID in range [100, 8999]: all 8900 IDs exhausted
```

or

```text
AllocateWithRetry: failed to allocate VMID after 10 attempts (last attempted VMID <N>)
```

**Diagnosis**

List existing VMIDs to see how many are in use:

```bash
pvesh get /cluster/resources --type vm | jq '.[].vmid' | sort -n
```

**Fix**

Delete unused VMs to free VMIDs, or widen the range by setting `pve.vmid_range_end` to a higher value (maximum 8999; the 9000–29999 band is reserved for persistent-disk VMIDs).

### Too many persistent disks at create time

**Symptom**

```text
create_vm: too many persistent disks at create time (N); CPI reserves scsi29 (headroom) and scsi30 (cloud-init drive)
```

**Fix**

Reduce the number of persistent disks passed at create time to 28 or fewer. If your workload genuinely requires more, disks can be attached after VM creation via `attach_disk`.

### NIC or bridge configuration failed

**Symptom**

```text
create_vm: configure NICs vmid=N: <error>
```

**Diagnosis**

Verify the bridge exists on the PVE node:

```bash
ip link show <bridge>
pvesh get /nodes/<node>/network | jq '.[] | select(.iface == "<bridge>")'
```

**Fix**

Set `pve.network_bridge` to an existing Linux bridge name (e.g., `vmbr0`). See [Configuration](configuration.md).

### create_vm refuses a static IP that a VM already holds

**Symptom**

```text
create_vm: IP conflict detected — address 10.254.48.10 is already statically assigned to VM 3343 (old-director) on bridge/vnet "vmbr0"; choose a different IP or remove the conflicting assignment before retrying
```

The address, VMID, and VM name here are examples, and ours will differ. `bosh create-env` prints the same text when the Director's own VM is the one being created. When the network carries a VLAN tag, the message adds `vlan <tag>` after the bridge name.

**Diagnosis**

Before it creates a VM, the CPI scans every guest on the cluster for a static `ipconfigN` entry that holds the requested address on the same bridge or vnet. The scan counts stopped VMs on purpose, because a stopped VM gets its address back when it starts, and two guests would then fight over it. The scan can't see DHCP leases, devices outside PVE, or the guests of a cluster member that is offline, so a clean scan isn't proof that the address is free. We read the named VM with `qm config <vmid>` on its node and check its `ipconfig` and `net` lines.

**Fix**

1. Decide whether the VM named in the message still matters.
   We should be able to tell from its name, its tags, and its Notes.

2. If it still matters, choose a free address. For a Director, we set a free `internal_ip` in `manifests/bosh/vars.yml` (or in the slot's `slot.yml`), and for a deployment we change the static IP in the network or the instance group.
   We should see the next create succeed with no conflict message.

3. If the VM is abandoned, we remove it, or we remove just its static address with `qm set <vmid> --delete ipconfig0`, using the index the config shows.
   We should see `qm config <vmid>` no longer list the address.

4. Run the create again.
   We know it worked when `create_vm` passes the guard and the new VM comes up on the address we chose.

[Deploying with bosh create-env](bosh-create-env.md#choosing-internal_ip) covers the choice of the Director's address.

### VM will not start

**Symptom**

```text
create_vm: start vmid=N: <error>
```

**Diagnosis**

Check resource limits and quota on the PVE node:

```bash
pvesh get /nodes/<node>/status
qm config <vmid>
```

**Fix**

Free memory or CPU capacity on the node, or adjust `cores` and `memory` in `cloud_properties`. If the VM is orphaned after a failed create, see the [Operations Runbook](operations.md) for manual cleanup.

### Leaked VMID after post-create fault

**Symptom**

The CPI reported an error after creating the VM but before the director recorded the CID. A VMID is occupied on PVE with no corresponding BOSH record.

**Diagnosis**

Look for VMs in the VMID range that carry no BOSH tags:

```bash
pvesh get /cluster/resources --type vm | jq '.[] | select(.tags == null) | {vmid:.vmid, name:.name}'
```

**Fix**

See the [Operations Runbook](operations.md) for orphan cleanup procedures. The CPI runs `cleanupVM` (stop + delete) automatically before retrying, but cleanup can itself fail and leave a leaked VMID requiring `qm destroy`.

### create_vm fails at VM root creation during a node drain and the record stays in reconciliation_required

**Symptom**

A `create_vm` fails at the phase `VM root creation` while a Proxmox node drains or a migration runs. The task output and the CPI log now carry PVE's own error, such as `VM is locked (migrate)`, after the phase name. When PVE refused the request, the failing call usually settles the record itself. The record sits in `reconciliation_required` only when the outcome is unknown or when that call could not prove that the request left nothing behind. The call then fails with an error the Director does not retry, and a `create_vm` that later resumes the record refuses with a message about an unsubmitted root step unless it can prove the same thing.

**Diagnosis**

We run `storage-journal audit --summary` and look for a `record:` line of kind `vm` in `reconciliation_required` whose reason names `VM root creation`. We then read the CPI log for the failed call, where the `root_submission` field says whether PVE refused the request, the CPI never sent it, or the outcome is unknown. Only a refusal or an unsent request lets the CPI settle the record on its own. An unknown outcome, such as a timeout, always needs the operator command. We also confirm on PVE that no guest or volume holds the record's VMID.

**Fix**

Most of the time we do nothing, because the failing `create_vm` settles a refused root step itself. When the frozen plan allows another attempt, the call continues on a new VMID. When it allows none, the call records the allocation as `cleaned` and fails with `VMCreationFailed` and `ok_to_retry` set, and the Director's retry creates the VM fresh. The Director doesn't retry a call that could not settle the record, and a later deploy creates the VM under a new agent ID, so nothing else settles that record on its own. In that case we run `storage-journal cleanup` with `--authority-id`, `--previous-writer-fenced`, and `--remote-tasks-settled`, as [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority) describes. It settles the record once every node's active task list is empty and no guest, volume, or HA resource holds the VMID. A record from an earlier release makes the command wait for 15 minutes after the record's last write, and the refusal gives the time to rerun. After the record is cleaned, the next `create_vm` creates the VM fresh.

### VM is locked

**Symptom**

`delete_vm` (or a `create_vm` rollback) fails repeatedly against the same VMID with a message naming a lock type and a recovery command:

```text
PVE VM 106 on node "pve01" is locked (clone); recover with `qm unlock 106` on node "pve01", then retry: ...
```

Because this error is retriable, the BOSH Director keeps re-driving the same failing call, and `bosh task <id> --debug` shows the identical error repeating across retries without ever succeeding.

**Diagnosis**

A worker process (`pvedaemon` or a `qm` child) was killed, or the PVE node rebooted, while a `clone`, `create`, `backup`, `migrate`, `snapshot`, or `rollback` task was in flight against the VM. PVE writes the operation's name into the guest config's `lock:` attribute before starting the task and only clears it on that task's normal completion; a task that dies mid-flight leaves the lock behind permanently. Every subsequent stop/destroy call against that VMID is rejected by PVE's own guest-config lock check until the lock is cleared. PVE's HTTP API has no unlock endpoint, so nothing the CPI does over the API can clear it unilaterally.

Confirm the lock directly:

```bash
qm config <vmid> | grep ^lock:
```

**Fix**

The CPI attempts an automatic recovery first: if it is authenticated as the `root@pam` superuser via **password** (`pve.user: root`, `pve.realm: pam` or `pve.user: root@pam`, and a password), it retries the failing stop/destroy call once with PVE's `skiplock` parameter, which bypasses the guest-config lock check. PVE honors `skiplock` **only** for that exact identity; it rejects the parameter for every other identity, including an API token owned by `root@pam` (`pve.api_token: root@pam!<token-id>=<secret>`) and a least-privilege token issued to any other user, regardless of the ACL roles or privileges granted to that user, because a token's authenticated identity always carries a `!<token-id>` suffix, which never equals the bare `root@pam` PVE's check requires. When the CPI is *not* authenticated as `root@pam` via password, or the `skiplock` retry itself fails, the error above is the final, actionable outcome and manual recovery is required:

```bash
qm unlock <vmid>
```

Run this on the PVE node that hosts the VM (the node named in the error message). Once unlocked, the BOSH Director's next retry of `delete_vm` (or the original `create_vm`, if the lock was hit during a rollback) succeeds normally, and no CPI restart or manifest change is needed.

**`pve.fast_path_delete` and this same `skiplock` dependency:** `fast_path_delete`'s destroy calls also rely on `skiplock=true` to reclaim a locked or still-running VM without a separate unlock/stop step. If `fast_path_delete: true` is set under an identity `skiplock` is not honored for, the CPI logs a startup Warn naming the configured identity (see [Configuration Reference](configuration.md) for `pve.fast_path_delete`); check the CPI process log for that Warn before assuming a manual `qm unlock` is the only path forward.

**Interaction with `debug.keep_failed_vms` and the `bosh-create-failed` tag**

When a `create_vm` rollback (`cleanupVM`) hits this condition and cannot clear the lock (not `root@pam`, or the `skiplock` retry also failed), the VM is left running and orphaned. It was never meant to be preserved, but it ended up stuck regardless of the `pve.debug.keep_failed_vms` setting (see [CPI Methods, `create_vm`](cpi_methods.md#create_vm) for that flag's normal, opt-in preserve-for-inspection behavior). The CPI tags it `bosh-create-failed` on a best-effort basis (when the failing rollback has a BOSH deploy identity to tag with) so an operator can find it the same way:

```bash
pvesh get /cluster/resources --type vm | jq '.[] | select(.tags != null and (.tags | contains("bosh-create-failed"))) | {vmid:.vmid, node:.node, tags:.tags}'
```

A VM found this way needs the same `qm unlock <vmid>` fix before it can be destroyed or adopted.

### A VM's metadata lock is held by a process that died

`set_vm_metadata`, `set_disk_metadata`, and stemcell reference counting each take a lock on the VM before they rewrite its tags and description. The lock lives in a PVE resource pool named `bosh-lock-vm-<vmid>`, and the pool's comment holds the claim of whoever has it. When another process holds the lock for the whole 10-second wait, the call fails with a retriable error that quotes that claim.

```text
withVMIDLock: lock "bosh-lock-vm-4242" is held by owner=set_vm_metadata/4242@director-0/1234-9f2c1a7e-7 exp=1790778395, which lapses at 2026-09-30T14:26:35Z: AcquireClusterLock: timed out after 20s waiting for lock "bosh-lock-vm-4242": ...
```

We read the owner token from left to right. `set_vm_metadata/4242` is the operation that took the lock and the VMID it locked, `director-0` is the host the CPI ran on, and `1234` is the CPI's process ID on that host. `9f2c1a7e` is a random number that process drew when it started, and the trailing `7` counts the locks that process has taken. `exp` is the claim's expiry in Unix seconds, and the error repeats it as a UTC time.

A claim clears by itself at its recorded expiry. A VM lock's claim lasts 25 minutes from the moment it was taken, so a lock that a dead process left behind is free again within 25 minutes, and the first call after that takes it over. When we have lengthened a backoff curve or the transient attempt budget under `pve.retry`, the claim lasts longer, and `exp` still says exactly when it lapses.

When we can't wait that long, we can clear the lock at once, but only after we have confirmed that the process is gone. We log in to the host the token names and look for the process ID.

```bash
ps -p 1234 -o pid,cmd
```

If `ps` prints no process, or prints one that isn't the CPI, the holder is gone. We read the claim once more to make sure it is still the same one, and then we delete the pool.

```bash
pvesh get /pools --poolid bosh-lock-vm-4242 --output-format json
pvesh delete /pools --poolid bosh-lock-vm-4242
```

Deleting the pool while the process that holds it is still alive lets two writers into the VM's metadata at the same time, which is exactly what the lock exists to prevent. Each writer reads the tags and rewrites them, and whichever writes last silently drops the other's changes. We never delete the pool on a guess.

The VMID claim that `create_vm`, `delete_vm`, the `create_vm` rollback, and the deferred-teardown sweep hold uses the same pool name. Its claim names `create_vm/<vmid>`, `delete_vm/<vmid>`, `create_vm-rollback/<vmid>`, or `deferred-teardown-sweep/<vmid>`. A delete's claim lasts about 25 minutes, or the request's deadline when that is longer, and a create's claim lasts `pve.operation_timeout.create_sec` plus about 12 minutes. While a claim that a dead process left behind stands, `delete_vm` of that VM fails with the error above, and the sweep leaves the VM alone. We clear it with the same checks and the same two commands. Deleting a claim whose create is still running lets the sweep destroy a VM that the create is still building, so we confirm that the process is gone first here too.

A parker's protection lock uses the same pool name. Its claim names a parker operation such as `transfer_out/90000`, and it lasts just under four minutes on the shipped retry settings, longer when `pve.retry` lengthens the curves, so we let it lapse rather than delete it.

### Every create_vm times out reaching the PVE API

**Symptom**

A deploy reaches "Creating missing vms" and every instance fails with the same error, while `create-env` for the Director on the *same* network succeeded:

```
create_vm: allocate+create VM: vmid: list cluster resources: cluster.ListResources:
... Get "https://<pve_host>:8006/api2/json/cluster/resources?type=vm":
dial tcp <pve_host>:8006: connect: connection timed out
```

**Diagnosis**

`create-env`'s CPI runs on the workstation, which can reach the PVE API; the **in-VM CPI** runs on the Director, so this only appears once a deploy drives the Director's CPI. It means the Director cannot reach `https://<pve_host>:8006`. The usual cause is the **host firewall**: with `pve-firewall` enabled, `8006` is allowed only from a management source set, and a Director on an isolated SDN subnet is not in it. A `connect: connection timed out` (no RST) is the signature of a DROP, not a routing black hole, because the packet reaches the host and is dropped.

Confirm from inside the Director (jumpbox user, key in `creds.yml:/jumpbox_ssh/private_key`):

```bash
ssh -i <key> -o IdentitiesOnly=yes jumpbox@<internal_ip> \
  'curl -sk -o /dev/null -w "%{http_code}\n" --max-time 10 https://<pve_host>:8006/'
```

A timeout confirms the block; `200` means the API is reachable and the fault is elsewhere. Inspect the live rules on the host: `iptables -S | grep 8006`.

**Fix**

Permit the isolated subnet to reach the API. `BOSH_PVE_ENV=<env> ./scripts/bosh net-up` does this automatically (idempotent rules in `/etc/pve/nodes/<node>/host.fw` for the configured subnet → `8006` + ICMP, then a firewall reload); `net-status` shows them and `net-down` removes them. See [Networks, Host firewall for API access from the isolated subnet](networks.md#isolated-test-network-sdn).

### delete_vm or has_vm refuses because a record ties the VM to an offline member

When a VM has no index row and a cluster member is offline, the CPI cannot prove the VM is gone while an open allocation record names that member. The error says the record ties the VM to the member and that absence cannot be proven. This is the narrow case where a VM was created just before its node went dark, so the record is the only evidence we can still read.

We have two ways out. We can bring the member back, and the next retry reads the member directly and settles the question. If the member will never return, we remove it from the cluster with `pvecm delnode <member>`, which drops it from the cluster member list, and then we retry the call. We close the open record afterwards through the retained-authority delete described in [Audit and recover storage allocations](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority).

### set_disk_metadata or create_disk fails because a node is offline

**Symptom**

```text
set_disk_metadata: disk "pvd-..." is not attached to a VM on any online node, and the cluster reports pve3 offline, so it may be attached to a VM there; metadata not persisted: ListGuestsAuthoritative: could not list guests on node(s) pve3; refusing to decide from a partial fleet; the cluster reports node(s) pve3 offline, and their guests' configs can't be read until they return, so retry once node(s) pve3 are back in the cluster
create_disk: no allocation submitted: create_disk: hinted VM is not on any online node, and the cluster reports pve3 offline, and listing it again did not find the VM there either
```

The `set_disk_metadata` message ends with the error from its second listing of the node. When the cluster reports the node online again by the time that listing fails, the listing error doesn't call the node offline, so the message itself says `retry once pve3 is back in the cluster` before it.

**Diagnosis**

Both calls look for their target on the nodes the cluster reports online, and they leave out a node that is down. When the target turns up on an online node, the call goes ahead and the down node doesn't matter. When it doesn't, `set_disk_metadata` first reads the cluster index, which still lists the down node's guests. If every guest listed there is a container, a template, or a `bosh-parker` VM, no VM on the node can hold the disk, so the call reports it as not attached, logs a warning that names the node, and doesn't fail. Otherwise, and for `create_disk`, the call lists the left-out node again with the full retry budget, because a node whose corosync link drops for a few seconds keeps its guests running, and a target found there lets the call go ahead. These errors mean that the target wasn't on any online node and that the second listing didn't settle it, so the target is most likely on the node the error names. The CPI can't read or change a VM on a node that is down, and it won't guess that the target is gone, so it fails the call with a retriable error. `set_disk_metadata` writes nothing, and `create_disk` says "no allocation submitted" when it fails before it submits one.

**Fix**

The Director doesn't retry either call, so the deploy task fails, and a rerun of the deploy finishes the work. We bring the node back and rerun the deploy, and the calls find the target there. When the VM is under PVE HA, HA recovers it onto another node, and a rerun after that finds it there instead. If the node will never return and the VM isn't under HA, BOSH resurrection or `bosh cck` recreates the VM on another node, and the deploy that follows finds it there. A node that we remove for good with `pvecm delnode <node>` drops out of the scan entirely.

### A disk call fails because a node is offline and the holder scan can't prove the disk is unattached

**Symptom**

```text
disk "local-lvm:vm-9001-disk-0": not found among the reachable guests, but node(s) pve3 were excluded as offline; cannot prove the disk is unattached, so retry the operation once node(s) pve3 are back in the cluster
```

The call's own step, such as `ParkDisk: holder scan` or `IsDiskParked: cluster scan`, comes before the message.

**Diagnosis**

Before the CPI attaches, detaches, parks, moves, or deletes a disk, it scans the guest configs of the cluster for a VM that holds the disk. The scan leaves out a node that the quorate cluster reports offline, so a node that is down doesn't stall it. When a VM on an online node holds the disk, that answer stands, because a disk is attached to one VM at a time. When no VM on an online node holds it, the disk could still be attached to a guest on the node that was left out. Treating it as unattached could then attach one volume to two VMs or delete a volume that a VM still uses, so the call fails with a retriable error that names the node and changes nothing.

The park inside `create_disk` is the one exception. It parks the volume that the same call created a moment earlier, which no guest can hold yet, so `create_disk` goes ahead while a node is offline and logs the nodes its scan skipped.

**Fix**

We bring the node back into the cluster and then rerun the deploy or the command that failed, and the scan reads the node's guests again. When the node will never return, we remove it from the cluster with `pvecm delnode <node>`, and the scan stops leaving it out.

## VM ownership refusals

### A call refuses a VM this Director does not own

**Symptom**

```text
delete_vm: refusing to act on VM 101 for CID 101, which this Director does not own (other-director): the VM is owned by Director <uuid>, and this request comes from Director <uuid>. If the Director's record is stale, drop it with cloud-check's "Delete VM reference" or bosh delete-deployment --force
```

The same refusal can come from `reboot_vm`, `set_vm_metadata`, `attach_disk`, `detach_disk`, or `snapshot_disk`. A VM that we can see in PVE has the same cause when `has_vm` answers `false` for it, or when `get_disks` answers `VMNotFound`. In every case the CPI log carries the verdict at error level, with `ownership_reason` and `ownership_detail` fields.

**Diagnosis**

The reason in parentheses says which check failed.

| Reason | What the CPI found |
|---|---|
| `other-director` | The VM's `bosh-owner--` tag names another Director, or the VM carries two different owner tags. |
| `parker` | The CID reached a disk parker. |
| `template` | The CID reached a stemcell template. |
| `not-bosh` | The VM carries no owner tag, no `bosh-cpi` tag, and no Director metadata lines in its Notes, or the VMID names a container. |
| `cluster-mismatch` | A stamped CID names a different cluster than the VM's `bosh-cluster--` tag records, and `pve.cluster_stamp_aliases` doesn't change that answer, because the tag is the VM's own record of its cluster. When the VM carries no cluster tag, the CID's stamp differs from this cluster's own stamp and from every `pve.cluster_stamp_aliases` entry, or it's `00000000`. [A call refuses a CID that names another cluster](#a-call-refuses-a-cid-that-names-another-cluster) covers the same reason for a VMID that is absent. |
| `token-missing` | A stamped CID carries a token, and the VM carries no `bosh-cid--` tag. |
| `token-conflict` | The VM carries several `bosh-cid--` tags, and only some of them match the CID. |

A token mismatch never shows up as a refusal. When a stamped CID's cluster matches and its token doesn't, the VM it named is gone and another VM holds the VMID, so the CPI answers `VMNotFound` and leaves that VM alone.

We read the VM's tags and Notes with `qm config <vmid>` on its node, and we compare the owner tag with the Director UUID that `bosh env` prints.

**Fix**

The fix depends on why the CID reaches a VM we don't own.

- The Director's record is stale
  The VM the Director recorded is gone, and its VMID now holds another VM. We drop the record with cloud-check's "Delete VM reference" in `bosh cck`, or with `bosh delete-deployment --force` when the whole deployment is going away. Cloud-check offers "Delete VM reference" only when the agent on the VM is unresponsive, and it finds nothing to resolve while the agent still answers. Neither escape touches the VM.

- An operator removed the `bosh-cpi` tag from one of our VMs
  A VM created before the owner tag existed passes on its `bosh-cpi` tag or on the `director:`, `deployment:`, and `name:` lines in its Notes. When both are gone, we add `bosh-cpi` back with `qm set <vmid> --tags`, keeping the tags the VM already has.

- A `bosh create-env` state file was lost
  The state file is the only record of the Director's `director_id`, so the old Director VM's owner tag names a Director that no longer exists. See [Deploying with bosh create-env](bosh-create-env.md#a-lost-state-file-and-the-ownership-guard).

Setting `pve.vm_ownership_guard: warn` lets `has_vm` and `get_disks` answer for the VM while we investigate. It never lets a call change the VM.

### A call refuses a CID that names another cluster

**Symptom**

```text
delete_vm: refusing to answer for CID 101-99aabbcc-4e5f6a7b, because VM 101 does not exist on this cluster and the CID names another cluster (cluster-mismatch): the CID names cluster 99aabbcc, this cluster's stamp is 0a1b2c3d, and no cluster_stamp_aliases entry lists 99aabbcc. The VM may still run on the cluster the CID names, for example after the request's cpi_config entry was pointed at a different cluster. Point the entry back at that cluster, or, if this cluster's root CA was replaced, list the old stamp in pve.cluster_stamp_aliases. If the VM is really gone, drop the record with cloud-check's "Delete VM reference" or bosh delete-deployment --force
```

The same refusal can come from `reboot_vm`, `set_vm_metadata`, `attach_disk`, or `detach_disk`. `has_vm` answers `false` for such a CID and logs the verdict at error level, and `delete_snapshot` answers success with a warning. When guests on this cluster carry the CID's `bosh-cluster--` tag, the detail counts them and suggests the alias key, because a root CA rotation leaves such guests behind. They're only a hint, because a remote migration or a backup restore copies the tag too.

**Diagnosis**

The CPI found no VM with the CID's VMID on any member of the cluster this request reached, and the CID's stamp doesn't name that cluster. The VM the CID named may still be running on the cluster that the stamp does name. We decode the CID with `pve-ops decode --json <cid>`, which prints its `cluster_stamp` and `token`, and we read each cluster's own stamp on any of its nodes:

```bash
# The first eight hex characters of the root CA's SHA-256 fingerprint
pvesh get /nodes/$(hostname)/certificates/info --output-format json \
  | jq -r '.[] | select(.filename == "pve-root-ca.pem") | .fingerprint' \
  | tr -d ':' | tr 'A-F' 'a-f' | cut -c1-8
```

When an entry was repointed while a VM ran on the old cluster, the Director shows a particular pattern. `bosh cck` reports nothing to resolve, because the agent on the VM stays responsive and the Director never asks the CPI. `bosh recreate` stops the instance's jobs and then fails at `delete_vm` with the refusal above. The CPI refuses once and doesn't retry, the VM's configuration on the original cluster is unchanged, and the VM keeps running. The instance's jobs stay stopped until the next `bosh start` or `bosh recreate`. A repoint also has to move the whole credential group together with `host` and `node`, because a token for the old cluster fails authentication against the new one before any VM call is made. [What we see if an entry is repointed anyway](multi-cluster.md#what-we-see-if-an-entry-is-repointed-anyway) walks through the whole sequence.

**Fix**

The fix depends on which cluster the stamp names.

- The stamp names another cluster we still run
  The request's `cpi_config` entry or AZ was pointed at a different cluster after the VM was created. We point the entry back at the cluster the stamp names, together with its `node` and its whole credential group, or we give that cluster an entry of its own, and we apply the change with `scripts/bosh update-cpi-config`. The refusals stop and the call reaches the VM. If a recreate had already stopped the instance's jobs, we run `bosh start` or `bosh recreate` for that instance afterwards. We never fix this by repointing the entry at the other cluster for good, because [the hard rule against editing a live entry](multi-cluster.md#never-edit-a-live-entrys-host-or-repoint-a-live-az) still holds.

- The stamp is this cluster's own, from before a root CA rotation
  We add the old stamp to `pve.cluster_stamp_aliases`, at the job level or in the entry for this cluster, and redeploy the CPI. [Rotating a cluster's root CA](operations.md#rotating-a-clusters-root-ca) walks through it.

- The VM is really gone
  We drop the record with cloud-check's "Delete VM reference" in `bosh cck`, or with `bosh delete-deployment --force` when the whole deployment is going away. Cloud-check offers "Delete VM reference" only when the agent on the VM is unresponsive. A VM that still runs on the cluster the stamp names has a responsive agent, so `bosh cck` shows no problem and no such choice, and the first fix above applies instead.

`pve.vm_ownership_guard: warn` doesn't relax this refusal, and `has_vm` answers `false` in both modes, because no reading of an absent VMID tells us the CID's VM is gone.

## Stemcell upload and import failures

### Stemcell storage is local-only on a multi-node cluster

**Symptom**

```text
create_stemcell: stemcell storage "X" is local-only but the cluster has N nodes; stemcell_storage must be a shared storage pool (NFS, Ceph, CIFS, etc.) accessible from all cluster nodes
```

**Fix**

Set `pve.stemcell_storage` to a storage pool that is shared across nodes (`shared=1` in `storage.cfg`). Acceptable types: `nfs`, `cifs`, `glusterfs`, `cephfs`, `dir` with shared=1. See [Configuration](configuration.md#stemcell-storage).

### Storage not available on the configured node

**Symptom**

```text
PVE API error: storage 'X' is not available on node 'Y'
```

**Diagnosis**

The storage carries a `nodes` restriction in `storage.cfg` that excludes the node the call was addressed to. For stemcell uploads this should not occur on current releases: when the stemcell storage is node-restricted and `pve.node` is not an owner, we address the storage-scoped calls (upload, server-side download, and content listings) to the restriction set's first owning node and log the retarget at info. Seeing this error means some other storage (for example `pve.vm_storage` during clone) excludes the node the VM landed on.

**Fix**

Either widen the storage's `nodes` restriction in `storage.cfg` to include the node, or pin placement to an owning node (`cloud_properties.target_node` for `create_vm`, an AZ whose `az_map` entry names the node, or `pve.node`).

### Block storage rejects qcow2 upload

**Symptom**

A rejection from PVE, surfaced through the CPI behind the `PVE API error:` prefix, naming the offending storage type (`lvmthin` shown here as an example):

```text
PVE API error: can't upload to storage type 'lvmthin'
```

**Diagnosis**

Block-based storage types (`lvm`, `lvmthin`, `zfspool`, `rbd`) cannot accept file uploads.

**Fix**

Set `pve.stemcell_storage` to a file-based storage type. See [Configuration](configuration.md#stemcell-storage).

### Import content type not enabled

**Symptom**

The upload succeeds but the file is not accessible, or PVE returns a 400 error on the import path.

**Diagnosis**

Verify the storage has `import` content enabled:

```bash
grep "^dir:\|^nfs:\|^cifs:" /etc/pve/storage.cfg -A5 | grep content
pvesh get /storage/<stemcell_storage> | jq '.data.content'
```

**Fix**

Enable `import` content on the storage in the PVE web UI under Datacenter → Storage. See [PVE Settings](pve-settings.md#2-enable-import-content-on-stemcell-storage).

### Legacy integer stemcell CID

**Symptom**

```text
ParseStemcellPathCID: CID "5042" missing leading ':' — expected ":light:<storage>:import/<file>" or ":heavy:<storage>:import/<file>"
```

**Diagnosis**

The BOSH state database holds a legacy integer (template-VMID) CID from a previous CPI version. The current CPI uses a path-identity string CID: `:light:<storage>:import/<file>` for an operator-managed qcow2, `:heavy:<storage>:import/<file>` for one the CPI uploaded.

**Fix**

Run `bosh delete-stemcell <os>/<version>` and then `bosh upload-stemcell` to regenerate the CID in the correct format. If the stemcell record is orphaned in the DB, use `bosh cck` to reconcile.

### Missing cloud_properties.name

**Symptom**

```text
create_stemcell: cloud_properties.name is required for direct-qcow stemcell upload
```

**Fix**

Ensure the stemcell manifest's `cloud_properties` block contains a `name` field. Official BOSH stemcells include this; custom stemcells may omit it. Add it to the stemcell metadata before upload.

### The first bosh clean-up --all fails on stemcell rows

**Symptom**

```text
Error: Attempt to delete object did not result in a single row modification (Rows Deleted: 0, SQL: DELETE FROM "stemcells" WHERE ("id" = 1))
```

The error appears on a Director that has a cpi-config with more than one entry, during the "Deleting stemcells" part of the first `bosh clean-up --all`.

**Diagnosis**

This is a race inside the Director, not a CPI failure. The Director runs one thread for each stemcell row, and a stemcell registered with several entries has several rows. Two threads then delete the same rows, so the second delete matches nothing. Every CPI `delete_stemcell` call in the same task succeeds. `bosh delete-stemcell` is serial and doesn't hit the race. [`bosh clean-up --all` fails the first time, then succeeds](multi-cluster.md#bosh-clean-up---all-fails-the-first-time-then-succeeds) explains it in full.

**Fix**

1. Run `bosh clean-up --all` again.
   We should see the task finish, because the first run already removed the rows.

2. Run `bosh stemcells`.
   We should see that the stemcells we removed are gone and nothing is left half registered. We know it worked when the second run ends with no error.

If the second run fails the same way, or fails on something other than the stemcell rows, the cause is something else, and the task's CPI log shows which call failed. See [Reading CPI errors](#reading-cpi-errors).

### bosh clean-up --all fails with "CPI not found in cpi-config"

**Symptom**

```text
Error: CPI 'az2-p4' not found in cpi-config
```

The error appears during `bosh clean-up --all` on a Director whose cpi-config once had an entry with that name and no longer does.

**Diagnosis**

The Director keeps one stemcell row for each cpi-config entry the stemcell was registered with, and it deletes each row through that row's CPI. A row whose entry has left the cpi-config has no CPI to call, so the task fails at that row. The Director deletes stemcells before orphaned disks, so the disks in the same run are left as well.

**Fix**

1. Put the entry back in the cpi-config with its old name, and run `scripts/bosh update-cpi-config`.
   We should see the Director accept the cpi-config.

2. Run `bosh clean-up --all`.
   We should see the stemcell rows and the orphaned disks deleted, with every CPI call ending in success.

3. Remove the entry again with `scripts/bosh update-cpi-config`.
   We know it worked when `bosh stemcells` lists no row for that entry and `bosh disks --orphaned` is empty.

We avoid this by cleaning up before an entry goes away. We delete the deployments that use its AZs and run `bosh clean-up --all` while the entry is still in the cpi-config, and only then remove it.

## Disk operation failures

### Snapshot guard blocks disk attach

**Symptom**

```text
attach_disk: VM <N> (node X) has <k> snapshot(s) [<names>]: attaching a persistent disk while snapshots exist makes the disk invisible in all prior snapshot rollbacks. Delete all snapshots before attaching persistent disks, or set pve.allow_disk_ops_with_snapshots=true in CPI config to bypass this guard.
```

**Diagnosis**

List snapshots on the VM:

```bash
qm listsnapshot <vmid>
```

**Fix**

Delete all snapshots before attaching persistent disks. If you understand the data-loss risk (snapshot rollback will not see the disk), you can bypass the guard by setting `pve.allow_disk_ops_with_snapshots: true` in the manifest and redeploying. See [Snapshot guard on disk operations](cpi_methods.md#snapshot-guard-on-disk-operations).

### Local-backend disk on different node from VM

**Symptom**

```text
attach_disk: local-backend disk <cid> lives on node X but VM <vmid> runs on node Y, and cross-node disk migration is disabled by configuration (pve.disk_migration: "off"). ...
```

or, for a disk created before stable disk identities:

```text
attach_disk: local-backend disk <cid> lives on node X but VM <vmid> runs on node Y, and this is a legacy disk whose CID is its volume name ...
```

**Fix**

By default (`pve.disk_migration: on_attach`) we migrate a stranded stable-ID disk to the VM's node automatically, so the first message only appears when the knob was set to `off`: remove the override (or set `on_attach`) and retry, or move the disk by hand. The second message is a real limitation: the migration renames the volume, and a legacy disk's CID is the volume name, so migrating it would orphan the CID. Recreate the VM pinned to the disk's node, move the volume manually, or use a shared storage backend (`nfs`, `cephfs`, `cifs`, etc.) for `pve.disk_storage`. See [Persistent Disks](persistent-disks.md).

### Resize with unsupported unit

**Symptom**

```text
unsupported size unit in "X" (only GiB supported)
```

**Fix**

Specify disk sizes in GiB in the BOSH deployment manifest. Other units (`M`, `T`) are not accepted.

### Resize shrink attempted

**Symptom**

The resize operation returns a PVE error indicating the new size is smaller than the current size.

**Fix**

PVE does not support disk shrink. You can only increase disk size. See [Persistent Disks, Known Limitations](persistent-disks.md#known-limitations).

### Parker anchor missing (parked disk with no holder)

**Symptom**

```text
attach_disk: disk <cid> was created under the parked strategy and its CID promises a parker anchor, but no VM in the cluster references the volume; the parker holding it was likely deleted out-of-band. Verify the volume is intact on storage, then set pve.parked_anchor_strict: false to proceed against the free-floating volume and retry
```

or, when a parker vanishes between the cluster listing and its config read:

```text
disk holder vmid <N> (node X) sits inside the parker band [90000,90999] but its config vanished mid-scan; a parker VM holding <volid> was likely deleted out-of-band. ...
```

or, when the volume the parker held is provably gone from storage as well:

```text
attach_disk: disk <cid> was created under the parked strategy and its CID promises a parker anchor, but no VM in the cluster references the volume and the volume <volid> is not on storage; the parker VM and the disk it held were both removed out-of-band, so the data is gone. Remove the disk from the Director's records with `bosh -d <deployment> cck` (or drop it from the create-env state file) and redeploy to have a fresh disk created
```

`create_vm` with `disk_cids` reaches the attach path, so it returns the same message under its own method name.

**Diagnosis**

A disk created under the parked strategy is held by a parker VM whenever it is detached; the CPI never deletes parkers, so a promised disk with no holder means someone removed the parker out-of-band (`qm destroy` after clearing protection, a cluster restore, a cleanup script). The volume itself may still be intact on storage. Check:

```bash
pvesm list <disk_storage> | grep <volid>
./scripts/disk-audit --config cpi.json
```

**Fix**

Verify the volume exists and its data is intact. Then set `pve.parked_anchor_strict: false` in the CPI manifest (or cpi-config entry) and retry: the CPI treats the disk as free-floating, and the next detach re-parks it onto a fresh parker, restoring the anchor. Re-enable strict afterwards (remove the property). Labs that intentionally delete parkers can leave the property false. See [Persistent Disk Strategy](persistent-disk-strategy.md).

That recovery applies to a volume that is still intact, because it hands the CPI a disk it can go on using. The third message above is a different case, and no setting recovers it. The volume itself is gone, so the disk has to leave the Director's records before the deployment can move again. Run `bosh -d <deployment> cck` and choose to delete the disk reference, or drop the disk from the create-env state file, and then redeploy so that a fresh disk is created.

`delete_disk` reaches this refusal only when the volume is still on storage, or when the CPI cannot prove that the volume is gone. The CPI proves an absence by reading the storage's content listing and finding no entry for the volid. It cannot settle the question from the error instead, because on `dir`, NFS, and CIFS storage a missing file comes back as an HTTP 500 naming `volume_size_info` rather than as a 404, and that one error also covers a denied read and an export that went away. A `delete_disk` whose volume is provably gone returns success instead, because nothing is left to delete. A token without `Sys.Audit` at `/access` cannot read a listing that PVE left unfiltered, so it cannot prove an absence at all. The refusal then stands, and the CPI writes a warning to its log naming why the proof did not land.

### Absence unproven on a dir storage with no is_mountpoint

**Symptom**

A parker-anchor refusal stands even though the volume is gone, and the CPI log carries a warning whose error reads:

```text
storage <name> is a dir storage with no is_mountpoint and its content listing came back empty, which a dropped mount produces as readily as a genuinely empty storage; set is_mountpoint on that storage so PVE reports it offline instead of listing nothing
```

**Diagnosis**

The CPI proves a volume absent by reading the storage's content listing. On a `dir` or `btrfs` storage that carries no `is_mountpoint` flag, an empty listing proves nothing. PVE still lists the bare mount point when the backing filesystem has gone away, and it even recreates `images/` underneath it, so a dropped mount and a genuinely empty storage look identical. The CPI therefore accepts an empty listing as proof only from a storage PVE refuses to activate when its backing is unreachable. That means NFS, CIFS, the block and Ceph plugins, and any `dir` or `btrfs` storage carrying `is_mountpoint`. On a plain `dir` storage, other volumes in the listing are what prove the tree is really mounted, so the refusal stands only when the listing is empty.

**Fix**

Tell PVE that the storage is a mount point, which makes it fail loudly instead of listing nothing:

```bash
pvesm set <storage> --is_mountpoint yes
```

The flag takes effect on the next call, because the CPI reads it live rather than from its storage cache. A storage whose only volume was the one just deleted still lists empty for an honest reason, and that case reads as unproven until another volume lands there.

The local-backend cluster scan, which walks the nodes looking for a node-pinned volume, classifies the storage the same way. It reads the storage index live the first time it needs a classification, so the flag we set a moment ago is the flag the scan uses, and no cache has to expire first. When that read cannot be made, the scan falls back to the classification the backend was built with, and a fallback that carries no storage type counts as no classification at all, which leaves the absence unproven instead of letting the scan guess.

### Absence unproven because an empty listing was contradicted

**Symptom**

A parker-anchor refusal stands, or an orphan sweep is skipped, and the CPI log carries a warning whose error reads:

```text
storage <name> listed no content but its absence is contradicted by <source>: <detail>; the export may be mounted from the wrong tree, so the volume is not proven gone
```

or, when the check that would have corroborated the empty listing failed instead of answering:

```text
storage <name> listed no content and the <source> check that would corroborate it did not land, so the volume is not proven gone: <error>
```

`<source>` names where the evidence came from, and it is one of `cluster configs`, `allocation journal`, or `storage status`.

**Diagnosis**

An NFS or CIFS export that mounts but serves the wrong tree lists nothing at all. The mount itself succeeded, so PVE activates the storage without complaint, and both types sit on the CPI's allow-list of storages whose listing fails outright when the backing is gone. Left alone, the proof would read that empty listing as evidence that every volume on the storage is gone, and `delete_disk` would report success over a disk whose data is intact. The realistic shape is a filer that lost its dataset and now exports the empty parent directory, or an export that somebody repointed.

So when a listing comes back empty on a storage we would otherwise trust, the CPI asks three sources whether anything contradicts it. It stops at the first source that answers, and the order is the cost order:

- **The cluster's VM configs** come first. A config that still references a volume on the storage contradicts an empty listing, and the check costs no extra call on `delete_disk`, `attach_disk`, and a `create_vm` that carries `disk_cids`, because those calls already read every VM config in the cluster to find the disk's holder. On node-pinned storage the reference has to come from a VM on the same node we listed, because a storage name such as `local-lvm` is a different tree on every node, while on shared storage a reference from any node counts. No other caller has that reading in hand. `has_disk`, `delete_vm`, the orphan sweeps that run after a failed create, and the local-backend cluster scan go straight to the next source.

- **The allocation journal** comes next. It contradicts an empty listing when the CPI recorded allocating some other volume on the storage and never recorded deleting it, and it answers on every caller without touching the cluster. The disk we are asking about never counts against itself. The journal still holds an open allocation record for that disk at the moment we ask, and it holds exactly that record whether the volume is gone or not. The journal reads per node on node-pinned storage for the same reason the configs do, so a record made against `local-lvm` on another node contradicts nothing here, while on shared storage any node's record counts. The journal also misses a disk that was born before the journal existed, and it misses everything once the journal directory has been wiped.

- **The storage's own status on the node** comes last, because it is the only source that spends an API call. It contradicts an empty listing when the storage is not active on that node, and that is the only contradiction it draws. A used figure cannot settle the question, because PVE reports the used bytes of the whole mounted filesystem while a content listing covers only the content types the storage is configured for. One export that carries a backup storage's `dump` directory beside an images storage would therefore report bytes in use against every honest empty listing on the images storage. `has_disk` and the orphan sweeps carry no setting an operator could turn off to get past a refusal like that. When the status does show at least 1 GiB in use with nothing listed, the CPI writes a warning naming the storage, the node, and the byte counts, and the proof goes on to succeed.

A source that fails rather than answers also leaves the absence unproven, which is the second message above. A check that did not land is not a check that agreed.

One shape still gets through. A wrong-tree export that no VM config references, and that the allocation journal holds no other record for, proves absent from its empty listing whatever its used figure says. A storage holding only the disk we are asking about is the everyday version of that shape. The journal cannot rescue that one either, because the only disk it could name there is the one under proof, and that disk never counts against itself. At the PVE API level such a storage looks exactly like one whose last volume was genuinely deleted. The warning about bytes in use with nothing listed is the trail to the cases where PVE did see something. An operator chasing a disk that went missing this way should search the CPI log for that storage name.

**Fix**

Go to the node and look at what the storage is actually serving:

```bash
pvesm status --storage <storage>
pvesm list <storage>
findmnt /mnt/pve/<storage>
ls -la /mnt/pve/<storage>/images
```

Then compare the storage's backing against the filer. The definition in `/etc/pve/storage.cfg` carries a `path` for a dir-style storage, a `server` and an `export` for NFS, and a `server` and a `share` for CIFS. Confirm on the filer that the export our storage names still points at the dataset that holds our disks. An export somebody repointed, or a dataset a filer rebuild left empty, is the fault this refusal exists to catch, and remounting the right tree resolves it with the data intact.

If the storage turns out to be genuinely empty, `pve.parked_anchor_strict: false` lets the calls that refuse on the parker-anchor guard proceed. Those are `delete_disk`, `attach_disk`, and a `create_vm` carrying `disk_cids`, for a disk whose CID promises a parker anchor. With the property set, the guard logs and returns without running the proof at all, and `delete_disk` folds a missing volume into success. That setting turns off the protection this section describes, so set it only after inspecting the export on the node and confirming that the data is not there. Remove the property again once the deployment is moving, so that the anchor guard gets its proof back.

The setting reaches no further than that guard. `has_disk`, the stale-slot check in `delete_vm`, the orphan sweeps that run after a failed create, and the local-backend cluster scan that `delete_disk`, `attach_disk`, and `detach_disk` run to locate a node-pinned volume all keep asking for the proof, whatever the property says. A contradiction raised during that scan comes back as a retriable error, and the Director re-drives the call until it clears. Those paths therefore move again only once the contradiction is gone from the storage itself, which means remounting the right tree, or clearing whatever the named source still points at.

### Parked-disk records fill a parker's description

**Symptom**

```text
transfer in: write intent record on parker vmid <N> (fail-closed: the record is the crash-window identity carrier): ... description: value may only be 8192 characters long
```

The same ceiling had a quieter shape on an ordinary detach, where the parker
still had a free slot and the record was advisory:

```text
WARN parker provenance: provenance not updated  parker_vmid=<N> volid=<volid> error=... parker provenance store is full
```

**Diagnosis**

Releases before this fix never collected parked-disk records, so a long-lived
parker accumulated entries for disks that had left by a route nothing recorded,
until the next write crossed PVE's description cap. `detach_disk` and
`delete_vm` then failed closed rather than park a disk whose identity they could
not record. Failing closed is the right answer to that state; reaching the state
at all is the defect. An ordinary detach failed differently: the parker still had
free slots, so it took the disk and lost only the record, which is how a parker
ends up holding a volume it carries no entry for.

Read the store to confirm what is in it:

```bash
pvesh get /nodes/<node>/qemu/<parker-vmid>/config --output-format json | jq -r .description | grep -o '<!--BOSH:.*-->'
./scripts/disk-audit --config cpi.json
```

**Fix**

We fix this by upgrading. Every provenance write now collects records whose volume nothing on that parker references and whose `parked_at` is over an hour old, and a parker whose live records genuinely fill the store hands the disk to another parker instead of failing. An ordinary park confirms room for the record before it moves the disk, so a full store no longer costs a record silently.

To clear an affected parker before upgrading, we confirm from `disk-audit` which records name volumes the parker no longer holds, and we edit those records out of its description by hand. We make the edit while no Director task touches that parker, because a deploy, a detach, or an orphan cleanup can write the same description. `qm set --description` replaces the whole description, so we pin the edit to the config we read. `qm config` doesn't print the config's digest, so we read the description and the digest together with `pvesh get ... --output-format json`. That output quotes the description as a JSON string, so we unquote it with `jq -r` before we edit it, because a copy of the quoted string would write escaped newlines and quotes into the description. We run both of the following blocks as root on the PVE node that hosts the parker, and `<node>` is that node's name.

```bash
pvesh get /nodes/<node>/qemu/<parker-vmid>/config --output-format json > parker-config.json
jq -r .digest parker-config.json
jq -r .description parker-config.json > parker-description.txt
```

We remove only the stale records from `parker-description.txt`, keep the rest of the JSON exactly as it was, and write it back with the digest that the first `jq` printed.

```bash
qm set <parker-vmid> --digest <digest> --description "$(cat parker-description.txt)"
```

When PVE refuses the write because the digest no longer matches, something changed the description after we read it, so we read it again and start the edit over. See [Persistent Disk Strategy](persistent-disk-strategy.md).

### delete_vm warns that a node-local volume is not held by its node

**Symptom**

The CPI log of a `delete_vm` task holds a warning like this one.

```text
delete_vm: the VM's volume local-lvm-data:vm-<vmid>-ephemeral-0 is on node-local storage local-lvm-data and node <node> does not hold it, either because the storage is not usable on this node or because this node's copy of the storage has no such volume, so the destroy cannot free it. It will stay behind on the node that holds it, and needs removing there once that node is back
```

The delete itself succeeds.

**Diagnosis**

The VM's config sits on a node that doesn't hold one of its volumes, and the volume lives on a storage that is local to each node. This happens after we move a dead node's VM config to a live node by hand, as [the dead-node procedure](operations.md#the-dead-node-procedure) describes. PVE destroys the VM from the live node and logs nothing about the volume. The storage may be inactive on that node, or missing from it. A storage defined for every node is active on the live node too, so the destroy looks in the live node's own copy, finds no such volume, and skips it. The volume stays on the node that holds it. The warning names the VM, the volume ID, and the storage, and it names the likely node when the storage is limited to specific nodes. It doesn't say which cause applies, because the node can't tell.

**Fix**

Wait until the node that holds the volume is back in the cluster. Then confirm that nothing references the volume, and remove it on that node, as step 7 of the dead-node procedure lists.

### delete_vm refuses to destroy VM with attached unused disks

**Symptom**

```text
delete_vm: refusing to destroy VM <N> -- persistent volumes still attached as unused slots: [unusedN=<volid>] (call detach_disk first or verify pve.disk_storage configuration; if detach_disk succeeds and the slot stays, do not remove the slot or destroy the VM by hand, because PVE then deletes a volume named for the VM; see "delete_vm refuses to destroy VM with attached unused disks" in docs/troubleshooting.md of bosh-proxmox-cpi-release)
```

**Diagnosis**

The VM's config still has an `unusedN` entry that names a live volume on the disk storage. PVE leaves a volume there whenever a disk slot is deleted and nothing removes the entry afterwards. Most of the time the Director's view of the disk has drifted from PVE, and a detach puts it right.

Since this release, `delete_vm` checks the parkers before it refuses. When a parker's record names the volume as a transfer from this VM that hasn't landed, `delete_vm` finishes the move to that parker through the same resume `detach_disk` runs, and then it destroys the VM. So this refusal now means that no record could finish the move. Either no parker holds a record that names the volume, or a record does and `delete_vm` left it alone, because its parker is on another node, it belongs to a journal-managed disk, more than one record names the volume, the record's disk CID doesn't decode or carries another stable ID, or the disk the record names resolves to some other transfer. In each of the cases with a record, the CPI log carries a `delete_vm:` warning that names the unused entry and the reason. Three other outcomes replace this refusal with a different error. When the resume itself can't prove the volume is the disk, `delete_vm` fails with the resume's own refusal, and that refusal names its own section of this guide. When resolving the disk fails, or a parker can't be read, `delete_vm` returns that error, retriable unless PVE gave a verdict, and nothing is destroyed or moved. When PVE refuses the move because a snapshot of the VM still references the volume, `delete_vm` fails permanently, destroys nothing, and tells us what to delete. When it can list the VM's snapshots, the error names them. When the listing fails, the error asks us to delete the VM's snapshot that references the volume, without a name, and `qm listsnapshot <N>` shows the candidates. When the VM lists no snapshot, the error says so and asks us to check the VM's configuration for another reference to the volume. The fourth text, in which the CPI finds the snapshot itself and declines the park, never comes from `delete_vm`, because this refusal starts from an unused entry the VM still holds, and the CPI declines a park only after the VM has let go of the volume. Once the snapshots are gone, the next `delete_vm` finishes the move. See [A snapshot blocks a disk's deferred park](#a-snapshot-blocks-a-disks-deferred-park) for the other calls that meet the same snapshot.

One case needs more care. A persistent disk with a stable ID moves to a parker in three steps, both when `detach_disk` parks it and when `delete_vm` preserves a disk that is still attached. The CPI writes a record of the transfer on the parker, deletes the disk's slot on the VM, and then moves the volume. If the move fails, the volume sits on the VM's unused entry, and an unused entry carries no serial, so the parker's record is the only link from the disk's CID to the volume. PVE keeps that unused entry only for a volume the VM owns, which is one whose name carries the VM's VMID. A volume named for any other VMID loses its last reference when the slot is deleted, so it never reaches the VM's unused entry, and since this release the CPI attaches it to the parker by config edit in place of the move. From 0.5.1 through 0.8.0 the next write to that parker removed the record once it was an hour old. After that, `detach_disk` can report success while the volume stays on the VM. Since this release the record stays for as long as the VM still names the volume, and a retried `detach_disk` finishes the move.

To tell the cases apart, read the VM's config:

```bash
qm config <N>
pve-ops decode <cid>
```

The VM's description carries a `bosh_attached_disks` entry for each disk the CPI attached. When an entry is keyed by a `bpd-` serial that no active slot of the VM carries, the unused entry is that disk's volume. `pve-ops decode` on the entry's CID prints the serial as `stable_id` and the name the volume was created with as `disk_volume`. If the unused entry still has that name, it is the same disk.

**Fix**

Never remove the unused entry, unlink it, or destroy the VM by hand while it is there. When the volume's name carries the VM's VMID, PVE deletes the volume in each of those cases.

On this release, we start by retrying the failed task or rerunning the deploy. The parker keeps its record of the transfer while the VM still names the volume, so the retried `detach_disk` or `delete_vm` usually finishes the move on its own and the unused entry goes away. That includes a Director upgrade through `create-env`, which can't issue a `detach_disk` but does retry the `delete_vm`, so rerunning `create-env` finishes the move. When the unused entry still carries the name the volume was created with, the retried `detach_disk` also finds it without the record and moves it. We go further only when the retry leaves the unused entry there, which happens when the record is gone, most often because an earlier release removed it or the parker was deleted.

Before we touch anything, all four of these checks have to pass. If any one of them fails, or if more than one disk could be the candidate, we stop and leave the VM, its unused entry, and every parker exactly as they are.

1. The retried `detach_disk` succeeded, or the retried `delete_vm` refused again with this message, and the unused entry is still on the VM.

2. Nothing else in the cluster holds the disk's serial. We search every guest config on any node, because `/etc/pve` carries the whole cluster:

   ```bash
   grep -n '<bpd-serial>' /etc/pve/nodes/*/qemu-server/*.conf
   ```

   Every line it prints must come from `<N>.conf`, the VM we are recovering, and the text after the file name and line number must start with `#`, which is how PVE stores the description. A line from any other VM means another guest or a parker still names the disk, and a line that doesn't start with `#` means a drive of that VM still carries the serial. Either one fails the check.

3. The VM has exactly one candidate. Its description's `bosh_attached_disks` names exactly one `bpd-` serial that none of its active slots carries, and its config has exactly one unused entry on the disk storage. When the volume still has its birth name, the unused entry must name exactly the `volid` that `pve-ops decode <cid>` prints for that serial's CID. PVE leaves a birth-named volume on an unused entry only when the birth name carries this VM's own VMID. That happens only when the VM band was moved over VMIDs that still name disks, so the case is rare.

4. When the volume was renamed for the VM, which is when its name carries the VM's VMID, its size must match the disk the Director knows. `pvesm list <storage> --vmid <N>` prints the volume's size in bytes. The Director's size comes from the instance group's `persistent_disk` in `bosh -d <deployment> manifest`, or from its `persistent_disk_type` and that type's `disk_size` in `bosh cloud-config`. The CPI rounds that size up to whole GiB when it creates the disk, and a later resize changes it, so we compare against the size the disk has now.

When all four checks pass, we put the volume back on a free bus slot with its serial, then let BOSH detach it again:

```bash
qm set <N> --scsi<free-slot> <volid>,serial=<bpd-serial>
```

PVE drops the unused entry when it sees the same volume attached again, and it frees nothing. If the VM is running and disk hotplug is off, the change waits as pending until the VM restarts. Then we retry the failed task or rerun the deploy. `detach_disk` finds the disk by its serial and parks it the usual way, and `delete_vm` can go ahead after that. When the task is a `delete_vm`, as it is during a `create-env` upgrade, the retried `delete_vm` finds the disk on its slot and moves it to a parker itself before it destroys the VM.

A journal-managed disk whose volume name carries the VM's own VMID also leaves its record in `reconciliation_required` after the failed move, at a planned `lifecycle_detach_disk_Nodes_CreateQemuMoveDisk` step, and every call on the disk refuses on that step until the CPI settles it. A managed volume's usual name carries a VMID from the disk band, and no guest runs under that VMID, so its transfer leaves no unused entry. Since this release, such a volume parks by config edit instead. `storage-journal audit --summary` shows the allocation, its `planned step:` line, and the volume it still holds on the VM.

The CPI settles that step as a move that never started, in whichever call touches the record next. That can be a rerun `detach_disk` or `attach_disk`, a `delete_disk`, `resize_disk`, or `snapshot_disk`, the disk attach in `create_vm`, the disk preservation in `delete_vm`, or `storage-journal adopt`, `cleanup`, or `finalize-cleanup`. It first waits 10 minutes from the record's last save, which gives a move task that PVE did fork the time to show up in the node's task list or to finish. A call inside that wait refuses with `is planned; its move could not be settled as never started because its quiet period ends at <time>`, where the time is in UTC, and a rerun after that time goes ahead. When a lock step settles during the wait, its save restarts the wait, but only once. After the wait, the CPI lists the active move tasks on the step's node and on the node the VM runs on now, and only then does it read the VM and the volume. The step settles only when no move task for the VM is still active, the VM still names the volume under its old name with no pending delete or replacement, the volume there is still this disk, the volume still exists on the node, no other guest carries the disk's serial, and no parker names the volume. Otherwise the call refuses, names the check that failed after `because`, and changes nothing on PVE or in the journal.

The old name alone doesn't show that the volume is still this disk, because PVE gives a freed name to the next volume it renames onto the same VM. So when a bus slot names the volume, the CPI requires the disk's serial on that slot and refuses when the slot carries another disk's serial or none. An unused entry carries no serial, so for a volume there the CPI reads the parker instead. A parker has to keep its record of the disk's transfer from the VM under the old name, or the call refuses with `no parker keeps the record of the disk's transfer from VM <vmid>`. When we see that refusal, nothing left on PVE shows which disk the volume holds. So we first run the landing check that follows this paragraph, and only when it passes do we follow the recovery below, which checks the volume and puts it back on a bus slot of the VM with the disk's serial, and then we rerun. Only one parker may keep a record of the disk, so that the record proving the transfer and the landing the CPI checks come from the same parker. When two parkers keep one, the call refuses with `parkers <a> and <b> each keep a record of the disk's transfer`, or, when no slot carries the disk's serial, with the refusal that [A disk's serial or transfer record is on more than one guest](#a-disks-serial-or-transfer-record-is-on-more-than-one-guest) describes. The parker that keeps the record must also hold no volume named for it with no serial on any of its disk keys, because that's what a move that landed after its answer was lost leaves behind, on the recorded slot or on a fallback slot. When one does, the call refuses and names the key. Another disk's landing on that parker refuses the same way, since nothing on the parker tells the two apart. When the volume is another disk's landing, that disk's next call claims it, and our call goes ahead once no such volume remains there. We can tell the volume is this disk's own when its size matches the disk and the parker's description still names the disk's serial. In that case the move did happen after all, and a rerun won't clear it, so the step needs the investigation that [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority) describes. PVE shows another user's tasks only to a token that has `Sys.Audit` on the node, so a token without it refuses with `listing move tasks on node <node> needs Sys.Audit on /nodes/<node>`, and we grant that privilege before we rerun.

The landing check comes before any of checks 2 through 4 and before the `qm set` reattach. A move that landed after its answer was lost leaves the disk's data on a parker, under a name for that parker and with no serial, and checks 2 through 4 can't see it. Check 2 looks for the disk's serial, which the landing doesn't carry, check 3 counts candidates only on the VM, and check 4 passes for any volume of the same size. So we list every disk key on every parker that names a volume for that parker and has no `serial=bpd-` option:

```bash
for conf in $(grep -l '^tags:.*bosh-parker' /etc/pve/nodes/*/qemu-server/*.conf); do
  parker=$(basename "$conf" .conf)
  grep -HnE "^(scsi|virtio|sata|ide|unused)[0-9]+: [^,]*vm-${parker}-disk-[0-9]+" "$conf" | grep -v 'serial=bpd-'
done
```

The check passes only when the loop prints nothing. When it prints a line, we stop and leave the VM, its unused entry, and every parker exactly as they are, because the volume on the unused entry may not be this disk. It may be another volume that took the disk's old name after the move landed, and if we reattached it under this disk's serial, the settlement would treat that volume as ours. When the volume the loop names is this disk's own, the step needs the investigation described above. When it belongs to another disk, we wait for that disk's next call to claim it, and then we run the check again.

The settlement only reads, so it can't rule out one case. A move task whose entry in the task list was never written, and whose rename then hung for more than 10 minutes, would pass every check. That takes two separate PVE failures, and it would leave the volume stranded under another VM's name rather than lost.

So on this release, we rerun the deploy once the quiet period has passed. When the parker still has its record of the transfer, which this release keeps while the VM names the volume, the rerun's `detach_disk` settles the step and finishes the move. When an earlier release already removed that record, `detach_disk` can't find the disk under any name and refuses with `terminal managed disk cannot be mutated` before the settlement runs. In that case we run the landing check above first. When it passes, we put the volume back using checks 2 through 4 and the `qm set` command that follows them, and then we rerun. The reattached slot on the VM is the one holder of the serial that the settlement accepts, so the rerun's `detach_disk` settles the step and parks the disk. A `delete_disk` that arrives before the reattach refuses on the step with `no parker keeps the record of the disk's transfer from VM <vmid>`, because nothing else shows that the volume on the unused entry is still this disk, and it deletes nothing.

For ordinary drift, run `bosh -d <deployment> cloud-check` to reconcile state. The Director offers to detach the disks and clean up the record. If the deployment can't be recovered, detach the disks with `bosh -d <deployment> detach-disk` before deleting the VM. See the [Operations Runbook](operations.md) for recovery procedures.

<a id="a-disk-call-refuses-while-a-move-to-a-parker-is-unsettled"></a>

### A disk call refuses while a move of the disk is unsettled

**Symptom**

```text
managed disk ownership provenance references a missing volume; audit required, because move step attempt-<n>-step-<m> of the disk's record isn't settled; see "A disk call refuses while a move of the disk is unsettled" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

The 0.9.0 release printed this entry's earlier title, "A disk call refuses while a move to a parker is unsettled", so a refusal from that release points here under that title.

Every call that resolves the journal-managed disk refuses this way, and the refusal is permanent, so the Director doesn't retry it. The call writes nothing to PVE or to the journal before it refuses. `has_disk` is the exception while something still carries the disk. When no other call holds the disk's record and the parker's transfer record still carries the disk, `has_disk` answers true, because the disk's data still exists, and a false answer could lead `bosh cloud-check` to forget the disk. It logs a warning that names the unsettled step. The other disk calls keep refusing until we settle that step.

`has_disk` refuses this way too when nothing carries the disk. That happens when no other call holds the disk's record, no VM or parker carries the disk, the name the record last gave the disk is gone from storage, and a move that set out from that name isn't settled. The record doesn't say where that move landed, so `has_disk` can't show the disk is missing, and a `false` answer could lead `bosh cloud-check` to forget a disk whose data still exists. In this case no parker keeps a record of the transfer, so we don't look for one. We start at step 1 of the fix below, because the audit's `planned step:` line still names the move. We then look for the landed volume on the guest the move was headed for. For a move onto a parker, that's the landing check in step 2. For an attach, it's the instance's VM, where the landed volume is named for that VM and its drive line carries no serial. We settle the step through the same investigation as the rest of this entry, and we don't add the serial or the disk's notes by hand.

This refusal can also come from a call that overlapped another call's move of the same disk while that move was still in progress. In that case nothing is wrong with the disk. Once the other call finishes, its move step is settled, and rerunning the refused call clears the refusal with no change from us. `has_disk` doesn't need that rerun. When its first look finds another call partway through the disk, it waits for that call to let go of the disk's record and then looks again before it answers. It does the same before it reports a journal-managed disk missing, because a disk on its way between two guests can escape every read of the first look. The wait stops 10 seconds before the request's deadline, which leaves that time for the second look, or after 120 seconds when the request has none. If the other call still holds the record by then, or the request ends first, `has_disk` fails with a retriable error that names the other call's operation, and we rerun the cloud check once that operation completes. When `has_disk` can't read the journal, it fails with a retriable error rather than report the disk missing. So before we look at anything else, we check whether another Director task on this disk was running when the refusal came, and if so, we let it finish and rerun. We go on to the diagnosis below only when the refusal comes back on a rerun with nothing else running on the disk.

**Diagnosis**

A move of the disk onto a parker sent its request, and the CPI never got PVE's answer, so the journal keeps that move step planned and the record sits in `reconciliation_required`. The parker still keeps its record of the transfer under the volume's old name, and that name is gone. The usual cause is that the move landed after its answer was lost, which leaves the disk's data on the parker under a name for that parker and with no serial. No step of the record names that landed volume, so the CPI can't finish the transfer, and it refuses before it writes anything. The settlement described in [delete_vm refuses to destroy VM with attached unused disks](#delete_vm-refuses-to-destroy-vm-with-attached-unused-disks) settles only a move that never started, so a rerun doesn't clear this state.

**Fix**

We start with checks that only read, and we change nothing on PVE or in the journal while we work out where the volume is.

1. We run `sudo -u vcap /var/vcap/packages/pve_cpi/bin/cpi storage-journal audit --summary --config /var/vcap/jobs/pve_cpi/config/cpi.json` on the Director and find the disk's allocation. Its `planned step:` line names the move step from the refusal.

2. We run the landing check from [delete_vm refuses to destroy VM with attached unused disks](#delete_vm-refuses-to-destroy-vm-with-attached-unused-disks) on a PVE node. It lists every disk key on a parker that names a volume for that parker and carries no serial.

3. For each line it prints, we read the parker's config with `pvesh get /nodes/<node>/qemu/<parker>/config` and the volume with `pvesh get /nodes/<node>/storage/<storage>/content/<volid>`. The volume is this disk's own when its size matches the disk and the parker's description still names the disk's serial `bpd-<id>`.

When the volume is this disk's own, the move did happen, and the step needs the investigation that [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority) describes. We don't add the serial to the parker's slot by hand. The CPI would then find the disk by its serial, but because no step names the landed volume, every call would refuse it with `managed disk physical backing or volume conflicts with journal; audit required` instead.

When the check prints nothing, or the volume it names belongs to another disk, we leave every parker as it is and follow the same investigation, because the journal can't say where this disk's data went.

**An attach that stopped the same way**

The same state can come from `attach_disk`. When the CPI recorded the task of the move that brings the disk from its parker onto the instance's VM, and then stopped before it settled that move step, the VM carries the disk's serial on a volume that no step of the record names. Every disk call then refuses with this error.

```text
managed disk physical backing or volume conflicts with journal; audit required
```

`has_disk` answers true for this disk as well and logs a warning that names the step, but only when no other call holds the disk's record, the unsettled move's task names that VM as the move's target, and the move is on the same storage backing as the VM's volume. A move whose task is missing from the record, or names another VM, explains nothing, so `has_disk` keeps the refusal too, because the volume may be another disk's. We settle the step through the same investigation in [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority), and we don't edit the VM's config or description by hand while we do.

### delete_disk refuses a disk stranded on an unused entry

**Symptom**

```text
delete_disk: refusing to delete disk <cid>, because VM <N> on node <node> still names its volume <volid> as unusedN, and no other configuration does. Removing that entry by hand makes PVE free the volume. Nothing was deleted; see "delete_disk refuses a disk stranded on an unused entry" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

Other calls refuse the same disk with the same pointer. `detach_disk` from a VM other than `<N>`, `attach_disk` on a journal-managed disk, `resize_disk`, and `snapshot_disk` each name the unused entry the same way. When more than one unused entry names the volume, or the only one sits on a VM in the parker band, every call refuses, because those entries can't be tied to one guest.

These refusals need VM `<N>`'s description to still hold the disk's attached-disk note under its stable ID, and `attach_disk` is what writes that note. When the note is gone, nothing proves that the unused entry holds this disk rather than another volume that took its old name. Every call then refuses with the error in [Another entry names a disk's birth volume](#another-entry-names-a-disks-birth-volume), and that section replaces this one for the disk, so the Fix below doesn't apply to it. That includes `delete_disk` on a journal-managed disk whose record already says it was deleted. That call used to refuse with `terminal managed disk still has ownership provenance`, and it now checks for the note before it reads the record.

**Diagnosis**

The disk's move to a parker stopped after the CPI deleted its slot on VM `<N>`, and the parker's record of the transfer was lost afterwards, which releases up to 0.8.0 did once the record was an hour old. The volume's name carries VM `<N>`'s own VMID. That happens when the VM band was moved over VMIDs that still name disks, and PVE then kept the volume on an unused entry instead of freeing it. No slot carries the disk's serial, and the Director treats the disk as orphaned, so it sends `delete_disk` and has no detach to send. A park that a snapshot defers leaves the disk in the same state, and when `detach_disk` reports such a park as a success, it still removes the disk's attached-disk note from VM `<N>`. Since 0.8.1, the parker keeps that record while VM `<N>` still holds the volume, so the disk resumes from it. A park like that can't move the volume while any snapshot of VM `<N>` names it, because PVE refuses the move for every such snapshot. `qm delsnapshot` can't be undone, and it removes VM `<N>`'s rollback point for all of its disks and its saved RAM state, so deleting a snapshot is the deployment owner's decision. A disk that lost both its record and its note gets the error in the next section instead of this one, and a release up to 0.8.0 could leave a disk in that state.

**Fix**

As in the section above, never destroy VM `<N>` by hand while the entry is there. There are two ways out, and the one we take depends on whether we want to keep the disk.

To keep the disk, we attach it to an instance with `bosh -d <deployment> attach-disk <instance-group>/<id> <cid>`. The attach moves the volume off VM `<N>`'s unused entry onto a parker first and then attaches it to the instance, so it ends up with one reference. That works for a disk without an allocation journal. A journal-managed disk refuses the attach for now, so we leave it exactly as it is and run `storage-journal audit --summary` to see its allocation.

To delete the disk, we run checks 2 through 4 from the section above against VM `<N>`, with the CID from the refusal. This is the one case where removing the unused entry is right, because removing it frees the volume, and freeing the volume is the delete the Director asked for. If any of those checks fails, we stop and leave the VM and its entry as they are. Only when all of them pass do we remove the entry:

```bash
qm set <N> --delete unusedN
```

Then we delete that one orphan with `bosh -d <deployment> delete-disk <cid>`. We don't use `bosh clean-up --all` here, because it deletes every orphaned disk on the Director. The `delete_disk` that `delete-disk` sends finds that the volume is gone and finishes.

### A snapshot blocks a disk's deferred park

**Symptom**

```text
attach_disk: can't finish the deferred park of disk <cid> from VM <vm-cid> -- PVE won't move unused entry unusedN=<volid> to its parker while the VM's snapshot(s) [<names>] reference it, so nothing was moved. Delete snapshot(s) [<names>], then retry attach_disk
```

`delete_disk` fails the same way and says that nothing was moved or deleted. `delete_vm` fails the same way when it finishes a journal-managed disk's transfer off a journal-managed VM, and it says that nothing was moved or destroyed and keeps the VM. The disk attach inside `create_vm` starts with `create_vm.attach_disk` for a journal-managed disk, with `create_vm.attach_existing` for a disk without a journal record under a journal-managed VM, and with `create_vm` for a disk without a journal record when the VM isn't journal-managed either, and each of them asks us to retry `create_vm`. The error is permanent, so the Director doesn't retry it, and `create_vm` makes no fallback attempt on another placement, because the snapshot stays on the VM that holds the disk wherever the new VM goes. Three variants of the text tell us more.

- When the VM lists no snapshot, the error reads `PVE reports unused entry unusedN=<volid> in use by a snapshot and won't move it to its parker, but the VM lists no snapshot` and asks us to check the VM's configuration for another reference to the volume.

- When the CPI finds the snapshot itself, the error reads `the CPI found that the VM's snapshot <name> names volume <volid> and declined to park it before sending PVE anything`. PVE never saw a move in that case.

- When the call first applied a pending delete of the disk's slot, the error adds `The resume applied the pending delete of slot <slot> first, and the volume stayed on the unused entry that delete left.`

**Diagnosis**

An earlier `detach_disk` took the disk off the bus, but PVE refused to move its volume onto a parker because a snapshot of the VM still names the volume. The detach succeeded and left the volume on the VM's `unusedN` entry, and the parker keeps a record of the transfer. Every call that needs the disk on a parker resumes that transfer first and meets the same refusal until the snapshot is gone. The disk is safe where it is. The volume stays on the unused entry, the parker's record still ties it to the disk's CID, and when PVE refused the move, a journal-managed disk's allocation goes back as `ready_to_return`. In the variant where the CPI declined the park, the VM holds no entry for the volume, and the parker's record alone ties the volume to the disk. Nothing reads the VMs back after a park the CPI declined, so a journal-managed disk's allocation lands in `reconciliation_required` instead, and it stays there through each refused call. The next call after the snapshot is gone finishes the park and returns the allocation as `ready_to_return`.

**Fix**

We delete the snapshots that the error names, and then we run the call again. In the commands below, `<N>` is the VMID that the error names as `<vm-cid>`.

```bash
qm listsnapshot <N>
qm delsnapshot <N> <name>
```

The next call finishes the park and then does its own work. When the VM lists no snapshot, we read `qm config <N>` for another entry that names the volume, and we read the config of each snapshot that `qm listsnapshot <N>` shows. We never remove the `unusedN` entry by hand, because PVE then frees a volume named for the VM, and that volume is our disk.

### Another entry names a disk's birth volume

**Symptom**

```text
<op>: resolve disk identity for <cid>: ResolveDiskIdentity: refusing to resolve the disk by its birth volume: no slot carries the disk's serial bpd-<id>, but slot scsiN of VM <N> on node <node> with no serial names its birth volume <volid>, so we can't tell whether that volume is still the disk. Nothing acts on the volume until an operator confirms whose it is; see "Another entry names a disk's birth volume" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

The entry can also read `with serial bpd-<other>`, or `unused entry unusedN of VM <N> on node <node>, whose description holds no note for the disk`, and one refusal can list more than one entry. `attach_disk`, `detach_disk`, `resize_disk`, `update_disk`, `snapshot_disk`, `set_disk_metadata`, `delete_disk`, and the attach inside `create_vm` all refuse this way, and the refusal is permanent, so the Director doesn't retry it. `has_disk` answers false for the same disk.

**Diagnosis**

A disk with a stable ID keeps the name its volume had at `create_disk` in its CID, but a move to a parker or another VM renames the volume, so that birth name can later go to another volume. A legacy `create_disk` that reuses a freed VMID is the likeliest way that happens. The CPI finds such a disk by the `serial=bpd-<id>` on its drive entry, or by its parker's transfer record. While a parker keeps the disk's transfer record, the CPI resumes that transfer instead of refusing, even when the move landed the volume under its birth name before the serial was written. In this state, no slot carries the serial, and no parker keeps the disk's transfer record. The entry the refusal names holds the birth name under another serial or none, so we can't tell whether that volume is our disk or another one.

Earlier releases took the entry as our disk, so they could grow, snapshot, move, or hand out another disk's volume. An `unusedN` entry carries no serial, so the CPI takes it as our disk only when that VM's description still holds the disk's attached-disk note under its stable ID, and `attach_disk` is what writes that note. An operator who removed a disk's serial by hand, or cleared a VM's description, leaves the same state. This refusal comes before the refusals in the section titled [delete_disk refuses a disk stranded on an unused entry](#delete_disk-refuses-a-disk-stranded-on-an-unused-entry), so a disk stranded on a VM whose note is gone gets this error, and so does a journal-managed disk whose journal record already says it was deleted.

Earlier releases also left disks in this state themselves. When a snapshot blocks a park, `detach_disk` still removes the disk's note from the VM and reports success, and releases up to 0.8.0 then dropped the parker's record once it was an hour old, so the volume sat on an `unusedN` entry with neither. That's the likeliest way to reach this error from an `unusedN` entry. Since 0.8.1, the parker keeps its transfer record while the VM still holds the volume, so the disk resumes from that record. A resume like that can't move the volume while any snapshot of the VM names it, but a disk in this state has no record to resume from, so nothing in this section needs a snapshot deleted. Deleting one is the deployment owner's decision, because `qm delsnapshot` can't be undone and removes the VM's rollback point for all of its disks and its saved RAM state.

**Fix**

We worked this procedure out from the code and haven't run it against a lab, so we read each command's output before we take the next step.

We never delete the volume, remove its entry by hand, or destroy VM `<N>` while we work through this, because the volume may belong to another disk. We also never attach the volume to a slot, snapshot it, or run `qm rescan`, because each of those changes the state we're trying to keep. Nothing that PVE or the CPI records can prove which disk the volume is. PVE hands a freed name to the next volume it creates or moves onto the same VM. A volume can therefore carry our disk's old name, sit where our disk sat, and match its size and format, and still be another disk. So this recovery restores no note and puts no serial back on any slot. The only change it makes to any VM's configuration or to any volume's name is to move the entry, with its data untouched, onto an unused entry of a quarantine VM, and it makes that move only after every check below passes. Activating a volume for the copy changes only its activation state. After that, we release the disk's record from the Director, and the instance gets a new, empty disk.

**Keep the Director away from the disk**

Before anyone runs cck's "Delete disk reference" on this disk, we ignore the instance that owns it, because that resolution fails on this disk and leaves its record inactive, as the release step below explains. While its record is active, `bosh -d <deployment> instances --details` lists `<cid>` under that instance. Once the record is inactive, that list leaves it out, but `bosh -d <deployment> cloud-check --report` still names the instance on the disk's line. That holds only until we ignore the instance, because the report skips ignored instances.

```bash
bosh -d <deployment> ignore <instance-group>/<id>
```

While the flag is set, every deploy skips the instance and warns that it did, and cck and the resurrector leave its VM and its disks alone. The Director also refuses `bosh delete-deployment` for the deployment and any manifest that removes the instance group. It refuses `bosh start`, `stop`, `restart`, and `recreate` aimed at the instance, and it refuses `bosh attach-disk` to it. When an earlier cck run already left the record inactive, the flag also stops deploys from failing on it, because the Director no longer updates the instance.

**Gather what we can and copy the data out**

We gather what we can, using reads alone. None of it shows that a volume is our disk, because a name match proves nothing about which disk a volume is. We keep what we find for the deployment owner, who decides what happens to the volume later.

1. We search the CPI's output, which the Director keeps with each task, for the disk's CID `<cid>` from the refusal. Disk calls record the CID as `disk_cid`, and a line that records a move gives the name the volume moved to as `volid_after`. From a workstation that is logged in to the Director, we print each recent task's CPI output and search it for the CID. The loop makes one Director request for each of up to 1,000 tasks, and it changes nothing:

   ```bash
   for id in $(bosh tasks --recent=1000 --all --json | jq -r '.Tables[0].Rows[].id'); do bosh task "$id" --cpi 2>/dev/null | grep -F '<cid>' | sed "s/^/task $id: /"; done
   ```

   The search can miss lines. The Director prunes old tasks, a `pve.log_level` of `warn` or `error` drops the lines that record moves, and a CPI that `bosh create-env` or another Director launches writes its logs somewhere else. A name the search finds is only a candidate, because another volume can have taken that name since.

2. We read the entry on node `<node>` with `qm config <N>`. A serial on it that names another stable ID means another disk last held that slot. An entry without a serial tells us nothing about whose volume it is.

3. On an LVM storage, we read whether the volume is active with `lvs --noheadings -o lv_active <path>`, where `<path>` is what `pvesm path <volid>` prints for it. The command prints `active` for an active volume, and we note the answer, because the copy below can change it.

Then we copy the volume's data out, and we only read the volume. The copy writes a file to other storage, and activating an LVM volume changes its activation state but no data. On the PVE node `<node>` that the refusal names, we read the volume's format from its storage entry and its path from `pvesm`. Here `<storage>` is the part of `<volid>` before the colon. Then we convert the volume into a file outside the storage that holds it:

```bash
pvesh get /nodes/<node>/storage/<storage>/content --output-format json | jq -r '.[] | select(.volid == "<volid>") | .format'
pvesm path <volid>
qemu-img convert -U -f <format> -O qcow2 <path> <destination>
```

On LVM, the path may not exist until we activate the volume with `lvchange -ay <path>`, which changes no data. On Ceph RBD, we export the image with `rbd export <pool>/<image> <destination>` instead, where `<pool>` is the pool that storage `<storage>` uses in `/etc/pve/storage.cfg`, and `<image>` is the volume's name without its `<storage>:` prefix. When the entry is a slot of a running VM, that VM can write while we read, so the copy may not be consistent. When the search in the gather list named a candidate that still exists, we copy it out the same way, because it may hold our data instead. After the copy, when the volume was inactive in the third gather item, we deactivate it again with `lvchange -an <path>`. When it was already active, we leave it as it was.

**Prove that no other CID names the volume**

Next we prove that no disk CID other than `<cid>` names the volume `<volid>`, and that no CID names a volume of the quarantine VM we're about to create. The move gives the volume a new name under the quarantine VM's VMID, so a CID that already names that new name would own our volume after the move. This check is manual, and it's only as complete as the list of Directors and state files we feed it. A CID it misses can still destroy the volume later, because `delete_disk` deletes whatever volume carries the name in its CID, and PVE's content delete doesn't check whether a volume is in use.

We pick the quarantine VM's VMID `<Q>` first. It has to sit outside every VMID band. The bands are configurable, so we read them from every CPI configuration that uses this cluster, on each Director and in each `bosh create-env` CPI configuration, and we don't trust the defaults. That configuration holds the API token, so we read only the band property names below and never print or paste the whole file. On a Director, the rendered file is `/var/vcap/jobs/pve_cpi/config/cpi.json`:

```bash
sudo jq '{vmid_range_start, vmid_range_end, disk_vmid_range_start, disk_vmid_range_end, stemcell_template_vmid_range_start, stemcell_template_vmid_range_end, parked_disk_vmid_range_start, parked_disk_vmid_range_end}' /var/vcap/jobs/pve_cpi/config/cpi.json
```

A property that prints `null` isn't set, and its default applies. The defaults are 100-8999 for VMs, 9000-29999 for disks, 30000-30999 for stemcell templates, and 90000-90999 for parkers. `<Q>` is a free VMID outside all four bands of every one of those configurations. On node `<node>`, `pvesm list <storage> --vmid <Q>` has to print no volumes.

From a workstation with `jq`, we define a function that decodes a disk CID into the volume it names and the stable ID it carries:

```bash
decode_cid() {
  p=$(printf '%s' "${1#pv?-}" | tr '_-' '/+')
  while [ $(( ${#p} % 4 )) -ne 0 ]; do p="$p="; done
  case "$1" in
    pvz-*) printf '%s' "$p" | base64 -d | gunzip ;;
    pvd-*) printf '%s' "$p" | base64 -d ;;
  esac | jq -r '"\(.v) \(.m.id // "-")"'
}
```

Then we log in to each Director that uses this PVE cluster in turn and collect every disk CID it knows. `instances --details` lists only a deployment's active disks, so we add `cloud-check --report`, which also names the inactive and missing disk records of instances that aren't ignored. The report runs a scan task that takes each deployment's lock and records what it finds, and it changes nothing on PVE. We read every error the loop prints, because a Director or deployment we can't read adds nothing to the list and makes the search look clean.

```bash
{
  for d in $(bosh deployments --json | jq -r '.Tables[0].Rows[].name'); do
    bosh -d "$d" instances --details --json
    bosh -d "$d" cloud-check --report --json
  done
  bosh disks --orphaned --json
  bosh disks --dynamic --json
} | grep -oE 'pv[dz]-[A-Za-z0-9_-]+' >> cids.txt
```

We add the CIDs from every `bosh create-env` state file that uses this cluster, and then we decode them all and search the result:

```bash
grep -oE 'pv[dz]-[A-Za-z0-9_-]+' <state-file> >> cids.txt
sort -u cids.txt | while read -r c; do echo "$c $(decode_cid "$c")"; done > decoded.txt
awk 'NF != 3' decoded.txt
grep -F ' <volid> ' decoded.txt
grep -F 'vm-<Q>-' decoded.txt
```

The `awk` check has to print nothing before we trust either search. A CID that fails to decode, for example because it's truncated or `gunzip` is missing, leaves a line that holds only the CID, and neither search can match that line. When `awk` prints anything, we fix the cause and rebuild `decoded.txt` before we go on.

The first search must print no CID other than `<cid>`. When it prints any other CID, the volume may be that disk's live data, and we follow the part below titled When the volume belongs to another disk instead of moving it. The same goes for an entry whose serial, as we read it in the gather list, names another stable ID. When the second search prints anything, we stop, because a CID already names a volume of `<Q>`. We pick another `<Q>` and run both searches again. The second search matches `vm-<Q>-` anywhere in a line, so it also catches the new name on file storage, where `<Q>/` comes first.

The search covers only this CPI's CID envelopes, so a Director that runs another CPI against the cluster is a gap, and the legacy Perl CPI is one example, because it keeps bare volids that the search can't match.

The Director can't show us an ignored instance's inactive disk records. The `instances --details` listing leaves out inactive disks, and `cloud-check --report` skips ignored instances. Our own instance doesn't matter here, because the refusal gives us its CID. On every Director we searched, we list the ignored instances of every deployment, which `instances --details` marks with an `ignore` flag:

```bash
for d in $(bosh deployments --json | jq -r '.Tables[0].Rows[].name'); do
  bosh -d "$d" instances --details --json | jq -r --arg d "$d" '.Tables[0].Rows[] | select(.ignore == "true") | "\($d) \(.instance)"'
done
```

When this prints any instance other than ours, the search has a gap we can't close, so we don't move the entry, and we follow the part titled When the volume belongs to another disk. The one exception is an instance whose owner agrees to unignore it until a fresh `cloud-check --report` has run. After the scan, the owner sets the flag again, and we add that report's CIDs to `cids.txt` and run the searches again.

**Move the entry onto a quarantine VM**

We move the entry only when all of the following hold on node `<node>`:

- The refusal lists exactly one entry. The move renames the volume, so any other entry that names it would then point at nothing.

- The entry is an `unusedN` entry. We never move a slot.

- VM `<N>` is a VM CID that a Director we searched knows, `<N>` sits outside the parker band we read above, and VM `<N>` has no `bosh-parker` tag. We run the first command below on each Director we searched, in turn, and it has to print `<N>` on at least one of them. The second command has to print nothing:

  ```bash
  for d in $(bosh deployments --json | jq -r '.Tables[0].Rows[].name'); do bosh -d "$d" vms --json | jq -r '.Tables[0].Rows[].vm_cid'; done | grep -x '<N>'
  qm config <N> | grep -E '^tags:.*bosh-parker'
  ```

- No snapshot of VM `<N>` names the volume, and no other entry of VM `<N>` does. This command prints every line of VM `<N>`'s configuration that names the volume, together with the section it sits in, and it must print exactly one line, marked `[current]`:

  ```bash
  awk -v v='<volid>' '/^\[/ { s = $0 } { n = split($0, f, /[ ,]/); for (i = 1; i <= n; i++) if (f[i] == v) print (s == "" ? "[current]" : s) " " $0 }' /etc/pve/nodes/<node>/qemu-server/<N>.conf
  ```

A snapshot of VM `<N>` that names the volume stops PVE from moving it, and we never delete a snapshot to make room for the move. `qm delsnapshot` can't be undone, and it removes VM `<N>`'s rollback point for all of its disks and its saved RAM state, so deleting a snapshot is the deployment owner's decision.

We move only an unused entry on a VM that a Director we searched knows, because a slot with no serial proves nothing, and our CID searches can't see a boot disk, a non-BOSH VM's disk, or a stable-ID disk whose serial someone removed. A slot of any kind, and an unused entry on a VM that no Director we searched knows, go to the part titled When the volume belongs to another disk, and we don't move them.

Then we create the quarantine VM on node `<node>`, with no disks and no tags, and move the entry onto it. We never start the quarantine VM, because it exists only to hold the entry. Here `<slot>` is the entry's key from the refusal, such as `unused0`:

```bash
qm create <Q> --name quarantine-<Q> --description 'Holds a stranded volume. Never start or delete this VM.'
qm disk move <N> <slot> --target-vmid <Q> --target-disk unused0
qm config <N>
qm config <Q>
```

After the move, VM `<N>` no longer names the volume, and VM `<Q>` lists it as `unused0` under a new name. On block storage such as LVM or Ceph RBD, the name after the colon starts with `vm-<Q>-`, and on file storage such as directory, NFS, or CIFS, it reads `<Q>/vm-<Q>-disk-<n>.<format>`, such as `.qcow2`. We record that new name with the copy for the deployment owner.

A refusal before the move changes nothing, and we stop. Any other failure can leave the volume renamed while VM `<N>` still names its old name, or while neither VM names it, because PVE renames the volume before it updates either configuration. In that case we read and keep the output of these commands, and then we stop. We don't retry the move, and we don't release the record:

```bash
qm config <N>
qm config <Q>
pvesm list <storage> --vmid <Q>
```

When any check in this section fails, we don't move the entry. We leave the volume and its entry exactly as they are and keep the instance ignored, and removing them later is a separate decision for the deployment owner. When the volume sits on an unused entry of VM `<N>`, `delete_vm` on that VM refuses permanently for as long as the volume stays there. So every recreate and stemcell upgrade of the instance on VM `<N>` fails until the volume leaves VM `<N>`. Once the check that failed passes, for example after the deployment owner deletes a snapshot, we come back to this section. Instead of waiting, we can release the record without the move, as the part titled When the volume belongs to another disk describes, and accept the failing cleanup that part explains.

**Release the record and deploy**

We release the record with `bosh orphan-disk` and never with cck. The cck resolution "Delete disk reference" calls `detach_disk` for the disk, and while the entry names the birth volume, `detach_disk` refuses with the error above. By then the failed run has already marked the disk's record inactive, and it doesn't undo that. The next deploy of the instance creates and attaches a new, empty disk, and then it fails when it calls `detach_disk` on the old disk, and every deploy after that fails on the same call. Even after the move, cck is the wrong tool. For a disk without an allocation journal, its `detach_disk` would park whatever volume carries the birth name by then under our disk's serial, and for a journal-managed disk, its `detach_disk` fails, because the CPI reads the allocation as gone. `bosh orphan-disk` makes no call to the CPI at all. It moves the record to the Director's orphaned disks in one database step, whether the record is active or inactive.

Before we release anything, we check whether the Director holds snapshots of this disk, because releasing the record deletes them:

```bash
bosh -d <deployment> snapshots <instance-group>/<id>
```

When it lists any snapshot, we stop and hand the decision to the deployment owner. The Director moves a disk's snapshots to its orphaned snapshots along with the record, and when it deletes the orphan, it calls the CPI's `delete_snapshot` for each of them before it calls `delete_disk`. This CPI's snapshot CID names a whole-VM PVE snapshot, so the delete removes that VM's rollback point for all of its disks and its saved RAM state, and it can't be undone. A snapshot delete that fails also keeps the orphan and skips `delete_disk`.

When it lists no snapshot, we take these four steps in this order:

1. We release the record. `bosh orphan-disk` takes no lock on the deployment, so it would race any task that's working there. We run it only when `bosh -d <deployment> tasks` shows no task running or queued for the deployment, and we start no task there until it finishes:

   ```bash
   bosh -d <deployment> tasks
   bosh -d <deployment> orphan-disk <cid>
   ```

   When an earlier run already orphaned the record, `orphan-disk` warns that the disk doesn't exist and changes nothing.

2. We delete the orphan right away, and we don't wait for the scheduled cleanup. Before we do, we confirm that `pvesm list <storage>`, run on every node that sees the storage, shows no `<volid>`. When one does, we stop there. The move freed the birth name. PVE's `find_free_diskname` hands the lowest free index to the next volume that's created or moved onto that VMID, so the deploy's new disk can take the birth name. Our orphan's `delete_disk` would then meet that disk under the name, and it would refuse or, when the disk is free-floating, delete it in our disk's place.

   ```bash
   pvesm list <storage>
   bosh -d <deployment> delete-disk <cid>
   ```

3. We confirm that `bosh disks --orphaned` no longer lists `<cid>`. When it still does, we stop, read the error of the delete task, and go no further.

   ```bash
   bosh disks --orphaned
   ```

4. Only then do we let the Director manage the instance again and deploy it:

   ```bash
   bosh -d <deployment> unignore <instance-group>/<id>
   bosh -d <deployment> deploy <manifest>
   ```

The deploy finds the instance without a persistent disk, so it creates a new, empty disk and attaches it, and there's nothing to migrate. Restoring data onto that disk from the copy is the deployment owner's decision.

**What the orphan cleanup does afterwards**

The Director's scheduled orphan cleanup runs every 30 minutes, and by default it calls `delete_disk` for each orphan that's more than five days old. `bosh -d <deployment> delete-disk <cid>` in step 2 sends the same call for this one disk straight away. For a disk without an allocation journal, `delete_disk` finds no volume under the birth name, treats the disk as already deleted, and deletes nothing, and with no snapshots to delete first, the Director drops the orphan. For a journal-managed disk, `delete_disk` settles the journal record and deletes nothing. The exception is a journal that still holds evidence of a change to the disk that never settled, and then `delete_disk` refuses and the orphan stays. Neither answer touches the quarantined volume, because no CID names it.

**When the volume belongs to another disk**

The volume may be live data that isn't our disk's, and we don't move it, when any of these holds. The entry carries another disk's serial, the search finds another CID that names `<volid>`, the entry is a slot, the entry is an unused entry on a VM that no Director we searched knows, or a gap we can't close remains. A move would rename it, and whatever refers to it by its old name would then lose it. We still release our record. We run the snapshot check from the release step first, then `bosh -d <deployment> orphan-disk <cid>` while no task runs on the deployment, and then we unignore the instance and deploy it as step 4 describes, so the instance gets a new disk. We skip steps 2 and 3, because the volume still carries the birth name, and the delete in step 2 would refuse.

Our orphan's `delete_disk` then refuses with the error above every time the cleanup reaches it, so the scheduled cleanup task fails every 30 minutes. It still deletes the other orphans it picks up, because it reports the failure only at the end of its run. The Director at v283.1.11 removes an orphaned disk's row only when that disk's `delete_disk` succeeds or answers that the disk isn't found. `bosh delete-disk` and `bosh clean-up --all` run the same delete and fail the same way. `bosh attach-disk` takes the row out of the orphans only by putting the record back on an instance, which brings the refusal back, and nothing else in the Director removes the row. So the row and the failing task stay until the other disk's volume no longer carries the birth name, for example after that disk is deleted or its own detach parks it under a new name. The next `delete_disk` then finds no volume under the birth name, and the Director drops the row. We tell the other disk's owner about our orphan, because anything that leaves that volume free-floating under the birth name would let our orphan's next `delete_disk` delete it.

**What stays at risk**

The CID checks are manual. A Director or state file we didn't search can still hold a CID that names the quarantined volume, and a `delete_disk` through that CID would destroy it, because PVE's content delete doesn't check whether a volume is in use.

Until our orphan's `delete_disk` has run, a volume that nothing references could take over the birth name. That `delete_disk` would then delete it, because the CPI resolves a free-floating volume under the birth name as the disk's own. This applies only to a disk without a strict parked anchor, which means a disk whose CID promises no parker anchor, a deployment that runs the free strategy, or a deployment that sets `pve.parked_anchor_strict` to false. For any other disk, `delete_disk` refuses when no VM references the volume.

Any `delete_vm` on a VM that holds a legacy slot with no serial, naming a volume of another VMID, detaches that slot and leaves its volume free-floating. When that volume carries a stranded record's birth name, the record's next `delete_disk` deletes it, and if it held another disk's data, that data is lost.

We run `bosh orphan-disk` only while no task works on the deployment, as the release step says.

We checked PVE's own rule in qemu-server 9.2.10. It refuses to move a slot off a running VM and allows an unused entry. This procedure is stricter, because it moves only an unused entry.

For a journal-managed disk, `delete_disk` refuses while the journal holds a change that never settled, so the orphan cleanup can still fail for that reason.

`bosh orphan-disk` sends nothing to the instance's agent, while cck asks the agent to unmount the disk when the agent still lists it, and only then detaches it. We haven't read the agent's side, so we can't say how an agent treats a disk that its settings may still list.

We worked this procedure out from the CPI's code and the BOSH Director's code at v283.1.11, and we have not run it against a lab.

### A disk's serial or transfer record is on more than one guest

**Symptom**

```text
<op>: resolve disk identity for <cid>: ResolveDiskIdentity: refusing to resolve a disk whose serial more than one guest carries: the disk's serial bpd-<id> is on slot scsiN of VM <A> on node <node> with volume <volid-a> and slot scsiM of VM <B> on node <node> with volume <volid-b>, so we can't tell which volume is the disk. A clone or a backup restore copies a drive line with its serial. PVE files a qmrestore task under the copy it created, but it files a qmclone task under the VM it copied, so the VMID a task is filed under doesn't say which guest is the copy. The original is the guest that runs the VM CID `bosh instances --details` lists with the disk, or the guest that holds the volume the CPI's latest log line for the disk gives as volid_after. Nothing acts on the disk until an operator removes serial=bpd-<id> from the copy's drive line; see "A disk's serial or transfer record is on more than one guest" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

A guest in the parker band reads `parker VM <N>`. When no slot carries the serial, the refusal names parkers instead:

```text
<op>: resolve disk identity for <cid>: ResolveDiskIdentity: refusing to resolve a disk that more than one parker records: no slot carries the disk's serial bpd-<id>, but parker VM <P> on node <node> (recorded volume <volid>, source VM "<vm>") and parker VM <Q> on node <node> (recorded volume <volid>, source VM "<vm>") each keep a record of its transfer, so we can't tell which parker received the disk. A clone or a backup restore of a parker copies its records. PVE files a qmrestore task under the copy it created, but it files a qmclone task under the VM it copied, so the VMID a task is filed under doesn't say which guest is the copy. The original is the guest that runs the VM CID `bosh instances --details` lists with the disk, or the guest that holds the volume the CPI's latest log line for the disk gives as volid_after. Nothing acts on the disk until an operator removes the record from every parker but the one that received the disk; see "A disk's serial or transfer record is on more than one guest" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

When one slot carries the serial and a parker keeps a record of the disk's transfer that names another volume, and that volume is still there, the refusal names both:

```text
<op>: resolve disk identity for <cid>: ResolveDiskIdentity: refusing to resolve a disk whose slot and transfer record name different volumes: the disk's serial bpd-<id> is on slot scsiN of VM <A> on node <node> with volume <volid-a>, but parker VM <P> on node <node> keeps a record of the disk's transfer that names volume <volid-p>, and <where that volume still is>, so we can't tell which volume is the disk. A clone or a backup restore taken while the disk was moving to a parker copies its drive line with the serial, so the slot can be the copy's while the disk waits for the parker. PVE files a qmrestore task under the copy it created, but it files a qmclone task under the VM it copied, so the VMID a task is filed under doesn't say which guest is the copy. The original is the guest that runs the VM CID `bosh instances --details` lists with the disk, or the guest that holds the volume the CPI's latest log line for the disk gives as volid_after. Nothing acts on the disk until an operator removes serial=bpd-<id> from the slot's drive line when the slot is the copy's, or removes the record from the parker when the slot holds the disk; see "A disk's serial or transfer record is on more than one guest" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

The part that says where the volume still is takes one of four forms:

- `the parker holds volume <volid> on scsiM with no serial, the slot the record names, which is what a move that landed before its serial write leaves` when the record's own slot on its parker holds such a volume.

- `unusedN of VM <B> on node <node> still names that volume` when a disk key names it.

- `snapshot "<name>" of source VM <vmid> on node <node> names that volume on scsiM` when a snapshot of the VM the transfer came from names it on a drive line with this disk's serial or with none. PVE reuses a freed VMID, so a snapshot line under another disk's serial belongs to a new guest's disk and doesn't count.

- `storage <storage> on node <node> still holds that volume and no guest names it` when only storage shows it. On node-local storage the CPI checks every online cluster member where the storage is enabled, so the node it names can differ from the parker's node. Another disk's key or unfinished record sets aside only the volume on its own guest's node there, because a volume of the same name on another node is a different volume.

The storage form fits two different states. The volume can be an orphan that took the freed name after the disk moved on, or it can be the disk's own volume, which a deferred park released and whose snapshot is gone since. To tell them apart, we compare the volume's size and creation time with those of the volume on the slot that carries the serial, which `pvesh get /nodes/<node>/storage/<storage>/content` lists as `size` and `ctime`, and we look in the CPI's log for the disk's latest `volid_after`. We remove the parker's record only when that log line names the slot's volume, because otherwise the volume storage still holds may be our disk.

When the CPI can't tell whether the volume is still there, the call fails with a retriable error instead. The usual retriable errors begin with one of these lines:

- `ResolveDiskIdentity: can't tell whether volume <volid>, which parker vmid <P>'s record of the disk's transfer names, is still on storage <storage> on node(s) <nodes>` when a storage read failed and no other node shows the volume. When the snapshot read failed too, the error says so.

- `ResolveDiskIdentity: can't tell whether volume <volid>, which parker vmid <P>'s record of the disk's transfer names, is still on node-local storage <storage>, because node(s) <nodes> are offline` when the storage is local to each node and a node where it's enabled is offline, because that node could still hold the volume.

- `ResolveDiskIdentity: storage <storage> on node <node> still holds volume <volid>, which parker vmid <P>'s record of the disk's transfer names, and no guest we could read names it, but node(s) <nodes> are offline` when only storage shows the volume while the cluster reports a node offline.

- `ResolveDiskIdentity: can't tell whether volume <volid>, which parker vmid <P>'s record of the disk's transfer names, is still the disk's on storage <storage>, because another disk's key or unfinished record names it on node(s) <nodes>` when that other disk's claim would set the volume aside but the read of the source VM's snapshots failed, because a snapshot would outrank the claim.

`attach_disk`, `detach_disk`, `resize_disk`, `update_disk`, `snapshot_disk`, `set_disk_metadata`, `delete_disk`, and the attach inside `create_vm` all refuse this way. Each of the three refusals is permanent, so the Director doesn't retry it, and none of these calls changes anything on PVE. A record whose volume is shown by a landing, a key, or a snapshot refuses permanently even while a node is offline, because what the CPI read already shows that the volume is there. The retriable errors above are the usual ones the Director retries. Most of them clear once the reads answer or the offline node is back. A node where the storage can't answer at all keeps the error in place, and the error names that node and the storage. A node with no backing for a storage that's defined for the whole cluster is one example. To get past it, we restrict the storage's `nodes` list to the nodes that have the storage, or we make the comparison described above for the storage form and then remove the parker's record. A node that has left the cluster is never asked, even while the storage's `nodes` list still names it. A storage whose `nodes` list names only nodes that have left the cluster keeps the error in place too, because no node is left to ask, and the error says that the list names no current cluster member, so we correct the list to name a current member and rerun. A snapshot read that keeps failing keeps the error in place as well, and the error names the source VM, so we repair or remove the snapshot on that VM that PVE can't read, and then we rerun. A failed read of the guests that could name the volume is retriable too, and it begins `ResolveDiskIdentity: read the guests that name recorded volume <volid>`. `has_disk` answers true for the same disk, because one of the guests does hold it.

A record whose volume names no storage, such as `vm-<N>-disk-0` with no `<storage>:` in front of it, refuses permanently with a line that begins `ResolveDiskIdentity: refusing to resolve disk bpd-<id>, because parker VM <P> on node <node> keeps a record of its transfer that names volume "<volid>", which names no storage`. A retry can't change that record, so the refusal names the parker and the `bpd-<id>` entry of `bosh_parked_disks` to remove. Once we know the slot that carries the serial holds our disk, we take that entry out of the parker's description, as step 4 below shows, and we rerun.

**Diagnosis**

The CPI finds a disk with a stable ID by the `serial=bpd-<id>` on its drive line, and only one guest should ever carry that serial. A `qm clone` of a VM, or a `qmrestore` of its backup to a new VMID, copies every drive line with its serial onto volumes that belong to the copy. A copy of a parker also copies its description, so the copy keeps the same transfer records as the parker it came from. Up to 0.9.0, the CPI stopped at the first guest it read in the order PVE lists them, so when the copy came first, `attach_disk` moved the copy's volume onto the instance, and `delete_disk` deleted the copy's volume while our disk stayed where it was. The CPI now reads every guest and refuses when two of them carry the serial, when no slot carries it and two parkers each keep a record of its transfer, or when one slot carries it and a parker's record names another volume that is still there.

A guest counts once however it carries the serial. A slot whose change is still pending on a running VM shows the serial in both of PVE's views, and that's still one guest. A move of the disk between two guests never shows the serial on both, because PVE writes the source's config before the target's. The CPI reads the guests one after another without a lock, though, so a move that lands between two of those reads can make it see the disk on both ends. So when the first read finds the disk on two guests, the CPI reads the cluster again, and it refuses only when the second read finds the same. While one slot carries the serial, the CPI also reads the parkers' transfer records, because a clone taken while the disk was moving to a parker leaves the copy's slot as the only one with the serial, and only the record shows that the disk is somewhere else. A record that the slot's own guest keeps doesn't count, because a parker's record still gives the volume's old name until the transfer finishes. A record that names the volume the slot holds doesn't count either, because that's a transfer that hasn't deleted the source slot yet. A record counts only while the volume it names is still there and is still this disk's, and the CPI checks that in a fixed order. First, the record's parker can hold a volume named for it with no serial on the slot the record names, which is how a move leaves the disk before its serial write, as long as no other disk's unfinished record names that slot. Next, a disk key on some guest, other than the slot that carries the serial, can name the volume with this disk's serial or none. Then a snapshot of the VM the transfer came from can name the volume, which is all that a deferred park of a volume that VM doesn't own leaves behind. A snapshot names a volume by the name it had when the snapshot was taken, so nothing another disk holds now overrides it. After those three checks, the CPI sets the volume aside as another disk's when that disk's key names it with that disk's serial, when that disk's landing sits on a parker slot its record names, or when that disk's unfinished transfer record names it, because PVE gives a freed name to the next volume it renames onto the same guest. Another disk's record counts as unfinished only while no guest carries that disk's serial, since a record whose disk already sits on a slot is left over from a finished move and says nothing about who holds the name now. While a node is offline, a guest there could carry that serial, so no record sets the volume aside until the node is back. Last, storage can still hold the volume, and the CPI proves that the same way it proves a volume gone before it resumes a transfer. Shared storage shows every node the same content, so one proof on the parker's node settles it. Node-local storage holds a volume only on the node it was written on, and a parker can be migrated after its transfer, so the CPI proves the volume gone on every online node where that storage is enabled. A record whose volume is gone was left by a finished move that renamed the volume, as an attach leaves one when it can't remove the parker's record, or as a mover leaves one on the parker it took the disk from, so it doesn't block the disk either.

A node the CPI can't reach is left out of the scan, and the guests on it go unseen until it comes back. When a copy sits on that node, the CPI finds only the original, which is the right answer. When our disk's guest sits on that node instead, the CPI finds only the copy, and it attaches, grows, or deletes the copy's volume as though it were our disk, because a disk found on a reachable node settles the answer. The CPI keeps that rule, because refusing every disk call while a node is down would stop every deploy. The check of a parker's record uses the parker configs from the same scan, and its reads of other guests leave out the same offline nodes, so a parker or a guest on such a node doesn't fail a disk found on a reachable node. So when we clone or restore a guest whose drive lines carry a `bpd-` serial, we remove the serial from the copy at once, as step 3 below shows, and we don't wait for a refusal, which can't come while the original's node is offline.

**Fix**

We worked this procedure out from the code and haven't run it against a lab, so we read each command's output before we take the next step.

We don't delete either volume, and we don't destroy either guest, until we know which one is the copy. The copy's volume holds whatever the disk held when the copy was made, so it can look exactly like our disk.

1. We find the task that made the copy. PVE files a clone under the VMID it copied from, and a restore under the VMID it created. For each guest the refusal names, and on that guest's node, we list both kinds of task:

   ```bash
   pvesh get /nodes/<node>/tasks --vmid <N> --typefilter qmclone --limit 50
   pvesh get /nodes/<node>/tasks --vmid <N> --typefilter qmrestore --limit 50
   ```

   A `qmclone` task under `<A>` shows that someone cloned `<A>`, so the other guest is likely the copy, and the next step confirms it. A `qmrestore` task under `<B>` shows that `<B>` came from a backup, so `<B>` is the copy. The VMID a clone is filed under is the original's, so we never take a task's VMID alone as the copy's. PVE prunes old tasks, and a clone runs on the source's node, so we try every node when the first one shows nothing.

2. We check the answer against the Director. `bosh -d <deployment> instances --details` lists the instance that owns `<cid>` with its VM CID, and the guest that runs that VM is the one the Director attached the disk to. We also search the CPI's output for `<cid>`, as the gather list under [Another entry names a disk's birth volume](#another-entry-names-a-disks-birth-volume) shows. A line that records a move gives the name the disk's volume moved to as `volid_after`, and the latest one should match the volume of the guest we take to be the original.

3. When a slot carries the copy, we remove the serial from the copy's drive line and change nothing else. We read the line with `qm config <copy>`, and we set it again without the `serial=bpd-<id>` option:

   ```bash
   qm set <copy> --scsiM '<the same line without serial=bpd-<id>>'
   ```

   On a running guest, PVE keeps that change pending until the guest restarts. The CPI reads the pending value of a slot that keeps its volume, so the refusal clears as soon as `qm set` returns, and we don't need to restart the copy.

4. When two parkers keep a record, we remove the record for `bpd-<id>` from the copy's description. We read the description with `qm config <copy>`, and we set it again with only the `"bpd-<id>": {...}` entry taken out of `bosh_parked_disks`, leaving every other entry as it was:

   ```bash
   qm set <copy> --description '<the same description without the bpd-<id> entry>'
   ```

   When the refusal names one slot and one parker's record, and the slot is the copy's, step 3 is the fix. When the slot holds our disk, the parker's record is the one out of place, so we take the same entry out of the description of the parker the refusal names. When the refusal ends with the storage form, we first make the size, creation time, and `volid_after` comparison that the paragraph under that form describes, and we take the entry out only when the CPI's log names the slot's volume.

5. We rerun the deploy, or the call that failed. Once only one guest carries the serial, only one parker keeps the record, and no record names a volume other than the slot's that is still there, the call goes ahead. The copy's volume stays on the copy, and it's the deployment owner's decision whether to keep it, because the copy may still be in use for whatever it was made for.

### A detach left a disk's notes on the VM it left

**Symptom**

```text
WARN <operation>: couldn't read the VM the disk left to see which of the disk's names another disk holds, so any entries under keys_left_in_place stay in that VM's description, in bosh_attached_disks and bosh_disk_opt_overlays; see "A detach left a disk's notes on the VM it left" in docs/troubleshooting.md of bosh-proxmox-cpi-release  vmid=<N> node=<node> disk_cid=<cid> keys_left_in_place=<volid>,<volid> error=...
```

The operation is `detach_disk`. It is `attach_disk` or `create_vm` when the call first moved a disk off an unused entry of another VM.

**Diagnosis**

The call that moved the disk succeeded, and the disk is off VM `<N>`'s bus. After the move, the CPI reads VM `<N>` to see which of the disk's old names another disk now uses, so it can remove the disk's attached-disk note and drive-option overrides without touching that other disk's. When the read kept failing, the CPI removed the entries under the disk's stable ID, unless another warning says that removal failed. It left any entries under the names in `keys_left_in_place`, because another disk could be using one of those names. Those names are volume names. A later disk that lands on VM `<N>` under one of those names could pick up the drive options stored under that name, such as a cache mode or an I/O limit. Nothing removes these entries on a schedule, so they stay until we remove them, until a later detach or attach rewrites them, or until VM `<N>` is deleted.

**Fix**

We first make sure the entries aren't another disk's. We make these edits only while no BOSH operation is running against VM `<N>`, because the CPI rewrites the same description.

We check the VM's disk keys with `qm pending`, and we don't use `qm config` for this. `qm config` shows pending changes as already applied, so it hides a slot whose delete is still pending, even though the running guest still has that disk plugged in:

```bash
qm pending <N>
```

We look at every `scsiN`, `virtioN`, `sataN`, `ideN`, `efidiskN`, `tpmstateN`, and `unusedN` key. Any of those keys that `qm pending` lists, whether as a current value, a pending value, or a pending delete, belongs to a disk the VM still holds. When one of them names a volume in `keys_left_in_place`, the entries under that name belong to that disk, so we leave them. We remove the entries only under the names that no key mentions.

We then read the description, where the CPI's records sit in the `<!--BOSH:{...}-->` block at the end of the text. `pvesh` gives us the description as plain text:

```bash
pvesh get /nodes/<node>/qemu/<N>/config --output-format json | jq -r .description
```

In the JSON inside that block, we delete each unclaimed name's key from the `bosh_attached_disks` object and from the `bosh_disk_opt_overlays` object, keep everything else as it is, and write the whole description back, including any text above the block:

```bash
qm set <N> --description '<the text above the block>
<!--BOSH:{...the edited JSON...}-->'
```

We then read the description again the same way, to check that the JSON parses and that only those keys are gone.

### A disk detach stays pending on a running VM

**Symptom**

One of these comes from `detach_disk`, or from `attach_disk` when it moves a disk off a legacy `scsi0` slot:

```text
detach_disk: VM <N> on node <node> can't hot-unplug a disk while it runs, because its hotplug setting "<setting>" doesn't include disk. PVE could only record the delete of slot <slot> as pending, so we reverted it, and the disk is still attached. Add disk to the VM's hotplug setting or stop the VM, and then retry
```

```text
detach_disk: the guest on VM <N> (node <node>) still holds the disk on slot <slot>, so PVE could only record its delete as pending. We reverted that pending delete, and the disk is still attached. A retry can succeed once the guest lets go of the disk
```

`delete_vm` reports the same condition as retriable, because the VM it's destroying is on its way to stopped, and the next `delete_vm` finishes the detach. When a retried `detach_disk` or `attach_disk` finds a delete that an earlier attempt or an operator left pending, what it does depends on the VM's state. On a running VM it leaves the delete alone and fails retriably, with a message saying that PVE applies the delete at the VM's next clean stop and the transfer then finishes. On a stopped VM nothing would apply the delete until the VM starts, so the CPI applies it itself and finishes the transfer. Like a start, the CPI's write applies every other change pending on the VM as well.

A slot whose pending value names a different volume from its current drive gets its own retriable message, which says the slot carries a pending change from one volume to another. The CPI changes nothing on such a slot. PVE applies the change at the VM's next clean stop, or at its next start when the VM is already stopped, and the next attempt then goes ahead.

`delete_vm` stops the VM and takes it out of HA before it decides to leave a persistent disk on the VM, whether for a pending change like these, a parker protection write that hasn't settled, or a holder that lacks its provenance entry. After a `bosh delete-deployment --force` or a cloud-check removal of the VM's reference, nothing calls `delete_vm` for that VM again, so the stopped VM stays on its node, and `storage-journal audit --summary` lists its record as observed. Once the cause that the error named is gone, we run a plain `storage-journal cleanup` on the VM's record, which doesn't need the Director, and it parks the disk under its own allocation and removes the VM, as [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority) describes.

**Diagnosis**

On a running VM, PVE removes a disk slot by hot-unplugging it. When the VM's hotplug setting doesn't include disk, PVE can't unplug it, so it records the delete as pending and applies it when the VM stops. When the guest still holds the device, the unplug fails, and the delete is left pending in the same way. In both cases the running guest keeps the disk, while PVE's ordinary config read no longer shows the slot. Releases before 0.9.0 read only that config, so they could take the disk as detached and attach it to a parker while the guest still had it. The CPI now reads PVE's pending view as well, and when one of its own deletes stays pending it reverts that delete and reports it, so the disk stays exactly where the Director thinks it is.

**Fix**

For the hotplug message, we add `disk` to the hotplug setting the VM is created with, which is `pve.hotplug` or the VM type's `cloud_properties.hotplug`, and recreate the VM. Alternatively, we stop the VM and retry the operation, because PVE applies the delete at once on a stopped VM. For the busy message, the guest is still using the disk, usually because a filesystem on it is mounted. The Director retries on its own, and the detach finishes once the guest lets go.

### delete_disk refuses a disk whose slot delete is pending

**Symptom**

One of these:

```text
delete_disk: refusing to delete disk <cid>, because VM <N> on node <node> still names it on slot <slot>, and PVE has only recorded that slot's delete as pending. Stop the VM if it's running, or start it if it's already stopped, which applies the change before the guest boots, and then rerun the clean-up. Nothing was deleted; see "delete_disk refuses a disk whose slot delete is pending" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

```text
delete_disk: refusing to delete disk <cid>, because VM <N> on node <node> still names it on slot <slot>, and the slot carries a pending change to another volume. Stop the VM if it's running, or start it if it's already stopped, which applies the change before the guest boots, and then rerun the clean-up. Nothing was deleted; see "delete_disk refuses a disk whose slot delete is pending" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

**Diagnosis**

VM `<N>`'s current config still names the disk on slot `<slot>`, while a change pending on that slot hides it from PVE's ordinary config read. In the first message the change is a pending delete of the slot. In the second it's a pending value that puts another volume on the slot. A release before 0.9.0 could leave that behind by attaching a disk onto a slot whose delete was pending. The section above explains how a delete stays pending. A release before 0.9.0 could also leave a pending delete behind, because it took one as a finished detach, and so can a crash or an operator's `qm set --delete` on a running VM. When a crash or a kill stops the VM, the change stays pending, because only a clean stop or a start applies it. The Director believes the disk is detached, treats it as orphaned, and sends `delete_disk`. PVE deletes a volume without checking whether a guest uses it, so the CPI refuses rather than pull the volume out from under the guest. The refusal isn't retriable, because nothing `delete_disk` does applies the change.

**Fix**

We let the pending change apply. When VM `<N>` is running, we stop it at a convenient time, for example with `bosh -d <deployment> stop <instance-group>/<id>`. PVE applies the change when the VM stops, and then we start the instance again. When the VM is already stopped, we start it, for example with `bosh -d <deployment> start <instance-group>/<id>`. PVE applies the change before the guest boots, and there's no need to stop the VM again afterwards unless we want it stopped. Either way the disk leaves the VM. Then we rerun the delete, for example with `bosh -d <deployment> delete-disk <cid>`, and the next `delete_disk` deletes the disk.

We don't revert the pending delete, even though `detach_disk` reverts its own pending deletes. A revert puts the disk back on the VM, while the Director still wants it gone. The next `delete_disk` would then find an ordinary holder, which only the optional lock guard protects, and it would delete the volume from under the running VM. `detach_disk` reverts for the opposite reason, because there the Director still believes the disk is attached, and the revert keeps the disk where the Director expects it.

### A transfer resume can't prove which volume is the disk

**Symptom**

```text
update_disk: resume interrupted transfer for disk <cid>: transfer resume: disk <stable id> has an intent record on parker vmid <P> (node <node>, slot "<slot>", recorded volid "<volid>", source "<N>"), but <finding>, so the resume can't prove which volume is this disk. It moved nothing and wrote no serial; see "A transfer resume can't prove which volume is the disk" in docs/troubleshooting.md of bosh-proxmox-cpi-release
```

`detach_disk`, `attach_disk`, `resize_disk`, `snapshot_disk`, `set_disk_metadata`, and `delete_disk` give the same refusal with their own name in front, and so does `delete_vm` when it keeps a legacy ephemeral disk. For a journal-managed disk, the identity check that every disk call runs first, `has_disk` included, tries to finish the move by claiming its landing, and it gives the same refusal with the call's name in front. The error isn't retriable, because a retry reads the same state and reaches the same answer.

`detach_disk` and `attach_disk` apply a pending delete they find on a stopped VM `<N>` before they move the disk. When the check refuses after that, the error says `It applied the pending delete of <slot> on source vm <N>, but it moved nothing and wrote no serial` in place of `It moved nothing and wrote no serial`. PVE would have applied that delete at the VM's next start anyway.

When a read the check needs fails, the error is retriable, and it names the read that failed:

```text
update_disk: resume interrupted transfer for disk <cid>: transfer resume: read source vm <M> of disk <other id>'s transfer: <error>
```

The Director retries it, and the next attempt reads again. A read that fails in a way a retry can't change, such as a configuration that PVE returns malformed, keeps its permanent class. Every other refusal in this section is permanent, and when one names another disk's record, it doesn't go away by waiting. We rerun the other disk's operation, or we prove its record stale as the Fix below describes, and then we rerun this disk's operation.

**Diagnosis**

The disk's move to parker `<P>` stopped partway, and the CPI tried to finish it before it acted on the disk. A move that lands on the parker renames the volume for the parker, and the serial that ties the volume to the disk's stable ID is written in a later step. When the CPI stops between those two steps, the parker holds a volume named for the parker with no serial, and the parker's record still names the old volume `<volid>`. That old name is then free on VM `<N>`, and another disk can take it there and be left on one of `<N>`'s unused entries by its own unfinished detach. Neither the unused entry nor the landed volume carries a serial, so the CPI can no longer tell the two disks apart from VM `<N>` alone.

Before it moves a volume or writes the disk's serial onto one, the CPI checks the parker and the rest of the cluster, and `<finding>` names the check that failed:

- `parker vmid <P> also keeps an unfinished transfer record of disk <other id> naming slot "<slot>"`

  Another disk's transfer to the same parker names the slot this record names, and neither transfer has written its serial yet. A volume that landed on that slot may be either disk's. The CPI never gives two unfinished transfers the same slot, so this state comes from transfers that started on an older release.

- `<key> of parker vmid <P> holds <volume>, a volume named for the parker with no serial, while the record names slot "<slot>"`

  A volume landed on a slot other than the one this record names, and no other disk whose move is proved accounts for it. It may be this disk's landing or another disk's. When a resume finds this record's slot taken and falls back to another one, it writes the new slot into the record before it moves the volume, so this state comes from an older release's fallback or from a hand change.

- `<volume> on <key> is named for the parker, while this disk's recorded volume <volid> isn't named for its source vm <N>, so this disk's park attaches that volume under its own name and <volume> isn't this disk's (disk cid <cid>)`

  This disk's recorded volume isn't named for VM `<N>`, so VM `<N>` never owned it, and the disk's park attaches it to the parker under its recorded name by editing the parker's configuration. A volume that PVE renamed for the parker therefore can't be this disk's.

- `parker vmid <P> holds more than one volume named for it with no serial`

  Two landings are waiting on the parker, and the CPI can't tell which one is this disk.

- `<key> of parker vmid <P> has a pending change to volume <volume>`, or `<key> of source vm <N> has a pending change to volume <volid>`

  A configuration change on that key hasn't applied yet, so the key may not name the volume once it does.

- `disk keys <keys> of source vm <N> all name volume <volid>`

  More than one key of VM `<N>` names the recorded volume.

- `<key> of source vm <N> names volume <volid> with another disk's serial <serial>`

  The volume under the recorded name already belongs to another disk.

- `parker vmid <other> keeps a record of the disk's transfer as well as parker vmid <P>`

  Two parkers each keep a record of this disk, and the CPI can't tell which one received it.

- `vm <M> holds the disk's serial on <key>`, or `parker vmid <M> names volume <volume> on <key>`

  Another guest already carries this disk's serial, or another parker names the volume the CPI was about to take.

- `vm <M> names volume <volid> on <key>`

  VM `<N>` has let go of the recorded volume, but guest `<M>` still names it. Attaching the volume to the parker would give it two owners, and destroying `<M>` would then free it.

- `source vm <N> has no configuration on node <node> and the cluster finds it on node <other node>`

  VM `<N>` moved to another node, and the volume went with it. The CPI can only move a disk between guests on one node, so it doesn't treat the VM as gone.

**Whose landing it is**

A landing carries no serial, so the CPI works out whose landing it is from the parker's records, their source VMs, and storage. Each record names its disk's old volume, the VM the disk came from, and the slot its move aims at. The CPI counts a record as moved only when two things hold together. First, the source VM exists and doesn't name the old volume anywhere, whether in its current configuration, its pending changes, its unused entries, or its snapshots. Second, the old volume is either gone from storage or named by another guest, which shows that its name was reused. The CPI proves a volume gone by listing everything on the storage from the source's node, and it doesn't take an empty listing or a failed lookup of the one volume as proof. A record reads as unmoved when its source names the old volume on an unused entry, or on a slot with no serial or with that disk's own serial. Every other answer leaves the record's move unknown, and that includes a source VM that's gone from the cluster, a record that names no source VM, and an old volume that still exists while no guest names it. A record whose old volume isn't named for its source VM, or that the parker already names, never owns a volume renamed for the parker, because its park attaches the old volume under its own name.

The CPI reads each source VM once per attempt, on the node where the cluster finds it, so a source that migrated to another node is an ordinary read. A landing on the slot of a record whose move is proved belongs to that record's disk, and the CPI leaves it alone. In every other state where a landing might belong to another disk, the CPI refuses permanently with a message that ends in `(audit required)` and names both disks' CIDs and both slots, because nothing in its metadata says whose landing it is. Five states get that refusal:

- `<volume> on <key> sits on the slot disk <other id>'s unfinished record names (disk cid <other cid>), but <its status>, so it can't count as that disk's, and this disk's record (disk cid <cid>) names slot "<slot>" (audit required)`

  A volume landed on another record's slot, but that record's move isn't proved. The landing may be that disk's, or it may be this disk's, landed there by an older release's fallback.

- `disk <other id>'s unfinished record (disk cid <other cid>, slot "<other slot>") reads as moved, because <its status>, and no landing on its slot accounts for it, so <volume> on <key> may be that disk's and not this disk's (disk cid <cid>, slot "<slot>") (audit required)`

  Another disk's move is proved, but its slot holds no landing. An older release could land a disk on another free slot when its recorded slot was taken, so any landing on the parker may be that disk's. A stale record whose old volume is gone gives the same picture.

- `<volume> on <key> counts as disk <other id>'s (disk cid <other cid>, slot "<other slot>") only because its record reads as moved, since <its status>, and no serial says so, so <landing> on <slot> may be that disk's and not this disk's (disk cid <cid>, slot "<slot>") (audit required)`

  Two disks whose moves are proved each left a landing with no serial. If each landing sits on its own disk's slot, the slots give the right answer. But two fallbacks from an older release that took each other's slots leave exactly the same picture, and the CPI can't tell the two cases apart. So the CPI won't hand out the landings by slot alone, and a double crash, where two transfers to one parker both landed and both stopped before their serial writes, needs an operator as well.

- `<volume> on <slot>, the slot this record names, may be this disk's (disk cid <cid>) or disk <other id>'s (disk cid <other cid>), because <this disk's status>, while disk <other id>'s unfinished record names slot "<other slot>", which holds no landing, and <its status> (audit required)`

  A volume landed on this record's slot, but this disk's own move isn't proved, and another disk's record reads as unmoved or unknown while its slot stays empty. The landing may be this disk's, with a new disk holding this disk's freed name on VM `<N>`. It may also be the other disk's, landed here by an older release, with a new disk holding that disk's freed name on VM `<M>`. When this disk's source names its old volume only under another disk's serial, the name was reused, so the CPI counts this disk's move as proved and claims the landing.

- `disk <other id>'s unfinished record (disk cid <other cid>, slot "<other slot>") names the same source vm <N> and recorded volume <volid> as this disk's record (disk cid <cid>, slot "<slot>"), so one of the two names a volume that took the other's old name (audit required)`

  Two unfinished records name the same old volume on the same VM. That happens only when one disk's move freed the name, a new disk took it, and the new disk's own transfer started. The CPI gives this refusal whether or not a landing sits on the parker.

The `<its status>` and `<this disk's status>` parts say what the CPI read for that record:

| Status | What it means |
|--------|---------------|
| `its source vm <M> names its recorded volume <volid> nowhere, and storage <storage> no longer holds it` | Moved |
| `its source vm <M> names its recorded volume <volid> nowhere, and vm <V> names it on <key> now` | Moved |
| `its source vm <M> still names its recorded volume <volid> on <keys>` | Unmoved |
| `its source vm <M> names its recorded volume <volid> on <keys> under another disk's serial <serial>` | Unknown |
| `snapshot "<name>" of its source vm <M> names its recorded volume <volid> on <key>` | Unknown |
| `its source vm <M> is gone from the cluster` | Unknown |
| `its record names no source vm and volume` | Unknown |
| `its recorded volume <volid> names no storage` | Unknown |
| `its recorded volume <volid> still exists on storage <storage> and no guest names it` | Unknown, because the transfer may be released and not yet attached, or the record may be stale |
| `vm <V> carries its disk's serial on <key>, which shows its record is stale` | Unknown, because that disk's transfer finished on VM `<V>`, and its record outlived it |
| `its recorded volume <volid> isn't named for its source vm <M>, so its park attaches it under that name` | Never the owner of a volume renamed for the parker |
| `parker vmid <P> names its recorded volume <volid>` | Never the owner of a volume renamed for the parker |

When VM `<N>` or the parker changes between the check and the move, the move doesn't go out. The operation then fails with a retriable error that names the digest or the volume that changed, and the next attempt checks again.

**What the check doesn't cover**

Two states still pass the check, and both follow a hand change while the parker holds no landing and no guest carries the disk's serial. The record's old name is then all the CPI has to go on. In the first, someone removed the disk's unused entry from VM `<N>` by hand, and PVE freed the disk's volume. In the second, someone destroyed VM `<N>` by hand, and PVE later gave its VM ID to a new VM. Either way, another disk that later takes the same name on a VM with that ID passes the check, and the CPI moves that disk onto the parker and writes this disk's serial onto it. Closing these gaps takes a size or content check that the record would have to carry, and the record doesn't carry one today.

A stale record no longer slips through the check. Suppose an unpark wrote a disk's serial onto a guest and then failed before it removed that disk's record. The record's move reads as proved, so the check could once set aside a landing on the record's slot as belonging to that disk. Now the CPI reads such a record as unknown while any guest carries its disk's serial, and a landing on the record's slot gets the refusal described above, which says that the landing sits on a slot named by disk `<other id>`'s unfinished record. When the guest that carries the serial is the parker itself, another call finished that disk's transfer after the CPI read the parker, so the call gets a retriable error and the next one settles it.

The CPI doesn't settle any of the five `(audit required)` states listed above on its own, so each of them needs an operator.

So while a parker keeps a transfer record for a disk, we don't remove that disk's unused entry from its source VM by hand, and we don't destroy that VM by hand. The record sits in the parker's description under `bosh_parked_disks`, keyed by the stable ID, and the transfer is unfinished while no slot on any guest carries that stable ID as its serial. Removing the entry is right only for the delete described in "delete_disk refuses a disk stranded on an unused entry" above, where no parker keeps a record any more.

**Fix**

We leave the parker, VM `<N>`, and every unused entry as they are, and we don't destroy either VM. Then we read the state the refusal names:

```bash
qm config <P>
qm pending <P>
qm config <N>
qm pending <N>
pvesm list <storage> --vmid <P>
pvesm list <storage> --vmid <N>
```

When the finding is a pending change, we let the change apply and then rerun the operation. PVE applies it at the VM's next clean stop, or at its next start when the VM is already stopped, as "delete_disk refuses a disk whose slot delete is pending" above describes. The check runs again on the applied state.

Every other finding about a landing means we have to work out whose landing each volume is. The records and their sources tell us which disks a landing could belong to, and the volume's contents decide. We never decide from the records alone, and never from sizes, because the disks of one instance group usually share a size. Every record in parker `<P>`'s description sits under `bosh_parked_disks`, keyed by a stable ID. A record names its disk's old volume as `volid`, the VM the disk came from as `source_vm_cid`, and the slot its move aims at as `slot`:

```bash
pvesh get /nodes/<node>/qemu/<P>/config --output-format json | jq -r .description
```

A record's transfer is unfinished while no key of `<P>` carries its stable ID as `serial=`. For each unfinished record, we find the node its source VM is on, and then we read the VM and its snapshots there:

```bash
pvesh get /cluster/resources --type vm --output-format json | jq -r '.[] | select(.vmid == <source_vm_cid>) | .node'
qm config <source_vm_cid>
qm pending <source_vm_cid>
qm listsnapshot <source_vm_cid>
qm config <source_vm_cid> --snapshot <snapshot name>
```

We run the `qm` commands on the node the first command prints, and we read every snapshot `qm listsnapshot` shows. Then we check whether the record's `volid` is still on its storage. We list the whole storage on that node, because a lookup of the one volume can fail on file storage even while the volume is missing. We also check that the listing isn't empty, because a storage that didn't answer can list nothing at all:

```bash
pvesm list <storage> > content.txt
wc -l content.txt
awk -v volid='<volid>' '$1 == volid' content.txt
```

We sort each record by the rule the CPI uses. It has moved when its source exists and names the `volid` nowhere in its configuration, its pending changes, its unused entries, or its snapshots, and the `volid` is either missing from the full listing or named by another guest. It hasn't moved when its source names the `volid` on an unused entry, or on a slot with no serial or with the record's own stable ID. When the `volid` still exists and no guest names it, the transfer was released and hasn't attached yet, or the record is stale, and the paragraphs below tell those apart. Anything else leaves the record open, and its disk stays a candidate for every landing.

That sorting narrows the candidates, but it never settles a landing on its own. Even when exactly one record has moved and the parker holds exactly one landing, a stale or released record can look like the moved one, and a serial written from the records alone would give one disk's identity to another disk's data. So we find which instance each disk CID belongs to with `bosh -d <deployment> instances --details`, and then we inspect each landing and each volume the sources name, read-only on its node, without attaching any of them to a guest. On file or block storage we map a volume like this:

```bash
pvesm path <volume>
losetup --find --show --read-only --partscan <path>
mount -o ro,noload /dev/<loop device>p1 /mnt/inspect
```

On Ceph RBD storage, `pvesm path` doesn't give a path `losetup` can use, so we map the image read-only with `rbd map --read-only <pool>/<image>` and mount the partition of the device it prints with `-o ro,noload`. On any other network storage we use that storage's own read-only mapping, and we never map a volume read-write while we inspect it.

The persistent disk's data sits under the instance's job directories, which tell us which instance group the volume belongs to. We unmount the volume and remove the mapping, with `losetup --detach /dev/<loop device>` or `rbd unmap /dev/<rbd device>`, before we look at the next one. Then we settle one landing at a time. When the contents tie a landing to one record's disk, we write that disk's serial onto it. If the landing sits on a bus slot, such as `scsi4`, we write the serial where it sits. If it sits on one of the parker's unused entries, we attach it with the serial to the slot the record names when that slot is free, or to another free bus slot when it isn't. Attaching it this way also drops the unused entry:

```bash
qm set <P> --<slot> <volume>,serial=<that record's stable id>
```

We never put a serial on an unused entry, because PVE keeps no options there. Then we rerun that disk's operation, and the CPI finds the serial on the parker and finishes the transfer from it. We read the parker and every source again before we settle the next landing, and each record we haven't settled resumes from its own source on its next operation. A volume whose contents tie it to no record's disk, such as a new disk's, stays where it is. Until the contents tie a landing to one disk, every operation it blocks stays refused, and waiting loses nothing.

A record can be stale. The CPI removes a record when it unparks a disk, but a failed read or write there leaves the record behind, on this parker or on another one. A stale record looks like an unfinished transfer, and it can name the slot this disk's record names. The record of disk `<other id>` is stale when its stable ID is the serial on a slot of a guest other than the parker, because that disk's transfer finished there. We search every guest in the cluster for it:

```bash
pvesh get /cluster/resources --type vm --output-format json | jq -r '.[] | select(.type == "qemu") | "\(.node) \(.vmid)"' | while read -r node vmid; do pvesh get /nodes/$node/qemu/$vmid/config --output-format json | grep -q 'serial=<other id>' && echo "$node $vmid"; done
```

The record on parker `<P>` is also stale when four things hold together. First, no key of `<P>` carries `serial=<other id>`. Second, the record's source is gone or names its `volid` nowhere. Third, the full listing of its storage doesn't show the `volid`. Fourth, the contents tie every landing on the parker to another disk. When the `volid` still exists and no guest names it, the record isn't stale. Its transfer was released and hasn't attached yet, and removing the record would leave the volume with no disk CID that resolves to it. We leave that record in place, settle the landings on the parker first, and then rerun that disk's operation, which attaches the volume under its recorded name. If none of these proofs holds, the record isn't stale, and we leave it in place.

When the finding names a second parker's record, that record may be stale for the same reason. Before we touch it, we read parker `<other>`:

```bash
qm config <other>
qm pending <other>
```

The record is stale only when no key of `<other>` names a `vm-<other>-disk-*` volume without a `serial=bpd-` option, and no key carries `serial=<stable id>`. If either shows up, the record isn't stale, and we leave it in place.

No command-line tool edits parker records, so we remove a stale record by editing the description of the parker `<Q>` that keeps it. We make the edit while no deploy touches that parker, for example while `bosh tasks` shows no running task, because the CPI rewrites the same description when it parks, unparks, or transfers a disk there, and the later write undoes the earlier one. We save the description first:

```bash
pvesh get /nodes/<Q node>/qemu/<Q>/config --output-format json | jq -r .description > description.txt
```

In `description.txt` we delete the `"<stale id>": {...}` entry from the `bosh_parked_disks` object inside the `<!--BOSH:...-->` block, together with the comma that joins it to a neighboring entry. We keep every other entry and all the text outside the block exactly as it was, and we check that the block still holds valid JSON. Then we write it back, read it back, and rerun the operation:

```bash
qm set <Q> --description "$(cat description.txt)"
pvesh get /nodes/<Q node>/qemu/<Q>/config --output-format json | jq -r .description
```

A landing on one of the parker's unused entries whose contents tie it to no transfer's disk may be what's left of a `delete_disk` that stopped after it took a parked disk off its slot and before PVE freed the volume. That delete leaves the disk's record in place, and the record's slot on `<P>` is empty. We list the disks the Director is deleting with `bosh disks --orphaned` and compare their disk CIDs with the `disk_cid` of each record whose slot on `<P>` is empty. When one matches, we finish that delete first by rerunning the clean-up, for example with `bosh clean-up --all`, and then we rerun the operation.

When the finding names another guest that holds the serial or names the volume, or another parker that names the volume, the disk may already be somewhere else. We find it with `bosh -d <deployment> instances --details` and the guest's own configuration before we change anything, and we leave every record in place.

When the finding says VM `<N>` has no configuration on the parker's node and the cluster finds it on another node, we migrate nothing yet, because PVE reuses free VM IDs, and the guest it found may have nothing to do with this disk. We read that guest on the node the finding names:

```bash
pvesh get /nodes/<other node>/qemu/<N>/config --output-format json
```

When its name and description show that it's the VM this disk came from, and one of its keys still names `<volid>`, the VM moved with the disk. We then migrate it back to the parker's node and rerun the operation. When it's another VM, or none of its keys names `<volid>`, the disk's source is gone. The disk's old volume may then have landed on the parker, gone with the destroyed VM, or survived on its storage because VM `<N>` never owned it. We list the storage as above. When the `volid` is still there and no guest names it, we leave the record in place, settle any landing on the parker, and rerun the operation, which attaches the volume under its recorded name. Otherwise we work out whose landing each volume is from its contents, as above. When no landing on the parker is this disk's and no guest carries its serial, the record is stale, and we remove it as above.

## Network, bridge, and SDN failures

### Bridge not found

**Symptom**

```text
create_vm: configure NICs vmid=N: <error>
```

where the PVE error body references an unknown or missing bridge.

**Diagnosis**

```bash
ip link show vmbr0
pvesh get /nodes/<node>/network | jq '.[] | select(.type == "bridge")'
```

**Fix**

`pve.network_bridge` must match an existing Linux bridge on the PVE node. The bridge must be UP. Create it in the PVE web UI under Node → Network if absent. See [Configuration](configuration.md).

### Bridge missing on the chosen node

**Symptom**

With `bridge_check: enforce`, `create_vm` fails before the clone with an error such as the following.

```text
create_vm: bridge "vmbr7" for network "default" does not exist on node "pve2" (availability_zone "z2"); create the bridge on every node of the AZ, or use an SDN vnet
```

When every node of the AZ lacks the bridge, the placement error lists `missing bridge vmbr7` after each node. A node whose network list could not be read shows `network lookup failed` instead, and that error is retriable. With the default `warn`, nothing fails. The CPI logs a Warn line that reads `bridge is missing on the chosen node` and carries the `node`, `bridge`, and `nic` fields.

**Cause**

The bridge a NIC resolves to (from `network_bridge`, `network_defaults`, or the network's own `cloud_properties.bridge`) does not exist on that node. This is common when a cpi-config entry inherits the job's bridge name but its cluster names the bridge differently.

**Fix**

Create the bridge on every node of the AZ, set the entry's own bridge name, or attach the network to an SDN vnet. Run `pvesh get /nodes/<node>/network` to see what the node reports. See [Configuration](configuration.md).

### vnet bridge missing on some nodes / SDN state stuck pending

**Symptom**

`create_vm` fails with a retriable error naming a bridge and a node:

```text
create_vm: resolve bridge "boshvnet" on node "pve03": SDN bridge "boshvnet" is not yet present
on node "pve03" within the retry/timeout budget
```

or `create_network` fails with:

```text
create_network: SDN vnet "boshvnet" has not converged into running config within the retry/timeout budget
```

The Director retries and the error persists past the retry/timeout budget (default 30 retries at ~1 s each) rather than clearing after a few seconds.

**Diagnosis**

SDN state propagates from the node that ran `UpdateSdn` to every other cluster node over inter-node SSH (root-to-root, keyed by the pmxcfs cluster trust). If that SSH path is broken to one node, the commit succeeds locally but never reaches that node. In that state `create_network` reports success while the vnet stays permanently unrealized there, and every `create_vm` that lands a NIC on it fails this gate. This is node-trust breakage, not a CPI or PVE API fault; the CPI's own polling cannot fix it, only surface it.

On the node named in the error:

```bash
ip -d link show boshvnet
```

Absent or down means the interface was never realized on this node. Compare against a node where it works.

```bash
pvesh get /cluster/sdn | jq '.[] | select(.pending == true)'
```

A non-empty result naming the same vnet/zone confirms the SDN configuration is stuck in the pending (not-yet-applied) state cluster-wide or on specific nodes.

Verify root SSH trust between the node that committed the change and the node where the bridge is missing:

```bash
ssh root@<other-node> hostname
```

An interactive password prompt, a host-key mismatch, or a connection refusal, rather than an immediate, unattended success, is the signature of broken cluster SSH trust.

**Fix**

Repair root SSH trust between the affected nodes (regenerate/re-distribute `/etc/pve/priv/authorized_keys` via the PVE cluster join process, or manually reinstate the missing key), then re-apply the pending SDN configuration:

```bash
pvesh set /cluster/sdn
```

Once the vnet is confirmed present (`ip -d link show <vnet>` on every node, `pending` clears in `pvesh get /cluster/sdn`), retry the failed `create_vm`/`create_network` call. The Director re-drives automatically since the error is retriable, or we can trigger a fresh deploy attempt.

If this happens repeatedly across a cluster, treat it as a standing infrastructure issue (node join/rejoin, certificate rotation, or a firewall change breaking inter-node SSH) rather than a one-off. The CPI's `pve.network_resolve_retries` gate (see [Configuration, SDN network management](configuration.md#sdn-network-management)) only bounds how long a *transient* propagation delay is tolerated before failing loudly; it cannot resolve a persistently broken trust relationship.

### SDN zone or vnet not found

**Symptom**

PVE returns 404 or "Zone not found" when the CPI attempts to create a network, or the CPI's own error says the zone does not exist.

**Diagnosis**

```bash
pvesh get /cluster/sdn/zones
pvesh get /cluster/sdn/vnets
```

**Fix**

With defaults the CPI creates zones itself (the turnkey vxlan zone `bosh` when no zone is named), so this error means one of three things:

1. Zone auto-management was disabled (`pve.sdn_auto_manage_zone: false`) and the zone named by `pve.sdn_zone` or `cloud_properties.zone` was never created. Create it in the PVE web UI, or re-enable auto-management.

2. `sdn_zone_type: evpn` is in use and the EVPN zone is missing. The CPI never creates EVPN zones, so the operator creates the zone and its controller (BGP peering, route reflectors) in PVE first; the CPI then manages only vnets and subnets inside it.

3. SDN itself is unavailable, either because `libpve-network-perl` is not installed on every cluster node or because the token lacks `SDN.Allocate` on `/sdn`, which the CPI requires by default now that SDN is the default network mode.

See [Configuration, SDN network management](configuration.md#sdn-network-management) and [create_network](cpi_methods.md#create_network).

### Small packets pass, large packets hang (SDN MTU)

**Symptom**

SSH connects and pings succeed, but bulk transfers stall: `bosh ssh` works while `bosh scp` hangs, agents connect to NATS but blobstore downloads time out, HTTP requests hang after the headers. Cross-node only; same-node VM pairs are unaffected.

This is the PMTUD-blackhole signature of an MTU mismatch on a VXLAN overlay: small frames fit inside the encapsulated path, large frames are dropped silently instead of returning "fragmentation needed".

**Diagnosis**

From a guest, probe the path MTU with the don't-fragment bit. On a healthy 1500-byte underlay the overlay MTU is 1450, so the largest passing ICMP payload is 1422 (1450 − 28):

```bash
ping -M do -s 1422 <peer-vm-ip>   # must pass
ping -M do -s 1472 <peer-vm-ip>   # must fail cleanly with "message too long"
```

A hang (not a clean failure) on the second probe, or a failure on the first, confirms the blackhole. Then compare bridge and guest MTUs on both nodes:

```bash
ip -d link show <vnet>            # on each PVE node — expect 1450
ip link show eth0                 # in each guest — must match the vnet MTU
```

**Fix**

VXLAN encapsulation spends roughly 50 bytes per frame, so the overlay MTU must be the smallest underlay MTU minus that tax, on every hop. The usual causes are these.

1. Mixed underlay MTUs across nodes: one node's physical path runs 1500 while another runs 9000, or a switch in between clamps lower. The overlay must fit the smallest underlay on every node-to-node path.

2. A manual MTU override: `pve.sdn_zone_mtu` (or a hand-edited zone) set higher than the underlay affords. Unset it and let PVE derive the value, or set it to smallest-underlay − 50.

3. A guest that does not inherit the bridge MTU. The CPI sets `mtu=1` on virtio NICs so guests inherit automatically, but non-virtio NIC models and hand-configured guests keep 1500. Use virtio NICs or set the guest interface MTU to match the vnet. `create_vm` logs a Warn at create time naming the NIC, model, and vnet whenever `cloud_properties.network_model` (or a `network_defaults`/`disk_type`/`vm_type` profile) overrides the virtio default on an SDN vnet. If this is a newly deployed VM rather than a pre-existing one, check the create_vm log for `non-virtio NIC model on an SDN vnet`.

4. A middlebox dropping fragments or ICMP "fragmentation needed" between nodes, which turns a recoverable mismatch into a silent blackhole.

See [Networks, VXLAN overlay defaults](networks.md#vxlan-overlay-defaults-peers-vnis-and-mtu) for the MTU model and [Operations, SDN VXLAN operations](operations.md#sdn-vxlan-operations) for the verification commands.

### Cross-node VM traffic dead, same-node fine (VXLAN)

**Symptom**

Two VMs on the same PVE node communicate normally over a CPI-created vnet; the same pair split across nodes cannot pass any traffic at all, not even ARP or small pings (which distinguishes this from the MTU entry above, where small packets pass).

**Diagnosis**

VXLAN tunnels run node-to-node over UDP 4789. Verify the port is open between all cluster nodes (or all addresses listed in `pve.sdn_vxlan_peers`):

```bash
# On a PVE node — is anything arriving from the peer?
tcpdump -ni <underlay-iface> udp port 4789

# Are the peers configured on the zone?
pvesh get /cluster/sdn/zones --pending 1
```

**Fix**

Open UDP 4789 between all cluster nodes in every firewall on the path (PVE host firewall, switch ACLs, external firewalls). If the zone's peer list is stale, for example because a node was offline when the CPI created the zone, set `pve.sdn_vxlan_peers` explicitly and recreate the network, or edit the zone's peer list in PVE and re-apply. See [Operations, SDN VXLAN operations](operations.md#sdn-vxlan-operations).

### VM on a VLAN vnet has no connectivity

**Symptom**

A VM attached to a VLAN vnet (`bridge: vlan59`-style, zone type `vlan`) cannot reach its gateway or peers on other nodes. Same-node VM-to-VM traffic on the vnet may still work, because the tag never has to leave the node in that case.

**Diagnosis**

Work outward from the vnet, in the order below. The CPI configures only the first item, and the rest is fabric.

```bash
# 1. The vnet exists, carries the expected VLAN ID, and is applied (not pending).
pvesh get /cluster/sdn/vnets --pending 1

# 2. The zone's underlay bridge is VLAN-aware on the VM's node.
grep -A3 "iface vmbr0" /etc/network/interfaces
# expect: bridge-vlan-aware yes, and bridge-vids covering the VLAN ID

# 3. Tagged frames reach the physical uplink (run while pinging from the VM).
tcpdump -ni <underlay-uplink> -e vlan <id>

# 4. The switch port trunks the VLAN (check the switch config, not the node).
```

Also confirm the VLAN ID matches the fabric's plan, because a vnet tagged with an auto-allocated ID (band 2000–2999) only works if the fabric trunks that range; explicit `cloud_properties.vnet_tag` values from the network team's VLAN plan are the recommended path.

**Fix**

Fix the first failing layer by applying pending SDN changes (`pvesh set /cluster/sdn`), setting `bridge-vlan-aware yes` plus a covering `bridge-vids` on the underlay bridge of every node and reloading networking, or trunking the VLAN on the switch ports. If the tag itself is wrong, recreate the network with the correct `vnet_tag`. See [Operations, SDN VLAN operations](operations.md#sdn-vlan-operations) for the pre-flight checklist.

## Memory pressure and ballooning

### VM memory shrinks below manifest size or jobs OOM unexpectedly

**Symptom**

`free` inside a BOSH VM reports less memory than the manifest's `memory` value, or jobs sized to the manifest OOM under host memory pressure while `qm config` shows the expected memory.

**Diagnosis**

Check whether ballooning is active on the VM:

```bash
qm config <vmid> | grep '^balloon'
# balloon: 0        → device disabled (the CPI default); ballooning is not the cause
# balloon: <MiB>    → auto-ballooning enabled with that floor
# (no balloon line) → PVE default: device enabled, target = memory
```

The CPI writes `balloon: 0` by default, so a non-zero or absent value means some layer set `pve.balloon`, `cloud_properties.balloon`, or the `pve-default` sentinel.

**Fix**

Remove the enabling value (or set `pve.balloon: "0"` explicitly) and recreate the affected VMs, because the setting applies on VM creation and not in place. If ballooning is intentional, size job memory expectations to the balloon floor rather than the manifest `memory` value. See [Configuration](configuration.md) for the full `pve.balloon` reference.

## Live migration failures

### Migration fails or guest crashes after migration (cpu_type host)

**Symptom**

Live migration of a BOSH-created VM aborts with a CPU-feature error, or the guest kernel panics or applications SIGILL shortly after landing on the target node.

**Diagnosis**

The CPI defaults `pve.cpu_type` to `host`, which exposes the source node's exact physical CPU feature set to the guest. Migrating such a guest to a node with a different CPU generation hands it a CPU whose features no longer match what the kernel probed at boot. Confirm the VM's model and compare the two nodes:

```bash
qm config <vmid> | grep '^cpu'
# On each node:
lscpu | head -20
```

`cpu: host` combined with differing CPU models on source and target confirms the cause.

**Fix**

On clusters that mix CPU generations and rely on live migration, set a portable named model and recreate the affected VMs:

```yaml
properties:
  pve:
    cpu_type: x86-64-v2-AES
```

Per instance group, `cloud_properties.cpu_type` overrides the global value. The change applies on VM recreation (`bosh deploy --recreate`), not in place. For hardware older than the `x86-64-v2-AES` baseline, use the cluster's lowest-common-denominator named model. See [Configuration](configuration.md) for the full `pve.cpu_type` reference.

## Agent never comes up

**Symptom**

`bosh vms` shows `unresponsive agent` or the deploy hangs on `Waiting for the agent on VM '<vmid>'`.

**Diagnosis (ConfigDrive ISO missing)**

The agent gets its BOSH settings from the ConfigDrive ISO on `scsi30`. If it is absent, the agent starts but has no config and never reports.

```bash
qm config <vmid> | grep scsi30
pvesm list local --content iso | grep vm-<vmid>-config.iso
```

If the ISO is missing, see the [Operations Runbook](operations.md) for ISO verification and recovery steps.

**Diagnosis (pve_host not reachable from Director VM)**

`pve.host` is written into the rendered `cpi.json` on the Director. The Director's own CPI calls dial that address from inside the Director VM, not from your workstation.

Use the PVE node's LAN IP (e.g., `192.168.1.180`), not a Tailscale or VPN hostname. See [Deploying a Director](bosh-create-env.md#pve_host-must-be-reachable-from-the-director-vm).

**Diagnosis (NATS / mbus unreachable from new VM)**

The new VM must be able to connect back to the Director's mbus address over port 6868. Verify the Director address in the rendered config:

```bash
sudo cat /var/vcap/jobs/pve_cpi/config/cpi.json | jq '.agent_mbus'
```

Confirm the bridge, gateway, and DNS in `vars.yml` place the VM on a subnet that can reach the Director IP. See [Deploying a Director](bosh-create-env.md) and [ConfigDrive](configdrive.md).

**Diagnosis (TCP keepalive idle drops)**

If the agent was reachable but disconnects after an idle period, TCP keepalive settings on the PVE node may be too aggressive. Apply these sysctl values:

```bash
sysctl -w net.ipv4.tcp_keepalive_time=60
sysctl -w net.ipv4.tcp_keepalive_intvl=15
sysctl -w net.ipv4.tcp_keepalive_probes=4
```

See [PVE Host Tuning](pve-host-tuning.md) for persistent configuration.

**Diagnosis (duplicate IP on a shared LAN, ARP ambiguity)**

This is the root cause of the most confusing variant, where an agent connects, runs fine for ~15 seconds, then drops with `connection reset by peer`, reconnects, and repeats, while every resource, NATS, firewall, and the agent process itself measure healthy. It surfaces during large deploys (cf-deployment) as random instances failing `Timed out sending 'get_state'` even though nothing is wrong inside the VM.

The trigger is a second device on the same L2 segment answering ARP for an address BOSH assigned to a VM. When the deployment subnet overlaps a physical office/lab LAN (e.g. CF VMs placed directly on `192.168.1.0/24`), an address handed to a VM can collide with a printer, laptop, or appliance already using it. Two MACs then answer `who-has`, the Director's ARP cache flaps between them, and mbus packets are periodically delivered to the wrong host, which RSTs them. An idle connection (mbus between RPCs) drifts onto the wrong MAC on the next ARP refresh, which explains the ~15 s reachable-then-break cadence that mimics a keepalive problem.

Confirm it from the PVE node by watching who replies to ARP while sweeping the range:

```bash
# Terminal 1: capture ARP replies on the deployment bridge.
tcpdump -i vmbr1 -nn -l arp

# Terminal 2: provoke a reply from every address in the band.
for o in $(seq 20 60); do ping -c1 -W1 192.168.1.$o >/dev/null 2>&1 & done; wait
```

In the capture, any IP that shows two distinct `is-at <mac>` answers is a duplicate. The genuine VM is the virtio NIC (its ARP frames are 28 bytes); a physical device's frame is padded to length 46. Each conflicting IP maps to exactly the instance that keeps flapping; non-conflicting IPs stay stable. Cross-check the VM MACs with `qm config <vmid> | grep -i net`.

**Fix**

Stop sharing an L2 segment with unmanaged devices. Put the Director and the deployment on a dedicated, isolated network the CPI controls, so BOSH owns the entire address range and no foreign device can claim an address. This repo ships a turnkey isolated network on a private `172.x` range backed by a PVE SDN vnet (`cpitest0` by default), created by `./scripts/bosh net-up` and selected with `BOSH_PVE_ENV=cpitest`. The vnet name, zone, CIDR, gateway, reserved bands, and static IPs are all operator-configurable. See [Isolated test network (SDN)](networks.md#isolated-test-network-sdn) for the full procedure.

If an isolated network is not an option, we reserve every colliding address in the deployment's cloud-config `reserved:` list so BOSH never assigns it, and we re-scan whenever the physical LAN changes, since any new device can introduce a fresh collision.

## Storage lock contention and transient transport faults

CPI retry logic handles these two failure classes and usually absorbs them without operator action.

### Storage lock timeout

**Symptom**

```text
can't lock file '/var/lock/pve-manager/pve-storage-<name>' - got timeout
```

or

```text
command '/sbin/lvs ...' failed: got timeout
```

**Behavior**

The CPI retries up to 10 times with exponential backoff starting at 2 seconds, capped at 30 seconds, with ±30% jitter. If all 10 attempts fail, the operation surfaces as a retriable error: from `create_vm` it arrives as `Bosh::Clouds::VMCreationFailed` and the director retries the create itself; from other methods it arrives as `Bosh::Clouds::CloudError` with `ok_to_retry: true`, marking the fault transient for the operator.

**Operator action needed only if**

The CPI log shows `attempt=N` with N approaching 10 routinely. This indicates persistent lock contention rather than a transient burst.

**Fix**

Lower BOSH director concurrency (`director.workers` and `max_in_flight`), split `stemcell_storage` and `vm_storage` onto separate PVE storage pools, or increase `pvedaemon` `MAX_WORKERS`. See [PVE Storage Locking](pve-storage-locking.md), [PVE Host Tuning](pve-host-tuning.md).

### Transient transport fault (HTTP 596 / auth-ticket EOF)

**Symptom**

```text
API request failed: HTTP 596
```

or

```text
auto-login failed: failed to parse login response: EOF
```

**Behavior**

Both errors indicate a `pvedaemon` worker was recycled mid-request. The CPI retries up to 8 times with exponential backoff starting at 1 second, capped at 15 seconds, with ±30% jitter. Burst deploys with the default `MAX_WORKERS=3` commonly trigger this.

**Fix**

If these appear frequently, raise `MAX_WORKERS` in `/etc/default/pvedaemon` and `/etc/default/pveproxy`. See [PVE Transient Transport](pve-transient-transport.md) and [PVE Host Tuning](pve-host-tuning.md).

## Endpoint failover

These entries cover the Warn and Error lines that the endpoint pool, the discovery worker, and the endpoint cache write. The CPI logs at `info` by default, and every CPI call is a new process, so "once per call" means once per process. A line that says a level depends on discovery is at Debug under `auto` and Warn under `on`. [Endpoint Failover](endpoint-failover.md) explains the walk, the tethers, and the properties.

### The log says an endpoint is unreachable and requests moved on

**Symptom**

```text
pve endpoint failover: pve1:8006 unreachable (dial tcp 192.0.2.11:8006: i/o timeout), request sent to pve2:8006, which stays active for this call
```

The line is at Warn, and it appears once each time the active endpoint changes.

**Diagnosis**

The first endpoint could not serve the request, so the pool sent it to the next one and kept that one active for the rest of the call. Most often the endpoint failed before a connection existed. A read can also move on after a response-header timeout, a transport error, or a 502, 503, or 595 answer. The text in parentheses is the failure, and the `class` field names it, which is `dial`, `dns`, `tls_handshake`, `tls_verify`, `pin`, `header_deadline`, `transport`, `status`, or `request`. A node that is being upgraded or rebooted produces this line, and it is the pool doing its job.

**Fix**

We do nothing when the node is down on purpose. Otherwise, we check the node's `pveproxy` and the route and firewall from the Director to its port 8006. A node that stays marked down is tried last by other processes for two minutes after the mark was written, and then goes back to its usual place in the order.

### A failover names a cold-start candidate

**Symptom**

```text
pve endpoint failover: pve1:8006 unreachable (dial tcp 192.0.2.11:8006: i/o timeout) and no cached nodes, request sent to pve2.dc1.example.com:8006 from placement.az_map after it proved membership
```

**Diagnosis**

Every configured endpoint failed in the connect phase and the cache held no usable node, so the CPI derived node addresses from the node names in `placement.az_map` and tried them. The candidate answered a membership probe, so it is a node of this cluster. Only a request that carries the API token goes to a candidate, and the pool requires `verify_ssl` true with `pve.ca_cert` as the trust anchor.

**Fix**

We bring the configured endpoints back. When the line recurs while they are healthy, we check the network path from the Director to them.

### A configured endpoint is used again

**Symptom**

```text
pve endpoint failover: pve1:8006 is used again, so requests go to it again rather than to the cold-start candidate pve2.dc1.example.com:8006 from placement.az_map
```

**Diagnosis**

A configured endpoint answered after a candidate had been active. The pool prefers a configured endpoint, so no action is needed.

### A cold-start candidate is refused

**Symptom**

```text
pve endpoint pve3.dc1.example.com:8006 from placement.az_map refused: certificate is not valid for that name
```

The line is at Warn under `pve.api_endpoint_discovery: on` and at Debug under `auto`. It appears once per candidate per call.

**Diagnosis**

The candidate did not prove it belongs to this cluster, for example because its certificate does not chain to `pve.ca_cert` or does not carry the derived name. The text after "refused:" gives the reason.

**Fix**

We make sure the node names in `placement.az_map` are the PVE node names, and that each node's certificate chains to `pve.ca_cert` and covers the derived address.

### A cold-start candidate fails TLS verification

**Symptom**

```text
pve endpoint pve2.dc1.example.com:8006: the cold-start candidate for node pve2 from placement.az_map failed TLS verification (x509: certificate signed by unknown authority); this can mean interception; the pool no longer sends to it
```

The line is at Error and appears once per candidate per call.

**Diagnosis**

The candidate's address answered, but its certificate did not verify against the operator's CA. The pool stops sending to that address for the rest of the call. Either the node's certificate is not issued by `pve.ca_cert`, or something sits between the CPI and the node.

**Fix**

We compare the certificate the address presents with the one the node serves, using `openssl s_client -connect <address>` from the Director. When they differ unexpectedly, we treat it as interception and find what answers on that address.

### Cold-start candidates came without a prober

**Symptom**

```text
pve endpoints: 3 cold-start candidates from placement.az_map came without a prober, so the pool carries none
```

**Diagnosis**

This line is at Warn and appears once per pool build. Only a defect in the CPI produces it, so the pool runs without a cold start.

**Fix**

We keep the log and report it as a bug.

### No Proxmox endpoint answered

**Symptom**

```text
no Proxmox endpoint answered (pve1:8006: connect phase dial failed for pve1:8006: dial tcp 192.0.2.11:8006: i/o timeout; pve2:8006: connect phase dial failed for pve2:8006: dial tcp 192.0.2.12:8006: connect: connection refused; pve3:8006: connect phase tls_handshake failed for pve3:8006: net/http: TLS handshake timeout)
```

This text arrives through the call's own error at Error level. A walk that has nothing to try says `no Proxmox endpoint was eligible to try`.

**Diagnosis**

Every hop of the walk failed in the connect phase or on the response-header deadline, and the error lists each endpoint with its cause. The error unwraps to a dial error, so the CPI's retry helpers treat it as a transient connection fault and try again. When every hop failed certificate verification, it unwraps to the certificate error instead, and the SDK stops at once. A refused connection fails at once. A walk where every endpoint drops connection attempts or stalls the handshake ends in at most about 45 seconds, because each hop spends at most 15 seconds connecting and the walk starts no new hop after 30 seconds of connecting. A walk that includes endpoints that accept TLS and never answer can take up to about 165 seconds, because a hop can wait 60 seconds for response headers and the walk starts no new hop after 90 seconds. The last hop of a walk has no header deadline, so a walk whose last endpoint accepts TLS and never answers waits for the 30-minute client timeout.

**Fix**

We read the cause beside each endpoint. Timeouts and refusals point to the network, the firewall, or `pveproxy` on those nodes. A certificate cause points to the entries below. When all nodes are down, the cluster itself needs attention first.

### A configured endpoint failed TLS verification

**Symptom**

```text
pve endpoint pve2:8006: TLS verification failed (x509: certificate is valid for pve2, not pve2.lan); this can mean interception; trying the next endpoint
```

The line is at Error and appears once per endpoint per call. When no other endpoint is tried, it ends `no other endpoint is tried for this request`.

**Diagnosis**

The operator's trust settings vouched for this endpoint, and its certificate did not verify. The common causes are a name that the certificate does not cover, a certificate renewed under a different CA, and a host that is not the node we think it is. The walk moves on, so the deploy can keep running. The line is still an Error, because the failure can mean someone is intercepting the connection.

**Fix**

We compare the presented certificate with the node's own with `openssl s_client -connect <endpoint>`. After a legitimate renewal, we update `pve.ca_cert`. When the certificates differ and no one changed them, we treat it as interception.

### The pool refused to send through its own transport

**Symptom**

```text
pve endpoint pve2:8006: the pool refused to send through its transport (owned transport asked to dial another address: pve3:8006); this is a defect in the endpoint pool; trying the next endpoint
```

**Diagnosis**

This line is an Error, and it appears once per address for the life of the process. Only a defect in the pool routes a request that way. The request still moves on, or the line ends `no other endpoint is tried for this request`.

**Fix**

We keep the log and report it as a bug.

### A discovered endpoint failed its certificate pin

**Symptom**

```text
pve endpoint pve3:8006: certificate is not one of the 2 pinned for node pve3; skipping it until discovery refreshes
```

or

```text
pve endpoint pve3:8006: certificate refused (x509: certificate signed by unknown authority), so it was not checked against the 2 pinned for node pve3; skipping it until discovery refreshes
```

Both lines are at Warn and appear once per endpoint per call.

**Diagnosis**

A node that discovery added presented a certificate the CPI did not expect. The first line means the certificate is not one of the pinned ones. The second means the chain failed before the pins were checked. The pool skips that node for the rest of the process and asks for a refresh of the cached nodes. A node whose certificate was legitimately renewed produces the first line until the refresh runs.

**Fix**

After a renewal, we wait for the refresh, which the CPI cannot repeat within ten minutes. When the certificate was not renewed, we treat it as interception.

### A mutation is refused because two endpoints may have received it

**Symptom**

```text
pve endpoints: POST /nodes/n3/qemu may have reached both pve1:8006 and pve2:8006; refusing further mutations with this key for this call
```

or

```text
pve endpoints: POST /nodes/n3/qemu is tethered to both pve1:8006 and pve2:8006 by different calls; refusing further mutations with this key that see both
```

Both lines are at Error. For a tether family, the text names the family, such as `refusing further ha mutations for this call`.

**Diagnosis**

The first line says one mutation may have reached two endpoints. Only a defect in the pool can cause it. The second says that two calls in the same process tethered one key to different endpoints, and the pool refuses a request that sees both. The refused request returns an error that the retry helpers do not treat as transient.

**Fix**

We check the cluster for a duplicate of the operation named in the line, such as two VMs or two disks, and clean up what is wrong. We keep the log and report the defect.

### A hook panicked inside the pool

**Symptom**

```text
pve endpoint pve2.dc1.example.com:8006: the cold-start prober panicked, so the candidate is refused
```

```text
pve endpoint pve1:8006: the down-mark sink panicked, so the dial mark may not be recorded
```

```text
pve endpoint pve1:8006: the first-answer hook panicked, so discovery may not start in this call
```

**Diagnosis**

The first panic of each kind of hook in a pool's life, which is one CPI call, is at Warn, and later ones of that kind are at Debug. The pool recovered, so the request was not affected. The cost is a refused candidate, a down mark that was not written, or a discovery refresh that did not start.

**Fix**

We keep the log and report it as a bug.

### The HA doctor reports a cache directory problem

**Symptom**

`pve-ops ha` prints advice of the kind `cache_directory`.

**Diagnosis**

The CPI keeps the endpoint cache, the HA profile cache, and the HA recovery episode record in one cache directory. It chooses the directory in layers. The first is `pve.endpoint_cache_dir`, the next is `endpoint-cache` beside the allocation journal directory when that exists or the CPI can create it, and the last is `pve_cpi-endpoint-cache.<uid>` under the CPI's temporary directory, which the CPI creates itself. The doctor asks the same question for every layer without creating anything. It judges as the CPI's user, which it reads from the owner of the allocation journal directory, and it checks every directory the CPI would search on the way. A refusal from a layer that applies ends the search. The CPI then keeps no HA recovery record, a grace window never starts, and the dead-node handover cannot begin. The advice means one of these.

- A missing directory that the CPI creates on first use.
  The CPI creates a missing override, or a missing directory beside the journal, when [the creation rule](endpoint-failover.md#when-the-cpi-creates-a-missing-directory) allows it, and the finding says so. Whether it does depends on where the Director runs its workers, and the doctor reads the `director` job's monit file to find out. Workers outside BPM see the host's mounts, which are the ones the doctor sees. Under BPM, which v283.0.0 through v283.1.1 use by default and later versions use only when `director.use_bpm_for_workers` is true, a worker sees every volume as a mount of its own, even when the volumes share one disk. That covers `/var/vcap/store/director` and each entry in `director.cpi_additional_volumes`. A doctor that runs as root then looks inside a running worker and compares the directories as the worker sees them. Otherwise it treats each directory just below `/var/vcap/store` as a volume, so it reports an override in `/var/vcap/store/director` beside a journal in `/var/vcap/store/pve_cpi` as one the CPI does not create, and it names that reason. When the doctor cannot tell where the workers run, the finding describes both cases. With no journal directory, the doctor compares the parent with its own temporary directory, so its answer holds only when the CPI's `TMPDIR` names the same directory. A missing override that the CPI creates also moves the record, which restarts a running grace window once.

- A missing directory beside the journal that the CPI does not create.
  The finding names the reason, such as a parent directory that another user owns or that sits on another mount than the journal, and the cache and the record use the temporary directory instead. We run `cpi provision-journal`, or we create the directory with mode `0700` for the CPI's user.

- The override does not exist, and the CPI does not create it.
  The finding names the reason. The record goes to the next layer that works, the CPI logs a Warn line that begins `ha episode: pve.endpoint_cache_dir does not exist`, and creating the override later moves the record and restarts a running grace window once. When no layer works, the finding says the CPI keeps no record. The endpoint cache and the HA profile cache do not fall back, so with a missing override they run without a cache and discovery is off for the call.

- The override is a symbolic link, is not a directory, or grants group or other access.
  The CPI refuses it. We point the setting at the directory itself, or run `chmod 0700` on it.

- A layer is owned by a user other than the CPI's.
  The private checks require the CPI's user as the owner, with no exception for root. We give the directory to that user. For the temporary layer, we remove the directory and the CPI creates its own.

- A directory above the cache directory grants the CPI's user no search access.
  The finding names that directory, its owner, and its mode, and the CPI gets permission denied there. For a missing journal-side directory, the CPI does not move on to the temporary one either. We give the user search access to the named directory.

- The doctor could not judge a layer.
  It ran as a user that cannot read the directory, or it could not test the directories above it. The finding says so, and we run the check as root or as the CPI's user.

- The CPI's user is unknown.
  With no allocation journal directory to name that user, the doctor judges as its own user. When another user owns a directory that passes every other check, it says the CPI keeps its record there only when it runs as that owner.

**Fix**

We apply the step the finding names and run `pve-ops ha` again. See [Reading the cluster with `pve-ops ha`](operations.md#reading-the-cluster-with-pve-ops-ha).

### Discovery is off for this call

**Symptom**

```text
api endpoint discovery off: cache directory /var/vcap/data/director/tmp/pve_cpi-endpoint-cache.1000 (temporary layer): endpoint cache: unsafe ownership: /var/vcap/data/director/tmp/pve_cpi-endpoint-cache.1000 is owned by uid 0, not effective uid 1000
```

The text after `off:` can also be `cache directory <path> could not be opened: <error>`, `the discovery worker could not be built: <error>`, or `the cache file could not be read: <error>`, and the last one carries the cache file name in its `file` field. The line is at Warn under `pve.api_endpoint_discovery: on` and at Debug under `auto`. It appears once per call.

**Diagnosis**

The CPI could not use its cache directory or its cache file, so the call ran without discovery and without the cache. The call itself is not affected, because the configured endpoints still work. The example shows the usual cause, which is a directory owned by another user. The directory's name carries the user ID, so a directory that another user owns usually means someone created or restored it by hand, for example by extracting a backup as root. The other causes are a group or other permission bit on the directory, a symbolic link where the directory should be, and a file that the CPI's user cannot read.

One variant stays at Debug whatever the mode, and it reads `api endpoint discovery off: the exit drain has started, so the call runs without the cache`. The process was already exiting, so nothing is wrong. Two more Debug lines say why `auto` turned discovery off before any directory was opened. The first begins `api_endpoint_discovery is auto and the CPI logs in with a password, so endpoint discovery is off`, and it goes on to say how to turn discovery on. The second reads `this entry inherits the job's credentials and sets looser TLS than the job, so endpoint discovery is off`.

**Fix**

We run `pve-ops ha`, which judges every layer as the CPI's user and names the directory, its owner, and its mode, and then we apply the step it names. See [The HA doctor reports a cache directory problem](#the-ha-doctor-reports-a-cache-directory-problem). For a directory in the temporary layer owned by another user, we remove it and the CPI creates its own. For the other two layers we give the directory to the CPI's user with mode `0700`.

### The cache file is not usable

**Symptom**

```text
endpoint cache: the cache file is not usable and is ignored
```

The line carries `file` and `err` fields. It is at Warn under `on` and at Debug under `auto`, once per call.

**Diagnosis**

The file failed validation. It may be damaged, edited by hand, written by a different release, or too large, since a cache file holds at most 64 KiB and 64 nodes. The CPI ignored it and ran with the configured endpoints. The next successful write replaces it. A changed credential, endpoint list, TLS setting, or CA gives a different file name, so the old file is never read and does not cause this line. A file with the wrong owner, a group or other permission bit, or a symbolic link in its place is not this case. It turns discovery off for the call, as [Discovery is off for this call](#discovery-is-off-for-this-call) describes.

**Fix**

In most cases we do nothing. When the line recurs on every call, we reset the cache as [Resetting the endpoint cache](operations.md#resetting-the-endpoint-cache) describes.

### The directory secret was replaced

**Symptom**

```text
endpoint cache: replaced the directory secret, which had the wrong length; every cache file written under the old one is rebuilt
```

The line is always at Warn, and it carries the secret's path in a `path` field.

**Diagnosis**

The directory's `secret` file existed but did not hold a secret of the right length, perhaps because a disk filled or someone edited it. The CPI wrote a new secret. A cache file's name depends on the secret, so the endpoint cache starts a new file under a new name and the old one ages out after 30 days, and the HA recovery episode record fails verification and starts empty. Nothing else is lost. A secret that is simply missing is created without this line.

**Fix**

We check that the disk has room and that nobody edits files in the cache directory by hand. The secret must never be copied into a ticket.

### A discovery result holds no nodes

**Symptom**

```text
api endpoint discovery: 2 of 2 derived names did not resolve (pve2.dc1.example.com, pve3.dc1.example.com); next attempt in 24h
```

The line carries `file` and `outcome` fields. It is at Info the first time the outcome changes or when the last refresh failed, and after that it is at Debug under `auto` and Warn under `on`. The same family has these texts.

- `pve1:8006 is a standalone host with no peers`
  The `outcome` is `standalone`.

- `the domain of pve1.lan is a public suffix, so no node names are derived under it`
  The `outcome` is `public_suffix`.

- `no node of the 3 that cluster 3c5e1b7d lists via pve1:8006 is a usable candidate`
  The `outcome` is `no_candidates`.

A result that found nodes but had no cluster status reads `api endpoint discovery: cached 2 of 3 nodes of cluster 3c5e1b7d via pve1:8006 (no cluster status)`. That line is at Debug under `auto` and Warn under `on`, unless the nodes, the identity, or the outcome changed, or the last refresh failed, and then it is at Info.

**Diagnosis**

Discovery reached the cluster but cannot use what it found, so the pool keeps only the configured endpoints. The CPI derives each node's address from the seed's domain, so `pve1.dc1.example.com` yields `pve2.dc1.example.com`, and it keeps a node only when that name resolves. A seed that is an IP literal or sits in a public suffix has no domain to derive from. A standalone host has no peers to find. The next attempt comes in 24 hours when the result holds no nodes, and in an hour when it holds nodes.

**Fix**

For names that did not resolve, we add DNS records for the node names under the seed's domain, or we list the nodes in `pve.endpoints` ourselves. For a seed that is an IP or a public suffix, we set `pve.host` to a name inside the cluster's own domain, or we list the endpoints. A standalone host needs nothing.

### Discovery failed before it had a result

**Symptom**

```text
api endpoint discovery: no result through pve1:8006, because GET /nodes gave no usable node list; next attempt in 1h
```

The line carries `file`, `failure`, and `err` fields. It is at Info when the failure differs from the one stored, and otherwise at Debug under `auto` and Warn under `on`. The reason after "because" is one of these, and the `failure` field holds the matching value.

| Reason | `failure` |
|---|---|
| `GET /nodes gave no usable node list` | `nodes_unreadable` when the request failed, and `nodes_empty` when it listed no nodes |
| `a node name from GET /nodes is not a valid pve-node label` | `node_name_invalid` |
| `the cluster root CA could not be read` | `root_ca_unreadable` |
| `the discovery reads ran out of time` | `reads_timed_out` |
| `the seed endpoint cannot derive node names` or `the discovery reads failed` | `reads_failed` |

**Diagnosis**

The refresh started but a read failed, so the CPI recorded the failure and set the next attempt an hour out. The pool is unaffected. The cause is often a token without `Sys.Audit` on `/`, a slow or partitioned node, or a seed that answered the first request and then went away.

**Fix**

We read the `err` field, check the token's privileges against [PVE API Permissions](pve-api-permissions.md), and check the route to the seed. The CPI tries again on its own.

### A discovery refresh was skipped

**Symptom**

Each of these lines starts `api endpoint discovery:`, carries the fields named, and is at Debug under `auto` and Warn under `on`.

```text
api endpoint discovery: could not take the discover lock; skipping the refresh
api endpoint discovery: could not read the cache file; skipping the refresh
api endpoint discovery: the cache write failed before the reads; skipping the refresh
api endpoint discovery: the answering endpoint is not one of the configured endpoints; skipping the refresh
```

The first line carries `err`, the second and third carry `file` and `err`, and the fourth carries `endpoint`.

**Diagnosis**

The first three mean the cache directory misbehaved when the refresh began, because a lock could not be taken, the file could not be read, or the attempt could not be written. The `err` field says which operation failed, and an ownership or permission error points to the same causes as [Discovery is off for this call](#discovery-is-off-for-this-call). The fourth appears only after a defect in the CPI, because the endpoint that answered should always be one of the configured ones. We keep the log and report it as a bug.

**Fix**

For the first three we apply the fix of the directory entry above. When another CPI process holds the lock, the line is at Debug under both modes and means nothing.

### The stored discovery is dated ahead of the clock

**Symptom**

```text
api endpoint discovery: the stored discovery is dated ahead of the clock, so no attempt can be recorded; skipping the refresh until the clock reaches it
```

The line carries `file` and `ahead` fields. A variant reads `the stored discovery is dated more than 1h ahead of the clock, so the refresh runs without a recorded attempt`. Both are at Debug under `auto` and Warn under `on`.

**Diagnosis**

The stored discovery carries a time later than the Director's clock, which means the clock stepped back after the file was written. The CPI refuses to record an attempt against a future time. For a section dated ahead by more than 30 seconds and no more than an hour and 30 seconds, the refresh waits until the clock catches up. Beyond that, the refresh runs without recording its attempt, so it can run on every call until the clock is right.

**Fix**

We check the Director's time source. After the clock is correct the lines stop. To clear a section that is far in the future, we reset the cache.

### A discovery failure was not recorded

**Symptom**

```text
api endpoint discovery: no result through pve1:8006, because the cluster root CA could not be read; the failure was not recorded, so the attempt recorded before the reads stands, with reads_timed_out as its reason, and the next attempt is 1h after this refresh began
```

The line carries `file`, `failure`, and `err` fields, and `stored_failure` and `next_refresh_after` when an attempt stands. Other endings are `the attempt was not recorded, so the next call tries again` and `the failure was not recorded, because the stored discovery is dated ahead of the clock, so ...`. A related line begins `the reads answered, but the stored discovery is dated ahead of the clock, so no attempt can replace the reads_timed_out stored before the reads, which is not what happened`. All of them are at Debug under `auto` and Warn under `on`.

**Diagnosis**

A refresh failed, and then writing the failure failed too, because the cache write errored, the file lock wait ran out, or the clock puts the stored section in the future. The CPI recorded an attempt before the reads, with `reads_timed_out` as its reason, and that record stands, so the stored reason is not what happened. The next attempt is an hour after the refresh began, or the next call when no attempt was recorded.

**Fix**

We read the `err` field and treat the cause as in [Discovery is off for this call](#discovery-is-off-for-this-call) or [The stored discovery is dated ahead of the clock](#the-stored-discovery-is-dated-ahead-of-the-clock).

### The cache could not be written

**Symptom**

```text
api endpoint discovery: the cache write failed; the discovery result is dropped
endpoint cache lock wait expired; skipping the cache write
endpoint cache: the down mark could not be recorded
endpoint cache: the cold-start hint could not be recorded
```

The first line carries `file` and `err`. The second carries `file` and `wait`, and it has no colon after `endpoint cache`. For the HA profile cache it begins `HA profile cache lock wait expired` instead. The third carries `endpoint` and `err`. The fourth carries `node` and `err`. Each is at Debug under `auto` and Warn under `on`.

**Diagnosis**

The CPI had something to remember and could not write it. The first line means a discovery result was lost, so the next call discovers again. The second means another process held the cache file's lock for longer than the write may wait, which is one second, and the write was skipped. The third and fourth mean a down mark or a cold-start hint was lost, so another process may try a dead node first. None of them affects the call, because the cache only speeds up later calls. A lock wait that expires now and then is normal during a deploy burst, since many CPI processes share one file.

**Fix**

We act only when the line repeats on every call. Then we check the disk space and the directory's owner and mode with `pve-ops ha`, and we reset the cache if a stale lock holder is suspected.

### The pool refused the cached nodes

**Symptom**

```text
api endpoint discovery: the pool refused the cached nodes, so it starts from the configured endpoints
```

The line carries an `err` field. It is at Debug under `auto` and Warn under `on`.

**Diagnosis**

The cache held nodes, but the endpoint pool rejected them when it was built, for a reason the `err` field gives. The CPI dropped the cached nodes and started from the configured endpoints, so the call works. The next refresh replaces the cache.

**Fix**

We read the `err` field. When the line recurs after a refresh, we reset the cache.

### The cluster identity changed

**Symptom**

```text
endpoint cache: cluster identity changed from 3c5e1b7d to 91a0c4e2 through configured endpoint pve1:8006; with verify_ssl false this is refused, delete the cache file to accept it
```

The line is at Error, and it carries `file` and `outcome` fields. With `verify_ssl` true the text ends `with verify_ssl true the cached nodes and pins are replaced`. While a refused change stays in place, later calls log this Warn.

```text
endpoint cache: the cached cluster identity differs from the one the configured endpoints report and was refused because verify_ssl is false, so no cached nodes are used; delete the cache file to accept the new identity
```

**Diagnosis**

The two eight-character values are the stored and the observed identity of the cluster, taken from its root CA. The configured endpoints now answer for a cluster with a different root CA than the one the cache recorded. That happens legitimately when the cluster was rebuilt or its CA was replaced, and it can happen when something sits between the CPI and the cluster. With `verify_ssl` true the CPI trusts the verified chain, so it replaces the cached nodes and pins and logs the Error once per refresh that sees the change. With `verify_ssl` false the CPI cannot tell the two cases apart, so it keeps the old file, uses no cached nodes, and stops discovering until we decide.

**Fix**

We confirm whether the cluster's root CA was really replaced, for instance because we rebuilt the cluster or re-issued its CA. If it was, we delete the cache file as [Resetting the endpoint cache](operations.md#resetting-the-endpoint-cache) describes, and the next call records the new identity. If it did not, we treat it as a possible interception and look at the path between the Director and the cluster.

### A known node's pins changed

**Symptom**

```text
endpoint cache: the pin set of known node pve2 changed through configured endpoint pve1:8006; with verify_ssl false the stored pins stay, delete the cache file to accept the new ones
```

The line is at Warn and carries `file` and `outcome` fields. It appears only under `verify_ssl: false`. When several nodes changed, the text reads `known nodes pve2, pve3`.

**Diagnosis**

A node's certificate fingerprints in the new discovery differ from the stored ones. A certificate renewal does that. With `verify_ssl` false the CPI keeps the stored pins, because it cannot verify the new ones, so a discovered endpoint for that node fails its pin check and the pool skips it. The call is not affected while a configured endpoint works.

**Fix**

If we renewed the node's certificate, we delete the cache file as above. If we did not, we treat it as a possible interception.

### Background cache work failed or ran out of time at exit

**Symptom**

```text
endpoint cache: background worker panicked
endpoint cache: canceled background work still running at exit
```

The first line is at Error and carries `worker`, `panic`, and `stack` fields. The second carries `workers`, `started`, and `waited`, and it is at Warn only when a canceled worker served a config with an explicit `on`, and otherwise at Debug.

**Diagnosis**

The CPI waits up to 3 seconds at exit for the discovery refresh and the cache writes to finish. A panic is a defect, and the worker's stack is in the line. A canceled worker means a write was still running when the wait ended, so that result may not have been saved. The call was not affected, and the next call discovers again.

**Fix**

For a panic we keep the log and report it as a bug. For a canceled worker we do nothing unless it recurs, which suggests a slow disk or a slow cluster.

## Cluster not quorate

**Symptom**

Every GET-style read (`qm status`, `qm config`, `pvesh get ...`) keeps working normally, but every mutating call fails with a 5xx error containing one of two phrases. The mutating calls are `create_vm`, `create_disk`, `attach_disk`, `resize_disk`, `delete_vm`, and any other operation that writes to a VM or storage config.

```text
error writing config, cfs-lock failed - not quorate
```

or

```text
no quorum
```

**Cause**

PVE's cluster filesystem (`/etc/pve`, backed by pmxcfs) requires a quorate corosync cluster, meaning a strict majority of configured nodes that are reachable and agree on cluster state, before it will accept writes. When quorum is lost, `/etc/pve` becomes read-only cluster-wide. Two causes account for nearly all occurrences:

- **Node loss below majority**
  Enough nodes are powered off, rebooting, or network-partitioned that the surviving set no longer has more than half the configured votes. A 3-node cluster loses quorum the moment 2 nodes are unreachable; a 5-node cluster tolerates 2 node losses but not 3.

- **Corosync network trouble**
  The corosync ring network (a separate link from the PVE management network on well-configured clusters, but sometimes shared) is dropping packets, partitioned, or saturated, so nodes that are otherwise up cannot agree on membership.

**Diagnosis**

Quorum status is cluster-wide, so we can run this on any reachable node and read the same answer:

```bash
pvecm status
```

Look at the `Quorate` line (`Yes`/`No`) and the `Votequorum information` block: `Expected votes`, `Highest expected`, and `Total votes` show how many nodes the cluster currently sees versus how many it needs. `pvecm nodes` lists each node's corosync membership state individually, which helps distinguish "one node is down" from "the ring network is flapping and nodes are dropping in and out."

**Behavior**

The CPI classifies this condition as retriable and injects an operator hint into the error message (`` cluster has lost quorum; mutations are blocked until quorum returns — check `pvecm status` ``) so the raw 5xx is not left anonymous in task output. Quorum loss is a minutes-scale condition, since waiting for a node to reboot or a network partition to heal takes far longer than a worker-pool hiccup. The CPI therefore retries it on the storage-lock backoff curve (2 seconds → 30 seconds, 10 attempts, ±30% jitter) rather than the shorter transient-transport curve (1 second → 15 seconds, 8 attempts) used for ordinary 5xx errors. If quorum returns within that window, the retry succeeds transparently and the BOSH task shows no visible interruption beyond the added latency; if quorum does not return in time, the error escalates to the task log as a retriable failure (`Bosh::Clouds::VMCreationFailed` from `create_vm`, `Bosh::Clouds::CloudError` with `ok_to_retry: true` elsewhere) and recovery happens on the next deploy or task retry.

Some calls don't wait for that retry, because their work can only fail on a cluster without quorum and the reads they make first can take minutes against members that no longer answer. Each of them reads the cluster's status once, with a single attempt, and a status read that fails lets the call carry on as it did before.

- **`create_vm`**
  It returns a retriable error right away, whether or not the request pins a node with `target_node`. The call reads the cluster's status before it writes anything and skips the sweep of teardowns that earlier calls left behind. It returns the error once it has looked for a VM that an earlier attempt already built. The error names the node that answered, as in `create_vm: the cluster has lost quorum (the entry node pve3 does not report the cluster quorate), so no node can receive a VM; retry once 'pvecm status' reports the cluster quorate`. With several endpoints, a minority node that still answers reports the cluster without quorum while `pvecm status` on a majority node reports it quorate, so we check the named node first. The same status read also tells the call which members are offline. When `target_node` names one of them, the call fails right away with the retriable error `create_vm: target_node "pve3" is offline; bring the node online or remove target_node so placement can pick another node`, and it never reaches the VMID allocation, which would otherwise retry its reads on that node for close to a minute and then report a bare HTTP 595. When the configured `node` is the member that is offline, the read of the cluster identity starts on the node that answered the status, so it no longer spends its 30 seconds on a node that can't reply.

- **`delete_vm`**
  It defers before it reads the journal or any node, and it returns the deferral that an unknown HA state gives, with a reason that names the node that answered, such as `the entry node pve3 does not report the cluster quorate`. Quorum can also be lost after that check. When PVE then refuses the delete's cluster lock with `cfs-lock 'file-user_cfg' error: no quorum!`, the CPI knows that PVE never took the lock, so it returns the same deferral instead of an error that calls the lock's outcome unknown. That deferral names no node, because the delete read no status to learn it.

- **Guest listings and VM lookups**
  A call that must list every node's guests, or that looks for the node holding a VM, asks a member once when the entry node doesn't report the cluster quorate and lists that member offline. It doesn't wait out the full retry budget, which costs about 30 seconds per attempt against a member that is gone. The member still counts as unread, so the call still refuses, and the error ends by saying that the listing was not retried and that we should retry once `pvecm status` reports the cluster quorate. A member that cluster status lists online keeps the full retry budget.

- **Placement**
  Every node is rejected with `node not placeable (entry node does not report the cluster quorate)`, and placement doesn't list storage on a node that cluster status lists offline.

- **`pve-ops ha`**
  The doctor skips each per-node read on a node that cluster status lists offline, and it reports the read as `unchecked` with a reason that names the lost quorum. [Reading the cluster with `pve-ops ha`](operations.md#reading-the-cluster-with-pve-ops-ha) describes the skip.

**Fix**

To restore quorum, bring the missing node(s) back online or resolve the corosync network partition. No CPI-side action is needed or possible, because the CPI cannot restore cluster membership and can only wait for `/etc/pve` to become writable again. Once `pvecm status` reports `Quorate: Yes`, mutating operations resume automatically on the next CPI retry.

## PVE HA

**Symptom**

A deploy fails or a VM is not registered, and the message names a removed `pve.placement` key, a failed HA profile gate, a deferred `delete_vm`, or an HA resource in the `error` state.

**Cause**

Each message maps to one of four causes.

- **A removed key**
  The job properties set one of the nine `pve.placement` HA keys that the `pve.ha` block replaced. The job refuses to render with `the job properties set properties that were removed, and the CPI refuses to run with a feature silently switched off`, followed by the replacement for each key, and a cpi-config entry that carries a removed key fails the same way. The mapping is in the [changelog](../CHANGELOG.md).

- **A failed profile gate**
  The cluster has no quorum, has no fresh CRM master, or has configured votes that do not survive the loss of any one node. Other causes are too few online nodes, a token that lacks a privilege HA needs, or a PVE older than 9. With `pve.ha.mode` at `auto` the call carries on as observe-only and the log line names the first gap in `reason=`. With `managed` the call fails and lists every gap, and a `create_vm` fails before it clones or imports anything, so there is no VM to roll back.

- **A deferred delete**
  `delete_vm` found PVE HA fencing, recovering, or moving the VM, and it returned a retriable error that names the VM, its HA state, and its node's state.

- **An HA error state**
  PVE put the resource into `error` after a failed start or relocate, and it will not act on the resource until an operator clears the state.

**Diagnosis**

We run `pve-ops ha` against the cluster. It is read-only. It prints the profile line, the node states, the CPU migration domains, and the findings, which cover the CPI-owned HA resources and replication jobs. See [Reading the cluster with `pve-ops ha`](operations.md#reading-the-cluster-with-pve-ops-ha).

**Fix**

For a removed key, we replace it as the error says. For a failed gate, we fix the cluster or the token, and the profile is probed again on the next call. For a deferred delete, we follow [When `delete_vm` defers](operations.md#when-delete_vm-defers), and for a dead node we follow [the dead-node procedure](operations.md#the-dead-node-procedure). For an `error` resource, we follow [Clearing an HA error by hand](operations.md#clearing-an-ha-error-by-hand). [HA and Resurrection](ha-and-resurrection.md) explains the ownership model behind all four.

## A VM that PVE HA recovered is deleted and recreated

**Symptom**

After a node fails, `ha-manager status` shows the VM `started` on a surviving node, and a few minutes later the resurrector deletes it and creates a new VM with a new CID. The instance stays down far longer than the HA recovery took. `bosh tasks --recent` shows a `scan_and_fix` task whose first `delete_vm` deferred while the VM was in `fence` or `recovery`, followed by a `delete_vm` that succeeded and a `create_vm`.

**Cause**

The Director's `hm.intervals.agent_timeout` is shorter than the time PVE HA takes to fence the failed node and start the VM elsewhere. The watchdog resets a node about 60 seconds after it loses quorum, and the whole recovery takes about two to four minutes, while the default timeout is 60 seconds. The Health Monitor therefore reports the instance before the recovery ends. The CPI defers `delete_vm` during `fence` and `recovery`, but a retry that arrives after the VM is running again finds an ordinary VM and deletes it. The persistent disk stays safe on a parker, and the replacement attaches it, so the cost is downtime rather than data. In one test with the default timeout, the instance was down for about nine and a half minutes against about two and a half for the recovery alone.

**Fix**

We raise `hm.intervals.agent_timeout` above the HA recovery time, to 300 seconds, with an ops file on the Director manifest, and then redeploy the Director.

```yaml
- type: replace
  path: /instance_groups/name=bosh/properties/hm/intervals?/agent_timeout?
  value: 300
```

[HA and Resurrection](ha-and-resurrection.md#set-agent_timeout-above-the-ha-recovery-time) explains the timing.

This release no longer deletes a VM that PVE HA restarted after this CPI deferred its delete, because the delete first waits until the VM has run for five minutes, as [After PVE HA restarts the VM](ha-and-resurrection.md#after-pve-ha-restarts-the-vm) describes. The timeout cannot cover an outage that outlasts it, so the wait is what protects a VM whose node stayed down for longer than `agent_timeout`. When a VM is still replaced, either its agent did not answer within those five minutes or the deferral record was missing, and the `delete_vm` log says which. A log line that says `the HA recovery deferral could not be recorded` or `record is unreadable` points to the cache directory, which [the endpoint cache section](operations.md#resetting-the-endpoint-cache) and `pve-ops ha` check.

## A VM's HA pin leaves out a node that has returned

**Symptom**

`pve-ops ha` or `ha-manager rules config` shows a strict `bosh-na-<vmid>` pin that leaves out a node which is back online and healthy. PVE HA then never recovers or migrates the VM onto that node. The `create_vm` log for the VM holds the warning `create_vm: the VM's HA pin leaves out a node whose bridges could not be read`, which names the node and the bridge.

**Cause**

The node was down, or didn't answer, while `create_vm` wrote the pin. `create_vm` pins a VM only to nodes whose bridge lists show the VM's bridges, so a node it couldn't read was left out. That keeps the VM off a node that may lack its network.

**Fix**

We let the next `set_vm_metadata` or `reboot_vm` on the VM widen the pin, and any deploy that touches the instance sends one. That call reads each online node the pin leaves out and gives it back to the pin when the node lists the VM's bridges and shows the VM's storage as active. The call logs `widened the VM's strict pin to the nodes that now reach its storage and network` with the old and new nodes. When a node's storage or bridge keeps it out of the pin, the call's debug log names the node and the storage or bridge it was missing, and a warning reports a check that couldn't finish. The CPI never widens a pin that another Director owns, a pin that isn't strict, the pin of a `replicate` VM, or a pin whose recorded storages no longer match the VM's disks. [HA and Resurrection](ha-and-resurrection.md#placement-under-ha) explains the rule.

## `pve-ops ha` reports `aa_rule_full` or `aa_layout_drift` after an upgrade

**Symptom**

After an upgrade, `pve-ops ha` reports `aa_rule_full` as a problem or `aa_layout_drift` as advice for an anti-affinity group. The `aa_layout_drift` detail lists writes such as `update bosh-aa-<hash12> with vm:100,vm:101,vm:102`.

**Cause**

Older releases filled an anti-affinity rule up to the number of nodes its members may run on. This release holds a rule to one fewer member, so that every member keeps a free node while one node drains. A rule that an older release wrote stays as it is until the group is planned again, and until then the doctor sees a rule that is full and a layout that differs from the plan.

**Diagnosis**

We run `pve-ops ha --fix-anti-affinity --director-uuid <uuid>`. It is a dry run, and it lists each group with the writes the plan would make. [Fixing an anti-affinity layout](operations.md#fixing-an-anti-affinity-layout) shows the output.

**Fix**

The group's next `set_vm_metadata` or `delete_vm` rewrites it to the new layout, and any deploy that touches one of its instances sends one of those calls. To rewrite it now, we run `pve-ops ha --fix-anti-affinity --apply`, and we add `--group bosh-aa-<hash12>` to limit the run to one group. When the finding stays after that, the pattern may ask for a rule that holds as many members as its domain has nodes. We then either lower the pattern's demand or accept the advice with `drain_safe: false`, as [Anti-affinity patterns](ha-and-resurrection.md#anti-affinity-patterns) explains.

## `pve-ops ha` reports `aa_hold_lapsed`

**Symptom**

`pve-ops ha` reports the advice `aa_hold_lapsed` for an anti-affinity group. The text names the index, the rule or HA resource whose comment records the hold, and whether the hold expired or a member with its index took the place. The comment holds a field such as `hold=1.101@1795224057`.

**Cause**

A `delete_vm` records a hold on the place it frees, so that no other member moves into it before the recreate of the same index takes it back. A hold lasts 30 minutes. The write that adds the recreate to a rule drops the hold, so a hold stays behind only when that write could not drop it, or when no member with its index came back, as after a scale-down. A hold that stays behind keeps no place, and the plan treats the place as free.

**Diagnosis**

We run `pve-ops ha --fix-anti-affinity --director-uuid <uuid>`. Its dry run lists each lapsed hold as `drop the lapsed hold of index N from <carrier>`, next to any rule write the group needs.

**Fix**

Nothing needs to happen, because the group's next rule write drops the hold. To drop it now, we run `pve-ops ha --fix-anti-affinity --apply`, and we add `--group bosh-aa-<hash12>` to limit the run to one group.

## `pve-ops ha` reports `aa_pin_restore`

**Symptom**

`pve-ops ha` reports the advice `aa_pin_restore` for a member's pin, `bosh-na-<vmid>`. The pin has one priority on every node, and its comment holds a field such as `bosh-prio=pve1,pve2,pve3:2`, while the VM is in no anti-affinity rule.

**Cause**

A join flattens a member's pin, because PVE refuses several priorities for a VM in a resource-affinity rule, and the field records the priorities the pin had. The plan that takes the member out of its last rule writes them back. The field stays when that write failed, which the CPI logs as a warning, or when a live hold of the group defers the restore until the recreate the hold waits for has joined. The call that starts such a wait logs it once at Info, with the VM's `sid`, its `group`, and its `pin`, so a deferred restore shows in the task log of the delete that left the member in no rule.

**Diagnosis**

We run `pve-ops ha --fix-anti-affinity --director-uuid <uuid>`. Its dry run lists the write as `restore the priorities <nodes> on bosh-na-<vmid>`, or as `drop the priority record from bosh-na-<vmid>` with the reason when someone changed the pin after the join. A deferred restore isn't listed, and the advice says that a hold defers it.

**Fix**

The group's next rule write restores the pin. To restore it now, we run `pve-ops ha --fix-anti-affinity --apply`. When the warning in the CPI's log names a refused write, we fix its cause first, such as a missing permission.

## A VM could not join its anti-affinity group's rules

**Symptom**

The log of a `set_vm_metadata` call holds a warning that the VM could not join its anti-affinity group's rules. The call itself succeeds. Later, `pve-ops ha` shows the VM missing from the group's rules, for example as `anti_affinity_short` or `aa_layout_drift`.

**Cause**

A member joins its group's rules at `set_vm_metadata`, where the Director names its instance index. The rule write can fail for a reason such as a rules lock that stayed busy, a write that a sibling's write kept overtaking, a pin conflict, or a PVE error. The CPI logs the failure as a warning and never fails the call, whatever `pve.ha.mode` says, so the deploy goes on without the VM in a rule.

**Diagnosis**

We read the warning for the reason, then run `pve-ops ha --fix-anti-affinity --director-uuid <uuid>` to see what the plan would write.

**Fix**

The next `set_vm_metadata` or `delete_vm` of any member of the group tries again. To place the VM now, we run `pve-ops ha --fix-anti-affinity --apply`. When it fails again for the same reason, we clear that reason first, such as a strict pin that conflicts with another member's pin, as [HA and Resurrection](ha-and-resurrection.md#what-the-cpi-registers) explains.

## A VM moves to another node on its own

**Symptom**

A VM live-migrates to another node without a maintenance or a failure. The task list shows an HA migration that no one asked for, often right after a deploy, or a few seconds after we ran `ha-manager migrate` on the VM.

**Cause**

The VM's HA resource has `failback` on, and the VM ran on a node with a lower priority in its pin than another online node. The HA manager then moves the VM to the best node its rules allow on every round. Two cases cause this.

- **The first call after an upgrade**

  Releases before this change wrote `failback` off. The first `set_vm_metadata` or `reboot_vm` after the upgrade turns the flag on for a VM whose volumes all sit on shared storage, and any deploy that touches the instance sends such a call.

- **A manual migration**

  `ha-manager migrate` moved the VM to a node that its pin does not prefer, and the HA manager moved it back.

An anti-affinity rewrite can move a VM too. The first `set_vm_metadata` or `delete_vm` in a group after the upgrade rewrites the group's rules into the index layout. When the rewrite puts two members that run on the same node into one rule, the HA manager moves one of them to another node. Each group settles after its first rewrite.

**Diagnosis**

We run `ha-manager config` to read the resource's `failback` flag, which is on when the resource doesn't list it, and `ha-manager rules config` to read the priorities of its `bosh-na-<vmid>` pin. When the move followed a change to a `bosh-aa-<hash12>` rule that now names the VM and a member on the VM's old node, the rewrite caused it, and nothing more needs doing.

**Fix**

For an upgrade, we set `pve.ha.failback: false` before the upgrade, and we set it back to `true` or remove it during a maintenance window, so the moves happen while we watch. To move a VM for good, we give the target node the highest priority in its pin with `ha-manager rules set node-affinity bosh-na-<vmid> --nodes <target>:2,<other>:1`, and PVE moves the VM there by itself. A `failback` that we turn off by hand only lasts until the next `set_vm_metadata` or `reboot_vm`. [Failback](ha-and-resurrection.md#failback) explains the flag.

## A replicate VM's pin still names only its own node

**Symptom**

`pve-ops ha` reports `replica_awaiting_sync` for a `replicate` VM, or `ha-manager rules config` shows its strict `bosh-na-<vmid>` pin with only the VM's own node, some time after the deploy that created the VM. HA can't migrate the VM, and a node maintenance waits on it.

**Cause**

The pin names the partner only after the VM's replication job reports a sync that started more than five minutes after the last change to the VM's volumes, with no error, no failures, and every volume on the partner. `create_vm` doesn't wait for that sync, so the VM leaves the deploy on the narrow pin. The CPI widens such pins in a sweep after every successful call that takes the HA rules lock, and a `reboot_vm` or `set_vm_metadata` on the VM widens its own pin, but when no such call comes after the sync, nothing widens it.

**Diagnosis**

We read the advice. When it says the job `has not completed its first sync` or `has not completed a sync that started after the last volume change`, the VM is still waiting for a sync, and we check the job with `pvesr status` on the VM's node. When it says the job synced but the pin does not yet name the partner, the VM is ready. A dry run of the widening pass shows each VM with its reason.

```bash
sudo -u vcap /var/vcap/packages/pve_cpi/bin/pve-ops ha --widen-replicas --director-uuid <uuid>
```

At Debug, the CPI log also shows the sweep's reason for each VM it skipped, after the line prefix `replica widen sweep:`.

**Fix**

We run the same command with `--apply`, as [Widening replica pins after a deploy](operations.md#widening-replica-pins-after-a-deploy) describes, or we wait for the next call that takes the HA rules lock. A VM that the pass skips because another call holds it, because its locks took longer than its claim's lease on a busy cluster, because it is migrating or recovering, or because its HA resource is ignored keeps its pin until a later pass finds it settled. One sweep widens at most one pin, so after a deploy that adds many `replicate` VMs, the command with `--apply` widens the rest at once. A VM whose job is failing needs the job fixed first, as [Operations, PVE HA](operations.md#pve-ha) describes for `replica_job_failing`. A VM with two replication jobs that carry this Director's marker fails every pass, and the CPI log shows `the VM's pin cannot widen until an operator fixes its replication jobs` at Warn. The reason names both jobs, and the higher-numbered one is most likely a copy someone made by hand, because the CPI gives each VM one job with the lowest free number. We remove the extra job with `pvesr delete <job-id>` on the VM's node, and once PVE has removed it, the next pass widens the pin.

## A replicate VM's pin names one node but still carries its replica token

**Symptom**

`pve-ops ha` reports `replica_pin_unshaped` as advice for a `replicate` VM. The strict `bosh-na-<vmid>` pin names only one node, and its comment still holds a `bosh-replica=<node>` token. HA can't migrate the VM, and `pve-ops ha --widen-replicas` lists nothing for it.

**Cause**

The CPI never writes this shape. Every place where it narrows a pin to one node removes the token in the same write. Someone edited the pin's node list by hand, in the PVE UI or with `ha-manager rules set`, and left the comment alone. The widen sweep and the widening command look only for a pin that names its source node alone and has no token, so they skip this pin, and the token makes the doctor's recovery check read the VM as recoverable.

**Fix**

We remove the `bosh-replica=<node>` token from the pin's comment and leave the rest of the comment, including the Director's marker, as it is. Then we run `pve-ops ha --widen-replicas --apply`, as [Widening replica pins after a deploy](operations.md#widening-replica-pins-after-a-deploy) describes. The pass treats the pin as a new source-only pin, waits for a sync that started more than five minutes after the change it stamps, and then widens the pin.

## Removing the volume of a VM that no longer exists

**Symptom**

`pve-ops ha` reports `replica_gone_vm_volume` as advice for a volume. Its VMID falls in this Director's VM band, no guest in the cluster has that VMID, and its name follows the CPI's volume naming.

**Cause**

PVE purged a replicated VM's job when the VM went away, and it left the copy on the target node. A deletion can leave a volume the same way. The CPI and the doctor never remove a volume themselves. The doctor also read only the configs of the VMs it owns, so it can't rule out a VM that this Director does not own.

**Fix**

We run these steps by hand, in this order. First, we check the whole cluster from any node, with the volume name and the VMID from the finding.

```bash
grep -s -l -e '<volume name>' -e '<vmid>' /etc/pve/nodes/*/qemu-server/*.conf /etc/pve/nodes/*/lxc/*.conf
pvesh get /cluster/resources --type vm | grep -w <vmid>
pvesr list | grep -w <vmid>
```

The first two commands must print nothing. The first reads the configs of containers as well as VMs, and its `-s` keeps it quiet on a cluster that has no containers. The third lists only the jobs whose source is the node it runs on, so we run it on every node, and it must print nothing there too. A config that names the volume means some VM or container owns it, so we leave the volume alone.

Second, on the node that the finding names, we find the dataset and list its snapshots. The command `pvesm path` prints `/dev/zvol/` followed by the dataset, and every snapshot in the list should be a `__replicate_` snapshot.

```bash
pvesm path <volid>
zfs list -t snapshot -o name <dataset>
```

Third, on the same node, we free the volume. PVE normally removes the volume together with its `__replicate_` snapshot, so the next step is rarely needed.

```bash
pvesm free <volid>
```

Only if PVE refuses because snapshots remain, we destroy only this volume's `__replicate_` snapshots, one at a time, and run `pvesm free` again.

```bash
zfs destroy <dataset>@<snapshot>
pvesm free <volid>
```

The same check and removal for other orphan copies appear in [Removing orphan replicas](operations.md#removing-orphan-replicas).

## A rebalance refuses with exit 3

**Symptom**

`pve-ops ha rebalance` exits with 3, and its output shows a gate line that starts with `REFUSED:` and ends with `The run stopped, because the <gate> gate refused.`

**Cause**

The command moves VMs only on a calm cluster, and it checks its gates before the first move and again before every move. A gate refuses when `pve.ha.mode` is `off` or the HA profile doesn't let the CPI write HA state, when the cluster lacks quorum, when a node is offline, in maintenance, or unable to take work, when the HA manager has no master or its status is stale, when an HA service is migrating or relocating, when the allocation journal holds an open record, when a CPI lock is held or the CPI's token user runs a task, or when another rebalance holds the run lock `bosh-lock-ha-rebalance`. The journal gate also refuses `--apply` where the configured journal can't be read, such as on a bastion or as a user other than `vcap`.

**Diagnosis**

The `REFUSED:` line names what the gate saw, such as the node in maintenance, the services that are moving, the records that are open, or the locks and tasks that are active. A dry run whose gate refused still prints its plan, so we can read what the run would do once the gate clears.

**Fix**

We clear the cause and run the command again. A node still in maintenance needs its maintenance ended. A moving service or an active CPI task usually finishes on its own, so we wait until `bosh tasks` shows no task running and `ha-manager status` shows no service in `migrate` or `relocate`. An open journal record clears when the call that holds it finishes or a reconcile settles it. For the journal gate on a bastion, we run the command as `vcap` on the Director instead. A gate that refuses between moves leaves no move part way, because the run checks the gates only before a move starts.

## A rebalance left a move part way

**Symptom**

`pve-ops ha` reports the `rebalance_pending` problem for a VM, or `pve-ops ha rebalance --apply` exited with 1 and listed a move as `left part way`. The VM's HA resource carries `bosh-rebalance-to=<node>` in its comment, and its `failback` is off.

**Cause**

A rebalance writes the mark together with `failback` off before it migrates a VM, and it drops the mark once the move ends. A run that stops in between leaves the mark. That happens when the run gets an interrupt or SIGTERM during the migration or the settle wait, when the migration doesn't settle within `--settle-timeout`, when the VM settles on a node other than the target, or when the write that ends the move fails. The mark keeps `failback` off on purpose, so a `set_vm_metadata` or `reboot_vm` can't pull the VM back while the move is unfinished. The doctor reports the mark only while no rebalance holds the run lock, because a mark under a live run is a move in progress.

**Diagnosis**

The finding names the VM and the target node. `ha-manager status` shows where the VM runs now, and the rebalance's output names the cause of the stop.

**Fix**

We run the command the finding names, as `vcap` on the Director.

```bash
sudo -u vcap /var/vcap/packages/pve_cpi/bin/pve-ops ha rebalance --apply --director-uuid <uuid>
```

Before it plans anything new, the run handles each marked VM. It finishes the move of a VM that reached its target, which rewrites the pin when the move calls for it, restores `failback`, and drops the mark. It undoes the move of a VM that never left its node, which restores `failback` and drops the mark. A VM that PVE is still moving keeps its mark, and we run the command again once the move has settled. The output lists these under `Moves of an earlier run`. When a mark can't be cleared, the run exits with 1 and starts no new move, and we fix the cause it names and run the command again. A dry run shows what the run would do with each marked VM without changing anything.

## A drain refuses with the maintenance gate

**Symptom**

`pve-ops ha drain <node> --apply` exits with 3, and its output shows a `REFUSED:` gate line that says the HA manager doesn't report the node in maintenance, and names the command `ha-manager crm-command node-maintenance enable <node>`.

**Cause**

PVE has no API call that turns HA node maintenance on, so the CPI can't do it for us. The drain waits for PVE HA to move the VMs that can leave, and PVE moves nothing until the HA manager has the node in maintenance. A dry run reports the same line without refusing, so we can read the plan before maintenance starts. A maintenance marker in the node's notes alone doesn't satisfy the gate, because PVE moves nothing for it, and the refusal says so when the node carries one. The same exit code also comes from the rebalance's other gates, such as another node being offline or in maintenance, and a refusal of that kind names the node.

**Diagnosis**

The `REFUSED:` line names what the gate saw. `ha-manager status` on a PVE node shows the node's state, and it reads `maintenance` once the request has taken effect.

**Fix**

We run the command the refusal prints on a PVE node, wait a few seconds for the node's resource manager to enter maintenance, and run the drain again.

```bash
ha-manager crm-command node-maintenance enable <node>
```

A refusal that names another node means we must bring that node back online or out of maintenance first, because a rolling maintenance takes one node at a time. Only PVE HA maintenance on another node refuses. A node that carries the maintenance tag in its notes doesn't, because the HA manager doesn't read node notes and moves VMs to it, so the drain lists it among the nodes a VM can leave for and warns about it. [Draining and undraining a node with `pve-ops ha drain`](operations.md#draining-and-undraining-a-node-with-pve-ops-ha-drain) lists every gate.

## A VM that could leave stayed on the drained node

**Symptom**

`pve-ops ha drain <node> --apply` exits with 1, and its output says that a VM that could leave node `<node>` stayed past the settle timeout. The VM's line says that it leaves for one or more nodes, and its outcome is `failed`.

**Cause**

The rules say that another node can take the VM, yet PVE HA didn't move it within `--settle-timeout`. Something other than the rules is holding it. The usual causes are a migration that fails or stalls, a target node that lacks the memory or the storage for the VM, a VM with a mounted local ISO or a passthrough device that blocks live migration, and a cluster resource scheduler that keeps choosing a node that the rules forbid. A VM whose soft node-affinity rule puts only the drained node in its highest priority class doesn't end the run this way when such VMs are all that is left, because the drain then stops them, as [Draining and undraining a node with `pve-ops ha drain`](operations.md#draining-and-undraining-a-node-with-pve-ops-ha-drain) explains.

**Diagnosis**

The report names the nodes that could take the VM. `ha-manager status` shows whether the service is in `migrate`, `relocate`, or `error`, and the node's task list and the HA manager's log show why a migration failed.

```bash
ha-manager status
pvesh get /nodes/<node>/tasks --typefilter qmigrate
```

**Fix**

We clear the cause PVE reports, such as a blocking device or too little room on the targets, and run the drain again with `--apply`. The rerun waits again and stops whatever is still left, and it keeps the VMs that an earlier run stopped. When the VM is one that we can't move for a while, we stop it through HA ourselves, as [Node maintenance when a VM cannot leave the node](operations.md#node-maintenance-when-a-vm-cannot-leave-the-node) shows, and then run the drain.

## A drain or an undrain left a stop or a start part way

**Symptom**

`pve-ops ha drain --apply` or `pve-ops ha undrain --apply` exits with 1, and a VM's line shows the outcome `left_pending`, `busy`, or `failed`. The VM's HA resource carries `bosh-drain-stopped=<node>` in its comment, or it requests `stopped` or `started` without the state we expected.

**Cause**

The commands write each VM's HA state and token in one write, and they wait for PVE HA to carry out the change. A run can end before that. A `left_pending` VM had not finished stopping or starting when the settle timeout ran out, so PVE is still working and the token stays. A `busy` VM had a journal record or a VMID claim that another call held, so the run didn't write, and it left the VM running with no token. A `failed` VM had a write that failed, or the HA manager reports it in `error`. An interrupt or a crash leaves each VM either stopped with its token or started without it, because the token and the state change together.

**Diagnosis**

The output names each VM and its outcome, and the line ends with the error for a failed VM. `ha-manager status` shows the VM's current state, and `pve-ops ha` shows the resource's comment.

**Fix**

We run the same command again with `--apply`. A drain rerun lists the VMs that an earlier drain stopped, waits for any stop that PVE still carries out, and stops what is left. An undrain rerun starts what is left, waits, and runs the rebalance. A busy VM clears once the call that holds it finishes. A VM in `error` needs the cause fixed first, and PVE accepts only `disabled` for a resource in that state, so we follow the recovery that [Operations, PVE HA](operations.md#pve-ha) describes before the rerun. A VM that we started or stopped by hand keeps its token until an undrain drops it, which is harmless.

## An undrain refuses because the node is still in maintenance or its notes carry the tag

**Symptom**

`pve-ops ha undrain <node> --apply` exits with 3, and its output shows a `REFUSED:` gate line that says either that the node is still in HA maintenance, with the command `ha-manager crm-command node-maintenance disable <node>`, or that the node's notes still carry a maintenance tag and the tag has to come out of the notes first. A third form says that the node's notes could not be read, and it names the error.

**Cause**

The undrain starts VMs that the drain stopped and then lets the rebalance place VMs, and it does neither on a node that PVE still treats as in maintenance. The CPI also places nothing on a node whose notes carry a `tags:` line with one of the tags in `pve.placement.maintenance_node_tags`, so that line keeps the gate shut as well as HA maintenance does. We remove the line, or the tag from it, in the node's Notes panel in the web interface, and we keep the rest of the notes. When the gate can't read the notes, it can't tell whether the line is still there, so it refuses rather than start VMs on a node we may have marked. The gate checks all three, and a dry run reports the state without refusing.

**Diagnosis**

The `REFUSED:` line says which of the three holds. `ha-manager status` shows whether the node is still in maintenance, and the CPI's `pve.placement.maintenance_node_tags` property names the tags that count when they appear on a `tags:` line in the node's notes.

**Fix**

For HA maintenance, we run the command that the refusal prints on a PVE node, wait for the node to leave maintenance, and run the undrain again.

```bash
ha-manager crm-command node-maintenance disable <node>
```

For a tag, we remove it from the node and run the undrain again. For notes that couldn't be read, we check that the node answers, for example with `pvesh get /nodes/<node>/config`, and run the undrain again once it does. Nothing was left part way, because the gate refuses before the first write.

## The CPI still places VMs on a node whose notes mention the maintenance tag

**Symptom**

New VMs land on a node whose Notes panel mentions `maintenance`, and the CPI log carries a warning that says a line in the node's notes looks like a maintenance marker but is not one. The warning names the node and the line.

**Cause**

The CPI takes a node out of placement only for a line that starts with the key `tags:` and lists a tag from `pve.placement.maintenance_node_tags`. A Markdown list item such as `- tags: maintenance`, bold text such as `**tags:** maintenance`, a heading, a quote, and a form such as `tags = maintenance` don't start with the key, so they do nothing. The CPI warns about such a line on every `create_vm` while it names a configured tag, because we most likely meant it as the marker.

**Diagnosis**

The warning's `line` field shows the text the CPI read, and `pve-ops ha` reports the same line as `notes_marker_near_miss` advice, so we can find it without a create. We compare it with the marker form in [Operations](operations.md), and `pvesh get /nodes/<node>/config --output-format json` shows the whole notes as PVE stores them.

**Fix**

We rewrite the line as `tags: maintenance` at the start of its own line in the node's Notes panel, and we keep the rest of the notes. The next `create_vm` leaves the node out and logs no warning.

## Task timeouts

**Symptom**

```text
AwaitTask <upid>: context canceled
```

or a PVE task that does not complete within the CPI's deadline.

**Behavior**

The inner per-call PVE task poll uses fixed deadlines: 300 seconds for standard operations and 600 seconds for stemcell and VM disk import. These inner deadlines are not operator-configurable. The outer per-method deadline envelope is configurable via `pve.operation_timeout.*`. When `pve.operation_timeout.enabled` is `true`, each CPI method runs under a context deadline sized by its class (`create_sec`, `delete_sec`, `query_sec`, or `default_sec`). See [Operation Timeouts](configuration.md#operation-timeouts) for the full property reference.

**Diagnosis**

Inspect running PVE tasks to see whether the underlying operation is still in progress:

```bash
pvesh get /nodes/<node>/tasks | jq '.[] | select(.status == "running")'
pvesh get /nodes/<node>/tasks/<upid>/log
```

For slow storage, check I/O utilization:

```bash
iostat -xz 2 5
```

**Fix**

If the storage is consistently slow, move `stemcell_storage` to faster media (local SSD). For chronically undersized storage I/O, see [PVE Host Tuning](pve-host-tuning.md). For detailed task inspection commands, see the [Operations Runbook](operations.md).

## Configuration knobs affecting failure behavior

These properties control how the CPI behaves when it encounters the failure classes above. Storage-lock retries (10 attempts) and transient-transport retries (8 attempts) are built into the SDK and are not operator-configurable. The SDK client timeout (30 minutes) is also fixed.

| Property | Default | Effect |
|---|---|---|
| `pve.reboot_timeout` | `60s` | How long PVE waits for the guest to shut down during a soft reboot |
| `pve.reboot_mode` | `soft` | `soft` uses ACPI shutdown; `hard` forces power off |
| `pve.allow_disk_ops_with_snapshots` | `false` | When `true`, bypasses the snapshot guard on attach, detach, and resize |
| `pve.require_snapshot_check_pass` | `false` | When `false`, the CPI proceeds (with a warning) if the snapshot-check API call fails; when `true`, any API failure on the snapshot check is a hard error |
| `pve.vmid_range_start` | `100` | Lower bound of the VMID range the CPI allocates from |
| `pve.vmid_range_end` | `8999` | Upper bound of the VMID range the CPI allocates from |
| `pve.log_level` | `info` | Log verbosity: `debug`, `info`, `warn`, or `error` |

## Interpreting retry log lines

Use these patterns to distinguish normal retry noise from actionable failures.

| Log pattern | Meaning | Action |
|---|---|---|
| `pve: storage lock timeout, retrying op=<op> attempt=N max_attempts=10` | Storage lock contention, CPI is retrying | Watch trend; if `attempt` > 5 routinely, split storages or throttle deploys |
| `pve: transient transport fault, retrying` | `pvedaemon` worker recycled mid-request | If frequent, raise `MAX_WORKERS`; see [PVE Host Tuning](pve-host-tuning.md) |
| `"type":"Bosh::Clouds::VMCreationFailed","ok_to_retry":true` | Transient `create_vm` failure, director retries the create | No action unless retries routinely exhaust |
| `"type":"Bosh::Clouds::CloudError","ok_to_retry":true` | Transient fault from a method the director does not retry | Retry the deploy; investigate if frequent |
| `"type":"Bosh::Clouds::CloudError","ok_to_retry":false` | Terminal failure, operator action required | Read the `message` field and consult the relevant section above |

## Multi-storage allocation requires reconciliation

Use the allocation UUID in the error to inspect the retained journal and the actual PVE resources. A missing task response does not establish that the mutation failed, so preserve the record, the VM marker, the disk provenance, and the historical backing while we reconcile the outcome. When `attach_disk`, `detach_disk`, or `delete_disk` returns this error, running the same call again audits the disk afresh and heals the record once its steps are settled, so a rerun of the deploy, or for the `delete_disk` of an orphaned disk the Director's next scheduled orphan cleanup, is the first thing we try.

A changed caller request conflicts with the active VM generation. A changed global strategy on its own does not create a replacement generation, though a more restrictive boundary can block the mutations that remain. Operating on an existing disk CID should never require restoring an unrelated set that is unavailable.

If an audit reports incomplete visibility, check the propagated `VM.Audit` and `Datastore.Audit` privileges, the image-access grants, and the ACL inventory access described in [PVE API permissions](pve-api-permissions.md#multi-storage-audit-visibility). When PVE has filtered a listing by permission, that listing cannot prove that historical resources are absent.

### Choose the command for the record

We choose the command by what the record still owns, and `storage-journal audit --summary` shows us that. It prints a `record:` line for each record that needs an operator, and under it one `evidence:` line for each volume, VM, or parker that still carries the allocation.

```text
record: id=65a2e32a-0ec7-4dd8-bfc3-8ba70f2dfcf3 kind=disk state=reconciliation_required charging=true cid=pvz-H4sIAAAAAAAC_zTMXW6DMBAE4LvMs7cF8xd8m_WutyAFnNo0fYi4e0WrPs030mheeCJgt0rrxh-pBt-3s39_bvQLirkuZKqTyjAP3ciR-5H4fs9C48A-dZ6pSTJRr3qjaNLRLfLUmFcT694-JX97OGwIL-THUa_UtQoXRUDe4bDmYymJr97CodY_nQ68y5ILwlG-koMh4P9vvTbxoRQTjyzz1HPTWvKM8_wZAIdmclDVAAAA reason="outcome requires reconciliation at lifecycle attach_disk Pool.CreatePool"
evidence: allocation=65a2e32a-0ec7-4dd8-bfc3-8ba70f2dfcf3 kind=disk volume=nfs-images:24192/vm-24192-bosh-fdd7dc59536aba46-alloc-65a2e32a-0ec7-4dd8-bfc3-8ba70f2dfcf3.qcow2 node=lab-pmx-0 holder_vmid=90372
```

The record line gives the `state` and the full `cid`, which is `none` when the allocation never returned one. The evidence lines tell us whether the resources are still where the record says. A record in `ready_to_return`, `adopted`, `cleaned`, or `deleted` that is not charging needs nothing from us, so the summary leaves it out.

| The record | What PVE still holds for it | What we run |
|---|---|---|
| A disk in `reconciliation_required` that still has its CID | Its volume, where the record says it is | `adopt` with the CID from the audit, and a rerun of the deploy that failed. A rerun keeps using the disk only when the Director already had it active on the instance before that deploy, as [Records left behind by the old lock bug](#records-left-behind-by-the-old-lock-bug) explains |
| A disk whose only unsettled step is a planned configuration write of `attach_disk`, `detach_disk`, `delete_disk`, or `delete_vm` with no task | Its volume, with its serial, in a drive slot of the VM the step targets | `adopt` with `--previous-writer-fenced` and `--remote-tasks-settled`, as described below the table |
| A disk whose only unsettled step is a planned configuration write of `detach_disk` or `delete_vm` that deleted its drive slot while moving it to a parker | Its volume in no drive slot, and the parker's record of the transfer | The disk's next `attach_disk`, `detach_disk`, or `delete_disk`, or a rerun of `delete_vm` on the VM, as described below the table |
| An allocation that never returned a CID | Resources we intend to remove | `cleanup` |
| Any allocation | Nothing, and the audit shows no evidence for it | `finalize-cleanup` |

`adopt` is the safe first step whenever the Director still uses the disk, because it changes nothing on PVE. It accepts a record in `ready_to_return` or a disk in `reconciliation_required`, and for any other state, or for a CID that differs from the record's, it refuses with `adoption requires a ready_to_return record, or a disk in reconciliation_required, with the exact CID`. The one exception is a disk call that stopped with its record `planned` or `observed`, which the attested `adopt` in the next paragraphs settles. When a step is still unsettled, it refuses and names that step, for example `allocation has unsettled mutation evidence; step attempt-0-step-7 (lifecycle_attach_disk_Pool_CreatePool) is planned; ...`. [Record adoption or completed cleanup](storage-journal-operations.md#record-adoption-or-completed-cleanup) says which steps count as settled. A planned step that is not a lock step needs the investigation that [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority) describes, apart from the configuration write in the next paragraph, and `cleanup` deletes what the allocation owns, so we never use it on a disk the Director still holds.

`attach_disk` can stop after it plans a configuration write on the disk's new VM and before that write reaches PVE, such as the write of that VM's provenance entry for the disk. The disk's record then stays `planned`, with the reason `lifecycle attach_disk admitted; completion pending`, and the write stays planned with the kind `lifecycle_attach_disk_Nodes_UpdateQemuConfig`. Nothing on PVE lets a readback settle that write. `attach_disk`, `detach_disk`, and `delete_vm` refuse the disk and name the step, and a plain `adopt` refuses it too. The configuration writes that `detach_disk` and `delete_disk` plan can be left the same way, with the kinds `lifecycle_detach_disk_Nodes_UpdateQemuConfig` and `lifecycle_delete_disk_Nodes_UpdateQemuConfig`. The disk preservation inside `delete_vm`, which `create_vm`'s rollback and `storage-journal cleanup` of a VM also run, can leave a write planned the same way on the VM it deletes, such as the rewrite of the VM's provenance entry after the VM moved to another node. That record keeps the reason `lifecycle delete_vm.preserve_disk admitted; completion pending`, and its write has the kind `lifecycle_delete_vm.preserve_disk_Nodes_UpdateQemuConfig`. When `detach_disk` or that preservation stopped after PVE removed the disk from the VM's drive slot, on its way to a parker, the disk is no longer in that slot and the parker keeps a record of the transfer, so `adopt` refuses with `found a transfer of it to parker N still in flight`. We don't need `adopt` there. The disk's next `attach_disk`, `detach_disk`, or `delete_disk`, or a rerun of `delete_vm` on the VM, reads the VM back, settles the step once no slot there names the volume, finishes the transfer under the disk's allocation lock, and then does its own work. A rerun of `delete_vm` passes over a transfer that has already landed, and it destroys the VM only after the disk reads back on its parker. When it can't read the parkers' records or can't resolve the disk, it refuses with a retriable error, unless the cause is one that won't pass on its own. When a snapshot of the VM still names the disk's volume, it refuses with the permanent error that [A snapshot blocks a disk's deferred park](#a-snapshot-blocks-a-disks-deferred-park) describes. When the disk doesn't land on its parker, it refuses permanently and names the disk, the parker, and the disk's allocation. In each case it destroys nothing. In every other case we settle the step and keep the disk with an `adopt` that carries both attestations:

```sh
cpi storage-journal adopt \
  --config /path/to/cpi.json \
  --allocation-id ALLOCATION_UUID \
  --expected-cid EXACT_RECORDED_CID \
  --decision-id incident-1234-adoption \
  --previous-writer-fenced \
  --remote-tasks-settled
```

`--previous-writer-fenced` asserts that nothing is still acting on the disk or the VM, which means that no Director task and no CPI process is working on either. We check it by confirming that `bosh tasks` lists no running task for the deployment and that no `cpi` process is running on the Director VM. `--remote-tasks-settled` asserts that every request the stopped process sent to PVE has finished, including any request whose answer was lost, so the write can't land after the command reads the VM back. A configuration write like this one is a synchronous request that starts no PVE task, so no task list can show it. We still check `pvesh get /nodes/<node>/tasks --vmid <vmid> --source active` on the step's node, or the task list of the PVE GUI, and confirm that neither shows a running task for the VM, because that catches a migration or a disk move. For the write itself, we pass the flag only once a minute or more has gone by since the CPI process ended, because a configuration write that is still waiting shows up in no list and only time settles it. We also confirm that `qm config <vmid>` on the step's node shows no `lock:` line, because a line like that would mean that a backup, migration, or snapshot still holds the VM, and a hand-run `qm` command that still holds it may show one too. We keep what we checked under the decision reference.

The command settles the step only when its kind is one of those four, it has no PVE task, it charges nothing, and it isn't a parker protection write, and when a fresh readback shows the disk's volume, with its `bpd-` serial, in a drive slot of the VM the step targets, on the step's node. It takes the record in `reconciliation_required`, or in `planned` or `observed` when the disk call that planned the step stopped and left it there, and only with the exact CID. It runs the audit gate and checks the disk's ownership before it saves the settlement, so when either refuses, the journal stays as it was. It then marks the step observed, moves a record that a stopped call left `planned` or `observed` to `reconciliation_required` in the same save, and adopts the record. Both saves write only the journal, so nothing on PVE changes. The VM still lacks the disk's provenance entry afterward. The next `delete_vm` writes that entry, parks the disk, and destroys the VM, and the next `attach_disk` or `detach_disk` writes it and carries on as usual. When a condition fails, the command settles nothing and adds that condition to its refusal, as in `rerun adopt with --remote-tasks-settled once both hold` or `adopt read VM 777 on node pve01 back, and no drive slot there carries the disk's serial bpd-1cc4502411a6c767`. When the journal refuses the save that adopts the record after the settlement was saved, the command says that it settled the step and saved the record in `reconciliation_required`, and the next `attach_disk`, `detach_disk`, or `delete_vm` writes the entry and goes on from there. A command that stops between those two saves leaves the same record. For a record that a stopped call left `planned` or `observed`, a rerun of the same attested `adopt` reads the VM back again and finishes the adoption, and the next `attach_disk`, `detach_disk`, or `delete_vm` also heals the record if we skip the rerun. Apart from the transfer that the next disk call finishes, only `adopt` settles such a write while it keeps the disk. `finalize-cleanup` never settles it, and `cleanup` never settles the one that `delete_vm` plans. `cleanup` does settle the ones that `attach_disk`, `detach_disk`, and `delete_disk` plan, but it then deletes what the allocation owns, so we never use it on a disk the Director still holds.

The disk operations and `delete_vm` refuse an unsettled record in two more ways, and the word at the front of the refusal tells us which. When every lock step and parker protection write is settled and some other step is still unsettled, each of `attach_disk`, `detach_disk`, and `delete_disk` puts its own name at the front of the refusal, as in `attach_disk has unresolved mutation evidence; step attempt-0-step-4 (lifecycle_attach_disk_Nodes_UpdateQemuConfig) is planned`. `delete_vm` puts `cleanup` there, as in `cleanup has unresolved mutation evidence; step attempt-0-step-7 (lifecycle_delete_vm_retain_ephemeral_Nodes_CreateQemuMoveDisk) is planned`, and `storage-journal cleanup` refuses the same step inside its decision line, as in `allocation decision refused (cleanup_pending_mutation_settlement: cleanup refuses unresolved allocation or asynchronous mutation; step attempt-0-step-7 (lifecycle_delete_vm_retain_ephemeral_Nodes_CreateQemuMoveDisk) is planned); inspect settled outcome, identity and audit evidence`. No readback can settle a step like that, so it needs the same investigation as the `adopt` refusal above, unless it is a planned configuration write of `attach_disk`, `detach_disk`, `delete_disk`, or `delete_vm` with no task, which the attested `adopt` above settles. A planned move step on a persistent disk's record is the one exception. The CPI settles it once it proves the move never started, and until then the refusal adds `its move could not be settled as never started because` and the check that failed, as [delete_vm refuses to destroy VM with attached unused disks](#delete_vm-refuses-to-destroy-vm-with-attached-unused-disks) describes.

When a lock step or a parker protection write is still planned because the CPI could not read it back, a disk operation's refusal opens with `lifecycle` instead. It names the first unsettled step of the record, which can be a step that no readback settles, and when that first step is the lock step, it says which read failed and why, as in `lifecycle has unresolved mutation evidence; step attempt-0-step-7 (lifecycle_attach_disk_Pool_CreatePool) is planned; its lock sentinel could not be settled because PVE did not answer exactly for sentinel bosh-lock-vm-90372 (<description>)`. The sentinel it names is the first one in the record whose read failed, which is not always the lock step's own target. `delete_vm` keeps `cleanup` at the front in that case and adds the same reason, as in `cleanup has unresolved mutation evidence; step attempt-0-step-2 (vm.Pool.CreatePool) is planned; its lock sentinel could not be settled because PVE did not answer exactly for sentinel bosh-lock-vm-777 (<description>)`, and `storage-journal cleanup` gives the same step and reason inside its decision line. The description says what PVE sent back, such as an HTTP status with PVE's own message. A lock step is harmless, so once PVE answers that read cleanly again, the next call settles it and carries on, and if a step that no readback can settle is still there, that call refuses with its own name as above. For `attach_disk` or `detach_disk`, that next call comes from a rerun of the deploy, and for `delete_disk` it comes from the Director's next pass of orphan cleanup. For `delete_vm` it comes from a rerun of the deploy, or, for a VM that a deploy orphaned, from the Director's orphaned-VM cleanup, which retries the delete on its own schedule.

### Records left behind by the old lock bug

A CPI from 0.6.0 through 0.8.0 also left records here whenever two requests contended for one parker. In a deploy, the call that failed was an `attach_disk` or a `detach_disk`, and the deploy failed with `requires reconciliation at lifecycle attach_disk Pool.CreatePool` or with the same text for `detach_disk`. A `delete_disk` could fail the same way, but only during orphan cleanup, because a deploy never deletes a persistent disk and orphans it instead. Every step of such a record is observed except the last one, a planned lock step named `lifecycle_<operation>_Pool_CreatePool`. Its `bosh-lock-` pool is usually gone by the time we look, but another request may hold it again, and the step settles in either case. A fixed CPI settles that step with a fresh read of the lock pool for each VM that the steps of the record's active attempt target, which for a parked disk includes its parker. It does that in whichever call touches the record next, whether that is a rerun `attach_disk` or `detach_disk`, a `delete_disk`, `adopt`, or `cleanup`.

The Director retries only `create_vm` within a task, so a failed `attach_disk` or `detach_disk` stays failed until we rerun the deploy, which reissues the call. A failed `delete_disk` needs nothing from us, and that is good news for the orphans the old bug left behind. The Director keeps an orphan on its list when `delete_disk` fails, and its scheduled orphan cleanup calls `delete_disk` again every 30 minutes for each orphan older than `director.disks.max_orphaned_age_in_days`. Once a fixed CPI is in place, the next of those calls settles the lock step and deletes the orphan with no action from us. A `bosh -d <deployment> delete-disk <cid>` that failed the same way can be run again to remove the orphan sooner.

What a rerun deploy does with our disk depends on whether the Director already had that disk active on the instance before the deploy that failed.

- The disk was already active on the instance

  This covers a disk the deploy was moving to a recreated VM and a disk it was detaching. The rerun issues the same call for the same disk, and it completes against that disk whether or not we adopted it first. Anything the earlier attempt had already written, such as drive-option overrides on the receiving VM, is written again in place. When the deploy was detaching the old disk after a migration, the rerun finishes that detach and then orphans the disk as the Director intended.

- The disk was new in the deploy that failed

  This covers the most common case, which is the first attach of a disk that the same deploy created for a new instance, a scale-out, or a persistent disk added to an instance group. It also covers a change to a disk's size or cloud properties while `director.enable_cpi_resize_disk` and `director.enable_cpi_update_disk` are off, as they are by default, because the Director then migrates the data to a new disk. In every one of these cases, the Director created a new disk, and the attach that failed was that disk's first. The Director's model still holds that disk as inactive, so the rerun does not reuse it. The rerun creates another new disk, attaches that one, calls `detach_disk` on ours, and orphans it. Nothing is lost, because the failed attempt never wrote data to our disk. That `detach_disk` settles the lock step and returns the record to `ready_to_return`, so the record stops charging capacity before the disk is even orphaned. Adopting the disk helps only between the failure and the rerun, when it stops the record charging capacity early. After the rerun, `bosh disks --orphaned` lists our disk, and the Director's scheduled orphan cleanup deletes it after five days by default, while `bosh -d <deployment> delete-disk <cid>` removes it sooner.

With `director.enable_cpi_resize_disk` on, the Director resizes the disk in place instead, so the disk was already active on the instance, and the rerun resizes and attaches that same disk again.

A `create_disk` that failed the same way reports `requires reconciliation at persistent parker completion` and never returned a CID, so its record takes `cleanup`, which settles the lock step before it judges the evidence. Until that `cleanup` runs, the record keeps charging its planned size against capacity, and `storage-journal audit --summary` prints it with `charging=true` on its `record:` line, so when a create is refused for capacity we did not expect, this record is the first place we look. For a `create_disk` record, the record names no parker VMID for its lock step, so that read goes to `bosh-lock-vm-<vmid>`, where `<vmid>` is the number in the new volume's name, `vm-<vmid>-...`. That number comes from the persistent-disk VMID band, which never overlaps the parker band. When the park had to create its parker first, the record also holds that parker's create step, so the CPI reads the parker's lock pool as well, and any exact answer from either read settles the step.

### A parker lock wait runs out

A persistent disk on a parker can also end up here after a lock wait runs out. When several requests move disks into or out of the same parker at once, they all wait for that parker's lock, and the error from a wait that runs out reads `timed out after 3m55s waiting for lock "bosh-lock-vm-<parker>"`. Every disk on a parker shares that one lock, and every CPI call that takes it waits the same 235 seconds, whether or not its disk has a journal record. That covers `attach_disk`, `detach_disk`, and `delete_disk`, the park in `create_disk`, the disk attach in `create_vm`, the disk preservation in `delete_vm`, and a `resize_disk`, `snapshot_disk`, `update_disk`, or `set_disk_metadata` that finishes an interrupted transfer. A call's own time limit still ends the wait early, because the CPI gives up 15 seconds before that limit so it has time to finish the call. The one exception is the sweep of unfinished teardowns that runs at the start of `create_vm` and `delete_vm`. It waits only 15 seconds for a busy parker, and it waits only 15 seconds for the transfer lock of a stable-ID disk it moves. The VM it was tearing down stays queued for the next sweep. One busy parker or disk therefore costs the call that runs the sweep seconds rather than minutes. A sweep that meets several of them can still hold that call up until the sweep's own budget runs out, which is four minutes or half of the call's remaining time, whichever is shorter. The common way to queue many requests on one parker is `bosh clean-up --all`. The Director deletes all of its orphaned disks in parallel, and every orphan parked on the same parker waits for that parker's lock. An older CPI waited only 15 seconds for a disk without a journal record, which failed most of those deletes with `cluster lock acquire timed out` until we ran the clean-up again. The lock keeps no queue. Each waiting request checks the lock about once a second, and whichever request checks first after the holder leaves takes it next, so the order isn't first come, first served. While another request holds the lock, a waiting request only reads its pool and doesn't try to create it, so a long queue doesn't slow the cluster's other pool and user changes. Every other CPI lock that lives in a PVE pool waits the same way, which covers the VMID claims and locks, the HA rules and anti-affinity locks, and a disk's transfer lock. The 235-second wait is one budget for the whole queue rather than a fresh allowance for each holder, so how many requests one wait covers depends on how long each holder keeps the lock, and any request in a long queue can run out, even one that arrived early. An `attach_disk` that narrows an HA-managed VM's pin waits for the lock while the VM's HA resource is `ignored`, so PVE HA won't recover that VM from a node failure during the wait, as [HA and Resurrection](ha-and-resurrection.md) describes under `attach_disk`. A disk without a journal record leaves no record behind when its wait runs out. An `attach_disk` or `delete_disk` of such a disk has changed nothing by then, so rerunning the task repeats the call. A `detach_disk` of a disk without a stable ID has already taken the disk off the VM before it waits, so the disk sits on neither the VM nor a parker until the rerun's `detach_disk` parks it. The 235-second figure holds on the shipped retry settings. When `pve.retry` lengthens the retry curves, the parker's lock and the wait for it grow by the same amount, so the error names a longer wait. A request that confirms its claim on the lock so late that too little of the claim is left for its work gives the claim up without touching the disk. When it could delete that claim, it takes a fresh claim at once, but only if that claim can still be created and confirmed before the wait runs out and would then leave the protection window the time it needs before the call's time limit, less the 15 seconds the CPI keeps for finishing the call. A call with no time limit never has that time inside a parker lock's wait, so a CPI call running with `pve.operation_timeout` off gives up instead, while a `storage-journal cleanup` or a call under `pve.operation_timeout` takes the fresh claim when its time limit leaves that much. In every other case the request fails with a retriable `confirmed lock "bosh-lock-vm-<parker>" too late to use it` error, which we handle the same way as a wait that ran out, and a `storage-journal cleanup` reports it as a parker lock that was not taken before the disk moved. An `attach_disk`, `detach_disk`, or `delete_disk` that had changed nothing before its wait ran out puts the allocation back as it was before it fails. A `storage-journal cleanup` of a disk does the same, so we rerun it once the other request's window closes, and the CLI gives `cleanup` long enough for a full wait and for its own window after that. The CLI applies `pve.retry` from the config it loads, so its wait and that time limit follow the CPI's. The drive-option override note that the CPI writes onto the receiving VM before the wait does not count as a disk mutation, because the note plays no part in deciding where the disk is. A cross-node attach that had to create a mover VM or park the disk before its wait still ends in `reconciliation_required`, and we recover it with the ordered steps below. The Director retries only `create_vm` within a task, so a timed-out `attach_disk` or `detach_disk` fails the deploy task, and rerunning the deploy reissues the call against the restored record. The Director doesn't retry a timed-out `delete_disk` either, so the `bosh clean-up` or `bosh delete-disk` task that sent it fails. The disk stays on the Director's list of orphaned disks, though, and the next `bosh clean-up --all` tries the delete again. The Director's scheduled orphan cleanup also calls `delete_disk` again every 30 minutes for each orphan older than `director.disks.max_orphaned_age_in_days`, so a failed delete needs nothing from us unless we want the disk gone sooner.

A large `bosh clean-up --all` that runs during a deploy can fail that deploy. The deploy's `attach_disk` and `create_vm` calls for disks on the same parker join the clean-up's queue on that parker's lock, and when enough orphaned disks sit ahead of them, their wait runs out after 235 seconds. The Director retries `create_vm` within the task, up to five tries by default, and each try can run out the same way. It doesn't retry `attach_disk` at all, so an attach that runs out of wait fails the deploy task. We avoid this by running a large clean-up outside our deploy windows and letting it finish before the next deploy starts. When a deploy fails this way anyway, we wait for the clean-up task to finish and rerun the deploy. An attach that had changed nothing before its wait ran out has already put its disk back, so the rerun simply attaches it, and the cases that need more than a rerun are covered further down in this section.

A `create_vm` that attaches a disk from `disk_cids` restores its disk the same way when the attach changed nothing before its wait ran out, but it does not keep the VM it built. It disposes of that VM first, preserving any disk it had already attached, and closes the VM's allocation, so the Director's retry in the same task starts a fresh allocation and builds a fresh VM. With `pve.debug.keep_failed_vms` on, `create_vm` keeps the VM instead, and the next try resumes it. With fallback attempts configured, `create_vm` first disposes of the VM it built, preserving any disk it had already attached, and places a new one. That new placement isn't tied to the parker's node. When it lands on another node, the attach moves the disk through a mover VM before it waits for the parker's lock, so if that wait runs out too, the attach has already changed something, and it takes the handoff route below instead of failing cleanly. If that disposal fails partway, for example because preserving an attached disk runs out the same wait, the VM's allocation goes to `reconciliation_required` and the Director does not retry, because a half-disposed VM is not safe to resume. That preservation happens only when another disk from `disk_cids` had already attached before the wait ran out. With a single disk in `disk_cids`, which is the common case, nothing is attached when the wait runs out, so the disposal takes no parker lock at all and cannot fail that way. A later `create_vm` for the same agent refuses to resume a half-disposed allocation, so we remove it with `cleanup`, as [A crash-abandoned allocation keeps charging capacity](#a-crash-abandoned-allocation-keeps-charging-capacity) describes. If a disposal is refused before it begins, for example because the allocation audit is incomplete, the VM stays as it was and the next try resumes it. The Director makes five tries by default, which `director.max_vm_create_tries` sets. When every try runs out of lock wait, the task fails, and because each try disposed of its own VM, no guest or charging record is left behind. A `delete_vm` whose wait runs out leaves its allocation with every step observed, and the next `delete_vm` for that VM resumes it. When nothing calls `delete_vm` for that VM again, as happens when `bosh delete-deployment --force` ignores the error, the record needs `cleanup` in the same way. Everything above about `create_vm` assumes its attach changed nothing before its wait ran out. When the attach had already changed the disk, `create_vm` fails without a retry, and the way out is the attested cleanup of the VM's handoff step that the steps below describe.

A `create_vm` disk attach whose wait runs out after it has changed something does not fail cleanly. The disk's record goes to `reconciliation_required`, the VM's handoff step for that disk stays planned, and `create_vm` fails with `allocation <id> requires reconciliation at VM post-create; no alternate allocation was attempted`. That error is not retriable, so the Director doesn't retry the call, and the task fails on its first try. A later `create_vm` for the same agent that tries to resume the allocation is refused with `allocation <id> requires reconciliation at unsettled recorded mutation; step attempt-0-step-1 (vm.persistent.<sha256>) is planned; no alternate allocation was attempted`, where the step kind carries a 64-character hash. Before the deploy runs again, we recover in this order.

1. We run `storage-journal audit --summary`, which lists the disk's record and the VM's record together.

2. We resolve the disk first, from its own record. We settle it with `adopt` when the Director still holds its CID, or with `cleanup` when the allocation never returned one, as [Choose the command for the record](#choose-the-command-for-the-record) describes.

3. We run `cleanup` on the VM's record with `--authority-id`, `--previous-writer-fenced`, and `--remote-tasks-settled`. Those flags attest that we fenced the previous writer and confirmed that its remote tasks settled, as [Delete an allocation through its retained authority](storage-journal-operations.md#delete-an-allocation-through-its-retained-authority) describes. The disk is already settled in its own record, so this cleanup only closes the handoff and removes the VM. When the persistent volume is still attached to the VM, the cleanup parks it again under its own allocation before it destroys the VM, so the disk never goes with the VM. Plain `cleanup` without those flags is still refused, and so is `delete_vm` for that VM.

4. We rerun the deploy, and its `create_vm` creates a fresh VM and attaches the disk to it.

A cross-node attach that created a mover VM or parked the disk before the wait can leave more open steps on the VM record than the handoff, and cleanup still refuses it until those are settled. The audit names them.

A disk record that a lock wait leaves in `reconciliation_required`, with every step observed and its CID still in place, needs nothing from us but the rerun. The next call for that disk readmits the record after a fresh check that the disk is where the record says, so rerunning the deploy clears it. Until then, the record keeps charging its planned size against capacity, and we run `adopt` only when we want that charge gone before the rerun. That is why step 2 above runs `adopt` before the VM cleanup and the rerun, so that the disk stops charging while we work, even though the rerun would readmit the disk without an `adopt`.

A `create_disk` whose park runs out has already created its volume, and the next deploy's `create_disk` creates a new one under a new allocation. That record never returned a CID, so it stays `reconciliation_required` until we run `cleanup` on it.

### A parker's protection restore timed out

When the CPI moves a parked disk onto a VM, or deletes a disk that is named for its parker, it clears the parker's protection for the change and puts it back afterwards. A cross-node attach does the same on the migration mover it moves the disk through, so everything below about a parker holds for a mover too. The write that puts protection back has a deadline of its own, which fits inside the time the parker's lock sets aside for it. That deadline is 35 seconds on the shipped retry settings. When `pve.retry` lengthens the retry curves, the deadline grows to cover the longest the restore's retries can take, and the parker's lock grows with it, so the times in the messages below are longer. The restore still runs when the request itself ends inside the window, whether `pve.operation_timeout` fired or the CPI was told to stop, because the restore runs on its own deadline and not on the request's. If PVE doesn't answer before the deadline, or the connection fails on every attempt, the CPI can't tell whether protection went back on. When the disk transfer itself completed, the CPI still records the disk on its new VM, with its provenance and CID, and removes the parker's record of it, so the disk is where the Director expects it. When a deletion completed, the CPI removes the parker's record of the deleted disk in the same way. The call then fails with a retriable error that names the parker and says whether the disk change completed.

```text
attach_disk: parker protection restore cut off after the disk reached VM 777 as data:vm-777-disk-2 (disk <disk CID>): transfer out: protection restore on parker vmid 90000 did not finish within 35s and its outcome is unknown; the disk transfer to vm 777 slot scsi1 completed; check the parker with qm config 90000, and if protection is off, confirm with pvesh get /pools --poolid bosh-lock-vm-90000 that no CPI operation holds the parker's lock, and only when it answers that the pool does not exist, run qm set 90000 --protection 1: context deadline exceeded
```

When every try fails in transport instead of hanging, the text says `ended without an answer from PVE and its outcome is unknown` where the sample says `did not finish within 35s`, and the cause at the end is the transport error.

We check the parker's protection first, on the node that hosts the parker. When the `protection` line is missing or reads `protection: 0`, protection is off. Another CPI operation on the same parker may have turned it off on purpose, so before we put it back, we confirm that no CPI operation holds the parker's lock. That lock is the PVE resource pool `bosh-lock-vm-<vmid>`. The CPI creates it when an operation takes the lock and deletes it when the operation releases the lock, so when `pvesh get` answers that the pool does not exist, no CPI operation holds the lock, and we put protection back. When the pool exists, an operation either holds the lock now or ended without releasing it, for example because its process died. Either way we leave protection alone while the pool is there, and we run the check again a few minutes later. A claim that nobody releases lapses just under four minutes after it was taken on the shipped retry settings, but the pool stays until the next CPI operation on the parker takes the claim over and deletes it when it is done. So when the pool is still there after the claim has lapsed and `bosh tasks` lists nothing running, we rerun the deploy, which takes the claim over and deletes the pool, and then we check again.

On a cluster where the CPI can't create the lock pool, as for an identity without `Pool.Allocate`, the pool never exists, so `pvesh get` proves nothing there. The CPI's messages say so on such a cluster. Instead of the `pvesh` check, they say that the CPI can't take the parker's lock on this cluster, and we put protection back only when `bosh tasks` lists no running task and no `storage-journal` command is running. The warnings that a migration logs when it fails to put a mover's protection back, or fails to re-assert it after the move lands, are the exception, because the migration never takes the mover's lock. They skip the `pvesh` check and ask us to confirm that `bosh tasks` lists no running `attach_disk` or `delete_disk` task for the disk before we put protection back. A mover's transfer-out and delete errors and the settler's refusal still carry the `pvesh` check.

```bash
qm config 90000 | grep ^protection
pvesh get /pools --poolid bosh-lock-vm-90000
qm set 90000 --protection 1
```

For a disk outside the allocation journal, we then rerun the deploy. When the transfer completed, the rerun's `attach_disk` finds the disk already on its VM and finishes, and when the deletion completed, the disk is already gone. When the parker was a migration mover, the attach kept the empty mover, and we remove it once the rerun's attach has succeeded, as [A cross-node attach left its migration mover behind](#a-cross-node-attach-left-its-migration-mover-behind) describes.

For a journal-managed disk, the allocation is left in `reconciliation_required`, and the only step it has not settled is the restore, a planned `lifecycle_<operation>_Nodes_UpdateQemuConfig`. The next call that touches the record settles that step by reading the parker back before it judges the record. That call can be a rerun deploy's `attach_disk` or `delete_disk`, `storage-journal adopt`, or the `cleanup` precheck. It reads the parker only while it holds the parker's lock, the same `bosh-lock-vm-<vmid>` pool that every CPI operation on the parker holds while it has protection off on purpose, so the read never sees another operation's change halfway through. When the record holds several restore steps on the same parker, the call takes the parker's lock once and settles all of them under it. When the parker reads protected, the step is marked observed and the call carries on, and the CPI writes nothing to the parker. When the parker reads unprotected, the call is refused and names the command that puts protection back. When the parker is a migration mover, that read is why the attach kept it. We put the mover's protection back first if it reads unprotected, and we remove the mover only after that call has succeeded. If the mover is gone by then, the call still settles the step once the disk is on its VM, as described below.

```text
step attempt-0-step-18 (lifecycle_attach_disk_Nodes_UpdateQemuConfig) is planned; its parker protection write could not be settled because protection is off on parker 90000; confirm with pvesh get /pools --poolid bosh-lock-vm-90000 that no CPI operation holds the parker's lock, and only when it answers that the pool does not exist, run qm set 90000 --protection 1 on node pve01, then retry
```

The read was made under the parker's lock, but an operation that started after the refusal may have taken the lock and turned protection off on purpose. So we first run `pvesh get /pools --poolid bosh-lock-vm-90000`, and only when it answers that the pool does not exist do we run the `qm set` command and retry the call. While the pool exists, we leave protection alone and retry the call instead. The retry waits for the lock, takes over a claim that has lapsed, and reads the parker itself. The attach keeps a mover whose restore was cut off instead of destroying it, so that the retry can read the mover back, and we remove such a mover only after the retry has gone through.

When another operation holds the parker's lock, the call waits for it as long as a disk operation waits for a parker's lock, which is just under four minutes on the shipped retry settings. The call keeps the disk's journal lock for that whole wait, so other calls for the same disk wait behind it, and a record with several restore steps on the parker waits once, not once per step. If the lock is still held when that wait runs out, the call doesn't read the parker, so it neither settles the step nor gives a `qm set` command. It fails with a retriable error instead, and the Director's retry settles the step once the other operation has finished.

```text
another operation on the parker is in progress, so retry: lifecycle has unresolved mutation evidence; step attempt-0-step-18 (lifecycle_attach_disk_Nodes_UpdateQemuConfig) is planned; its parker protection write could not be settled because another operation on parker 90000 is in progress and holds the parker's lock bosh-lock-vm-90000; retry once that operation finishes
```

When the CPI can't take the lock for another reason, the error is retriable too, but it never says that another operation holds the lock, because the CPI doesn't know. It starts with `the parker's lock could not be taken, so retry`, and it says what failed and why, with the cause in parentheses.

```text
the parker's lock bosh-lock-vm-90000 could not be taken to read parker 90000, because PVE never confirmed who holds it (connection to pve01:8006 failed); retry
```

Besides `PVE never confirmed who holds it`, the reasons it gives are that the request had no time left to wait for the lock, that the request ended while it waited, that the CPI confirmed its claim too late to use it, that the CPI did not send the lock's create to PVE, and that a create or a read of the lock failed. The reasons about time, the late claim, and the create the CPI did not send come from the CPI itself, so they have no cause in parentheses. A cause that comes back the same on every retry, such as `HTTP 403`, points at the CPI's PVE permissions on pools rather than at a busy parker, and we fix those before we retry. A `storage-journal adopt`, `finalize-cleanup`, or `cleanup` run prints the same text, and we run it again later. Those commands allow for the lock wait in their own time limits. When PVE refuses to let the CPI create the lock pool at all, as for an identity without `Pool.Allocate`, the CPI reads the parker without the lock, just as every parker operation then runs without it, and a refusal for protection that reads off asks for the `bosh tasks` check described above instead of the `pvesh` check.

The CPI also settles the step when the parker isn't where the record left it. When the parker isn't on its recorded node, the CPI looks its VMID up across the cluster and reads the config on whichever node holds it now. A VM there that carries the `bosh-parker` tag and reads protected settles the step, and one whose protection is off makes the call refuse with the `qm set` command for that node. The refusal names the VM and its node rather than saying that the parker moved, because PVE may have given the VMID to a parker that the CPI created later.

```text
VM 90000 on node pve02 carries the bosh-parker tag and its protection is off, and the parker's recorded node is pve01; confirm with pvesh get /pools --poolid bosh-lock-vm-90000 that no CPI operation holds the parker's lock, and only when it answers that the pool does not exist, run qm set 90000 --protection 1 on node pve02, then retry
```

When the cluster proves the VMID gone, the CPI settles the step only when the disk is accounted for without the parker. That means the disk is on another VM, or its volume reads absent and the record observed the `delete_disk` write that reached it. A rerun reaches that state when we destroyed a migration mover after the disk landed on its VM. When the disk is on no VM and the record observed no delete of it, the call refuses with `the parker may have taken the disk with it`, and we check that the volume still exists before anything else, as [Parker anchor missing](#parker-anchor-missing-parked-disk-with-no-holder) describes. When a node doesn't answer the search, the call refuses with `the cluster could not be searched for it` and asks us to retry once every node answers. When the cluster lists the VMID on a node whose config can't be read, the call refuses and names that node, and we bring the node back and retry. When that node has been removed from the cluster, no CPI call settles the step, as the paragraph on a removed recorded node below describes.

A recorded node that is down, or that fails the read for any other reason, doesn't tell the CPI whether the parker is there. The CPI searches the cluster in that case too. When the cluster places the VMID on another node, for example because we migrated the parker off before its node went down, the CPI reads the VM there and settles or refuses as it does for any parker on another node. Otherwise the call refuses, names the recorded node, and asks us to retry once that node answers.

```text
the config of parker 90000 could not be read on its recorded node pve01 (<description>), and the cluster places it on no other node; retry once node pve01 answers
```

We bring the node back and retry. The CPI never treats the parker as gone while its recorded node is down, because the parker and the disk may still be on that node, and the cluster keeps listing a down node's guests there. When the search itself fails, the refusal says `and the cluster could not be searched for it either` instead, and we retry once every node answers.

When we have removed the recorded node from the cluster, the node never answers again, so the refusal stays, just as it does for a parker that the cluster still lists on a removed node. No CPI call settles the restore step then, and resolving the record is up to us. The parker may have left with its node and taken the disk with it, so we first check whether the disk's volume still exists, as [Parker anchor missing](#parker-anchor-missing-parked-disk-with-no-holder) describes.

A VM at the parker's VMID that doesn't carry the `bosh-parker` tag settles the step when it reads protected, because then nothing is left unprotected, whoever the VM is. When its protection is off, PVE can't tell us whether the VM is the parker with its tag stripped or a new VM that PVE gave the same VMID, so the CPI writes nothing to that VM and refuses.

```text
VM 90000 on node pve01 no longer carries the bosh-parker tag and its protection is off; the CPI writes nothing to it, so check with qm config 90000 whether it is still the parker; confirm with pvesh get /pools --poolid bosh-lock-vm-90000 that no CPI operation holds the parker's lock, and only when it answers that the pool does not exist, put protection back with qm set 90000 --protection 1 on node pve01, and retry
```

We first run `qm config 90000` on that node. The parker's name is `<prefix>-parker-<vmid>`, and its description carries the parker's record of the disks it holds. When the VM is the parker, we put protection back with `qm set 90000 --protection 1`, and the retry settles the step. Because we have confirmed that the VM is the parker, we put its `bosh-parker` tag back too, so the CPI sees its other parked disks again. When the VM is not the parker, we can turn its protection on for the retry and turn it off again once the retry has gone through, because the step is settled by then and the CPI never reads that VM for it again. Protection blocks destroying that VM and removing its disks in the meantime, so we tell its owner first. We never add the `bosh-parker` tag to a VM that we haven't confirmed is the parker, because the tag would make the CPI treat a VM it doesn't own as a parker.

Each step that the CPI settles without a tagged, protected parker on its recorded node leaves a warning in the CPI log, which `bosh task <id> --cpi` shows. The warning names the step, the parker's VMID, its recorded node, and what the CPI read instead. The CPI writes nothing to the parker to settle the step.

A `create_vm` that attaches a disk from `disk_cids` handles a cut-off restore without any cleanup from us. The disk has already reached the new VM, so `create_vm` keeps the VM and records the handoff, and it returns the retriable error without rolling the attempt back or placing another VM. The Director retries `create_vm` in the same task, and the retry resumes that VM. Once we have put the parker's protection back, the retry settles the restore step and completes with the disk already in its slot. The retry also settles the step without us when the parker reads protected on another node, or when the parker is gone from the cluster and the disk is on the new VM. When the disk came through a migration mover, the mover stays until a retry has completed, and we remove it afterwards as [A cross-node attach left its migration mover behind](#a-cross-node-attach-left-its-migration-mover-behind) describes. While protection is still off, each retry is refused with the same `qm set` command and keeps the VM for the next try. Only a `create_vm` attach that changed the disk without landing it on the VM still takes the handoff cleanup route in [A parker lock wait runs out](#a-parker-lock-wait-runs-out). A disk in `disk_cids` that is outside the allocation journal still marks the VM's record uncertain on a cut-off restore, and it takes the reconciliation route in [Choose the command for the record](#choose-the-command-for-the-record). If the Director runs out of tries while protection is still off, the task fails with the VM kept. The Director never received that VM's CID, so no `delete_vm` comes for it, and the next deploy runs under a new agent ID and finds the disk held by the kept VM. We recover in order. We put the parker's protection back first. We then run a plain `storage-journal cleanup` on the VM's record, which parks the disk again under its own allocation and removes the VM. A `cleanup` run while protection is still off is refused with the same `qm set` command and leaves the VM and the disk where they are. It also leaves the VM's record observed, with a reason that names the protection write, and the next `cleanup` closes the record. Last, we rerun the deploy, and its `create_vm` attaches the disk to a fresh VM. If the disk came through a migration mover, the cleanup has settled the mover's restore step by then, and we remove the empty mover the same way.

When PVE answers the restore with a failure, the write did not apply, so the outcome is known. The call succeeds, the journal records the write as settled, and the CPI logs a warning that asks us to put protection back with the same `qm set` command. The same holds when PVE refused the last try, for example because the parker's config was locked, and the deadline ran out while the CPI waited to try again, because no write went out after that refusal. An earlier try that got no answer may still have applied, so we check the parker with `qm config` before we set protection by hand.

When an earlier step of the same operation has already failed in a way that leaves it uncertain, the CPI doesn't send the restore at all. The error then says that the protection restore was not attempted because the operation was already uncertain, so there is nothing to look for on the network or in PVE's logs. We still check the parker and put protection back the same way, and the record is reconciled for the earlier failure, not for the restore.

For a journal-managed disk, the CPI checks three things before it sends the restore. It reads the disk's storage definition, the cluster's identity, and the parker's configuration. When one of those reads fails, because PVE answered it with an error or because it ran past the restore's deadline, the CPI doesn't send the restore. The error then says that the protection restore `was not sent because the checks before it failed, so protection is still off`, or, when a read ran past the deadline, `was not sent because the checks before it did not finish within 35s, so protection is still off`. Either way it gives the same `qm config` and `qm set` commands, and it ends with the name of the check that couldn't finish, such as `managed disk backing could not be checked before the parker protection restore`. The read of the cluster's identity has its own 30-second timeout, which runs out before the restore's deadline, so a hung identity read always gets the `failed` ending. In this case we know protection is off, because the transfer's own write turned it off and nothing was sent after that. When the transfer completed, the CPI still records the disk on its new VM, and the record keeps the restore as a planned step, so the next call that touches the record reads the parker back, just as it does after a restore that was cut off. We put protection back with the `qm set` command and retry. When one of those reads does answer, but with a storage backing or a cluster identity that differs from the record, the CPI treats the operation as uncertain instead. The Director then sees `managed disk holder provenance was not verified; audit required`, which is not retriable, and the CPI log names the restore as not attempted because the operation was already uncertain.

### A cross-node attach left its migration mover behind

A cross-node attach moves a disk through a migration mover, which is a parker VM that holds only that disk and carries the `bosh-disk-mover` tag. The attach normally destroys the mover once the disk lands. When destroying it would do harm, the attach keeps the empty mover instead, and it logs a warning that names the mover, its node, the reason, and when it is safe to remove. `bosh task <id> --cpi` shows that warning.

```text
attach_disk: kept the migration mover because its protection restore was cut off, and the mover is where that restore gets checked and settled. Nothing in the CPI removes it later, so only after a retry of this attach has succeeded and the mover holds no disks, run qm set 90787 --protection 0 and then qm destroy 90787 on node pve02
```

The reason tells us when the mover can come out.

- The mover's protection restore was cut off

  The cut-off error tells us to check the mover's protection and put it back if it is off. For a journal-managed disk, the next call settles the restore by reading the mover back, so we put its protection back if it is off, and we remove the mover only after a retry of the attach has succeeded. If the mover was removed first, the retry still settles the step once the CPI finds the mover gone from the cluster and the disk on its VM, and it logs a warning that says so.

- An earlier request created the mover

  A journal-managed attach deletes only a mover that the same request created, so it keeps one that an earlier, interrupted request left behind. The warning then says `kept the migration mover because an earlier request created it, so this request's journal can't delete it`. We remove that mover once the call has gone through.

- The destroy failed

  The warning says `could not destroy the migration mover after the attach`, and its log record carries PVE's error in the `error` field. We remove the mover once the call has gone through.

Nothing in the CPI removes a mover it kept, so the mover stays until we remove it. `qm destroy` frees each volume that the VM's own configuration section, its `unusedN` entries, its vmstate, or its pending section names, but only when the volume's name carries the VM's VMID. With `--destroy-unreferenced-disks` it also frees every other volume on the enabled storages that carries that VMID, and the GUI's destroy dialog ticks that option by default. So before we destroy anything, we read the mover's current and pending values on the node the warning names, with `qm pending <vmid>`, and check that it holds no disk. The CPI's own destroy makes the same check, and it refuses a mover that has a `scsi`, `virtio`, `ide`, or `sata` line or any `unusedN` line. It doesn't look at `efidisk` or `tpmstate` lines, so we count those as disk lines too. If the output shows any of them, we stop and leave the mover as it is, and we reconcile the allocation as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes. When it shows none, we turn the mover's protection off and destroy it with `qm destroy <vmid>` from the command line, where `--destroy-unreferenced-disks` is off unless we pass it.

```bash
qm pending <vmid>
qm set <vmid> --protection 0
qm destroy <vmid>
```

### A cross-node attach fails with "migration source holder absence not observed"

On releases before the fix, an `attach_disk` of a journal-managed disk on shared storage could fail even though PVE migrated the disk's mover to the VM's node. This also happens in the disk attach inside `create_vm`. The Director shows `requires reconciliation at lifecycle attach_disk Nodes.CreateQemuMigrate`, and the disk's record sits in `reconciliation_required` with a `CreateQemuMigrate` step that is still `submitted`. The `qmigrate` task for the mover finished with exit status `OK`, the mover now holds the disk on the target node, and its protection is off. The check that failed is `migration source holder absence not observed`. Those releases do not log that reason, so we recognize the failure by the signs above. Releases with the fix log it in a warning that begins `managed disk lifecycle mutation requires reconciliation`.

The cause is how the CPI checks that the mover left the source node. When a VM's config has moved away, PVE answers a read of it on the old node with an HTTP 500 that says `Configuration file 'nodes/<node>/qemu-server/<vmid>.conf' does not exist`. The older check accepted only a 404 as proof of absence, so it treated the 500 as a failure, marked the record as needing reconciliation, and then refused to restore the mover's protection. The disk is safe on the mover, and no data is lost.

We recover in this order, and an operator approves each write that we make to PVE.

1. Check the live state without changing anything

   On the node that holds the mover, `qm config <mover VMID>` shows the disk's `bpd-` serial on one slot, `protection` off, and no `lock:` line. On the node the task ran on, the same read answers that the configuration file does not exist. The task's status on that node is `stopped` with exit status `OK`. If any of this differs, we stop and look at the record before we go on. We also keep resurrection off for the instance, and we do not deploy until the last step.

2. Put the mover's protection back

   We run `qm set <mover VMID> --protection 1` on the node that holds the mover and read the config back. The mover is the disk's only holder, so we do this before anything else.

3. Upgrade the CPI to a release with the fix

   We make sure no CPI request is in flight first. The journal on the persistent disk is preserved.

4. Run the audit

   `storage-journal audit --summary` should report no conflicts. A parker entry that names the old node appears as an `observed move:` line. If anything else shows up, we stop.

5. Settle the migration step

   We run [Settle a submitted migration](storage-journal-operations.md#settle-a-submitted-migration) with the allocation UUID, CID, step ID, and UPID from the audit. The record stays in `reconciliation_required`, and the step becomes observed.

6. Clean up any VM that the failed `create_vm` left behind

   When the attach ran inside `create_vm`, the new VM's record may also need reconciliation, and the VM may still exist. We repeat the read-only checks on that VM, which must hold no drive with the disk's serial and no entry for it. This command destroys the VM, so we run it only with the operator's approval, and the VM must be the one the failed create left behind.

   ```sh
   cpi storage-journal cleanup \
     --config /path/to/cpi.json \
     --authority-id operator-writer --previous-writer-fenced \
     --remote-tasks-settled \
     --allocation-id VM_ALLOCATION_UUID \
     --decision-id incident-1234-vm-cleanup
   ```

7. Run the audit again

   Every step of the disk record should be observed, and the VM record should be gone from the list that needs an operator.

8. Redeploy with resurrection still off

   When the new VM lands on the mover's node, the attach destroys the mover. When it lands on another node, the corrected migration runs. We check that the disk is on the VM with its serial and run a last audit before we turn resurrection back on.

Afterward, the mover may still exist, because an attach keeps a mover that an earlier request created. We remove it only when it is empty, as [A cross-node attach left its migration mover behind](#a-cross-node-attach-left-its-migration-mover-behind) describes. We do not destroy unreferenced disks. Running `qm destroy` with `--destroy-unreferenced-disks` on a mover can free the disk's volume along with the mover, so we read `qm pending <mover VMID>` first and leave the mover alone if it shows any disk line.

### A crash-abandoned allocation keeps charging capacity

Every set-managed create charges the bytes that its in-flight siblings have already claimed, so an allocation left behind in an in-flight state goes on charging its bytes against every later create in the namespace. Nothing ages a record out of those states on its own. A CPI killed between writing its record and running its first step leaves a `planned` record, and that record keeps its claim until an operator resolves it.

The bound is the number of abandoned allocations rather than the number of VMs, so the usual symptom is a share that looks fuller to the planner than PVE says it is. In the worst case, a create cannot find a feasible member at all.

The journal audit names such a record.

```sh
cpi storage-journal audit --config /path/to/cpi.json
```

Each record summary carries `charging`, which is true for exactly the states that charge bytes, and it carries `CreatedAt` and `UpdatedAt` in RFC 3339. The `charging_summary` object beside the record listing holds the number of charging records, the identifier of the oldest one, and its age, so we do not have to read a long audit row by row. When nothing is charging, that summary reports a count of zero and names no record. When a record's age runs to hours or days and its `UpdatedAt` has not moved since it was created, we are looking at the shape a crashed CPI leaves behind.

Nothing clears such a record automatically, and that is deliberate, because deciding that an in-flight allocation is abandoned rather than merely slow is a human's call. The `reconciliation_required` state exists for exactly that wait. Reconcile the record the way this section describes, by reading it, settling what the allocation left behind on PVE, and then moving or cleaning it with the commands in [Audit and recover storage allocations](storage-journal-operations.md).

A `delete_vm` that fails only because it could not read a storage's content listing keeps its record `observed` instead of moving it to `reconciliation_required`. The CPI has already read that listing up to three times about two seconds apart, and the delete stops before its next change with every step it took recorded. The VM's record keeps charging its bytes, and the error names the storage, the node, and the reason, such as `listing_http_500`. The record saves a reason that names them too, so its `record:` line in `storage-journal audit --summary` says which storage stopped the delete. Once that storage lists again, we rerun the delete, and the rerun finishes the disposal and closes the record. The `storage-journal cleanup` command prints the same storage, node, and reason, and we run it again once the storage lists. A listing failure that comes with any other uncertainty still leaves the record in `reconciliation_required`.

[Charge in-flight siblings against a placement](multi-storage-placement.md#charge-in-flight-siblings-against-a-placement) lists which record states charge and which do not.

### A disk delete is refused after its volume is already gone

An orphaned disk can fail `delete_disk` with the following error, even though PVE no longer holds the volume.

```text
allocation 65a2e32a-0ec7-4dd8-bfc3-8ba70f2dfcf3 requires reconciliation at lifecycle delete_disk completion audit failed; no alternate allocation was attempted
```

The error is not retriable, so the Director keeps the orphan on its list. Each pass of its orphan cleanup, each `bosh clean-up --all`, and each `bosh delete-disk` then fails the same way. The allocation is left in `reconciliation_required`. From this release, a retry can clear that state, as the cases below describe. In the output of `storage-journal audit --summary`, the allocation shows a `record:` line and an `evidence:` line. The evidence line has a `kind` of `disk`, and its `holder_vmid` is the ID of the VM the disk was last attached to. The same error text also appears when the completion audit fails for another reason, such as an audit read that failed, so we confirm the cause from that evidence line before we act.

By the time we see this error, the CPI has already deleted the volume that the Director asked it to delete. What remains is a note in the description of the VM the disk was last attached to. That note is the disk's allocation entry, and the audit treats it as proof that something of the allocation remains. Up to 0.8.1, only a `detach_disk` that finished the move on its first attempt removed the note, so a disk whose detach needed a second attempt left it behind.

A disk reaches that state in the following way. A `detach_disk` for the disk fails with a retriable error after the CPI has already deleted the disk's slot on the VM, and the deploy fails with it. The volume is then on no slot of that VM, and the CPI holds a record of the transfer on a parker VM. When a later `detach_disk` finds that record, as it can on a rerun of the deploy, it finishes the move to the parker. Up to 0.8.1, that call returns as soon as it sees the disk on a parker, so it never reaches the step that removes the note. On 0.8.0 the second `detach_disk` has to come within an hour of the first, because that release removes the parker's transfer record once it is an hour old, so only some disks reach this state there. Later the Director orphans the disk while the VM it came from still exists, and its `delete_disk` deletes the volume and then finds the note. From this release, whenever a `detach_disk`, `attach_disk`, `delete_disk`, or disk attach in `create_vm` finds the move to the parker landed, it removes the note from the VM the move took the disk off, before it moves or deletes the disk. So a disk whose calls have all run under this release reaches that state in one of three ways. First, another writer can put the note back, as we describe below. Second, the note can be filed under a volume name that the VM still holds, and the CPI leaves it there on purpose, because that name now belongs to whatever disk sits on it. Third, the note can name some other volume with no recorded move that links that volume to this disk, and then the CPI leaves it in place and logs a warning that the source VM's allocation entry doesn't match the landed disk. This release also lets a `delete_disk` remove our disk's notes from every VM that carries them and holds the disk nowhere, after the audit's first pass and before its second, so a note that an earlier release left behind heals on the next retry. That heal works even when the allocation is already in `reconciliation_required`, and even when we attached the disk to other VMs after it left the one with the note. The third way above is the exception, because a note that names another volume with no recorded move still makes a retry refuse. The fallback of recreating the VM, which we describe below, still applies to it. The cases below say when a retry still refuses.

A change to the disk type or the disk size is one way the Director orphans a disk while its VM lives on. With `director.enable_cpi_resize_disk` and `director.enable_cpi_update_disk` off, as they are by default, the Director creates a new disk, migrates the data, detaches the old disk, and orphans it, and the instance keeps its VM throughout.

That VM still exists, which is what lets the audit find the note. Deleting a VM deletes its description, and the note with it, so a disk whose VM is already gone does not meet this refusal.

Before we recreate any VM for this refusal, we check that the cause isn't another volume on the disk's old name. We take the `volume` that the allocation's `evidence:` line names, which is the name the disk had on that VM, and we list the disk and `unusedN` keys of the VM with `qm config`. On shared storage such as Ceph or NFS, any VM on any node can hold that name, so we search every VM's configuration in the cluster instead, for example with `grep -l '<volume>' /etc/pve/nodes/*/qemu-server/*.conf`, and we run `qm config` on each VM it lists. When no key of any of those VMs names that volume, the recovery later in this section holds. If any VM holds that volume on a disk slot, we don't recreate the VM that carries the note. Deleting that VM can destroy a volume named for it, and that volume now holds another disk's data. If the volume sits on a VM only as an `unusedN` entry, a retry won't clear it, so we follow [A disk delete is refused while another volume sits under its old name](#a-disk-delete-is-refused-while-another-volume-sits-under-its-old-name).

What we do next depends on which VM holds the volume on a disk slot. On node-local storage, a VM counts here only while it runs on the node where the CPI moved our disk off the VM that carries the note, and the last case below covers a VM that has migrated to another node since.

- The VM that carries the note holds the volume itself

  This is the VM that the allocation's `evidence:` line names as its `holder_vmid`. We retry the `delete_disk`, and from this release the retry ends `deleted`. After the audit's first pass and before its second, the retry removes our disk's own note from that VM, along with any attached-disk note that names our disk's CID and isn't filed under a volume that VM still holds. It leaves every note of the other disk exactly as it was. The retry judges the volume by its notes alone. So if we have attached our disk's own data back to that VM under the old name with no serial, for example from a parker's `unusedN` entry, the record closes, and that data stays on the VM as a volume the CPI no longer tracks.

- A different VM holds the volume

  We retry the `delete_disk`, and from this release the retry ends `deleted`. The VM that carries the note holds our disk nowhere, so the retry removes our disk's own notes from it after the audit's first pass and before its second. The VM that holds the volume keeps all of its notes, even when they mention the old name, because they're filed under the other disk's stable ID and allocation, and the retry removes only notes that are filed under ours. The one case that doesn't end `deleted` is a disk whose old name is also its birth name, when the other VM holds that name on a slot with no serial. The identity check refuses that delete before the heal runs, and [Another entry names a disk's birth volume](#another-entry-names-a-disks-birth-volume) describes the way out.

- The storage is node-local, and the VM that holds the volume has migrated to another node since the move

  A retry doesn't clear the refusal. Before the retry reads any VM, it checks what the audit found. On node-local storage that check treats a VM that holds the old name as not holding the disk only when the VM sits on the node where the move ran, because the volume the move renamed is on that node and nowhere else. A VM that has migrated fails that check, so the retry leaves every VM's notes as they are and refuses. This release leaves these records in `reconciliation_required`, and a later change heals them.

From this release on, a retry of `delete_disk` removes our disk's notes from every VM that carries them and holds the disk nowhere. It does that only when the audit finds no VM holding the disk and no volume of the disk on any storage, so while any VM still holds the disk, every VM keeps its notes. The retry also reads every one of those VMs before it writes to any of them, so a hold that only one VM's read turns up, such as a snapshot, keeps the notes on all of them. A VM still holds the disk when one of the disk's names appears in its current config, in its pending changes, on an `unusedN` entry, or in one of its snapshots, or when it has a drive with the disk's serial. The one exception is the old name on a disk slot, when a recorded move took the disk off that VM under that name. That holds whether the slot is in the VM's config or in one of its snapshots, because PVE may have given the name to another disk since. On node-local storage, a VM that holds that name in its config and has migrated off the node where that move ran isn't an exception, so every VM keeps its notes, as the last case above describes. A VM that holds that name only on an `unusedN` entry still holds the disk, because the entry could hold the disk's own data.

The retry also leaves every VM's notes alone while a step of the record's active attempt has no outcome yet, as after an attach that was cut off. A step of an attempt that the journal has already closed doesn't count, such as the create step that `create_disk` leaves behind when PVE rejects its first request at validation and `create_disk` then retries. A read that fails ends the call retriable, and the next call reads each VM again. When a retry still refuses with an `evidence:` line whose `holder_vmid` is a VM, we look at that VM with `qm config` and `qm pending`. We also list its snapshots with `qm listsnapshot` and read each one with `qm config <VMID> --snapshot <name>`, so that we find what still names the disk. We settle that first, for example by letting the Director finish the operation that was cut off, or by removing a snapshot we no longer need, and then we retry.

After we upgrade to this release, a disk whose VM still carries its note heals on its next `detach_disk`, `attach_disk`, `delete_disk`, or `create_vm` that attaches it, as long as its allocation isn't in `reconciliation_required` yet and the disk hasn't been attached anywhere since it left that VM. That call finds the VM through the parker's record of the move and removes the note before it moves or deletes the disk. The call fails with a retriable error when it can't remove the note, which happens when the read of that VM fails, when one of the reads the CPI makes just before the write fails, when the VM is locked, or when PVE refuses the write and a fresh read still shows every note the write meant to remove. The disk stays on its parker, and we leave the allocation ready for the Director to retry instead of putting it in `reconciliation_required`. When a `create_vm` can't remove the note, it also disposes of the VM it built, unless `pve.debug.keep_failed_vms` asks us to keep it. So while the failure lasts, each placement attempt and each Director retry of `create_vm` builds a VM and disposes of it, just as when a parker lock wait runs out. A disk that an earlier release left in this shape and that we then attached to another VM and detached again keeps the note on the first VM through these calls, because they reach only the VM of the disk's last move. A retry of `delete_disk` removes that note once the volume is gone, as the cases above describe.

The removal also doesn't take that VM's own lock. So a writer that rewrites the VM's whole description without a digest, such as `set_vm_metadata`, can write back an older copy with the note in it. A `delete_disk` that finds that copy at its completion audit has already deleted the volume, so it ends in this same state with the same evidence line. A retry of that `delete_disk` removes the note again, even when the allocation is already in `reconciliation_required`. Once the volume is gone, no other CPI command removes the note from a VM that still exists. `adopt` cannot help because it needs the disk on storage. `cleanup` refuses on the same evidence, and `finalize-cleanup` refuses while any audit evidence names the allocation. If a retry still refuses after we have settled every hold we found, or the storage is node-local and the VM has migrated, deleting or recreating the VM the disk was last attached to is what clears the note, which for a Director means `bosh recreate` of that instance. Deleting the VM is not blocked by the note, because the CPI reads a VM's disk notes only for volumes that the VM's slots still name. We have read this in the code and have not run it against a lab. Once the VM is gone, the audit shows no evidence for the allocation, and either of the following closes the record.

- A retry of `delete_disk`

  The Director's scheduled orphan cleanup calls it again every 30 minutes for an orphan older than `director.disks.max_orphaned_age_in_days`, and `bosh -d <deployment> delete-disk <cid>` calls it sooner.

- A `finalize-cleanup` decision

  ```sh
  cpi storage-journal finalize-cleanup \
    --config /path/to/cpi.json \
    --allocation-id ALLOCATION_UUID \
    --decision-id incident-1234-cleanup
  ```

Recreating the VM through the Director keeps the instance's persistent disk, because `bosh recreate` detaches the disk, replaces the VM, and attaches the disk to the new VM. We delete a VM directly in PVE only when no instance depends on it, because that destroys its guest. When the Director is about to recreate the VM anyway, we can let the recreate do the work.

### A disk delete is refused while another volume sits under its old name

A `delete_disk` can fail with the same `completion audit failed` error when another volume has taken the disk's old name. When the CPI moves a disk onto a parker, PVE gives the disk a new name, and the next volume that lands on that VM can take the old one. If a VM holds that volume on a disk slot, the audit no longer counts it as ours once the journal shows the move that renamed our disk. A volume that sits under the old name only as an `unusedN` entry still counts as ours, because it could be a leftover of our disk's data or another disk caught in its own unfinished detach, and the name alone can't tell us which. So the allocation stays in `reconciliation_required` until we sort the volume out. In the output of `storage-journal audit --summary`, the allocation's `evidence:` line has a `kind` of `disk`, a `volume` with the disk's old name, and a `holder_vmid` of `none`.

We start by finding out whose data the volume holds. `qm config` on the VM that the volume's name points at shows the `unusedN` entry. If the volume belongs to another disk on that VM, we attach it back to its owner on a slot, or we let the Director's own operation for that disk finish its detach. If the volume holds a leftover of our disk's data that we no longer need, we remove it. Deleting an `unusedN` entry with `qm set VMID --delete unusedN` destroys the volume, so we do that only once we know nobody needs its data. After that, we rerun the delete with `bosh -d <deployment> delete-disk <cid>`, or we wait for the Director's next orphan cleanup. When that VM carries no note of our disk, or the rerun removes our disk's note from it because the VM holds our disk nowhere, the allocation ends `deleted`. If the rerun still refuses and `storage-journal audit --summary` shows an `evidence:` line for the allocation with that VM's ID as its `holder_vmid`, that VM still holds the disk in some form, so we settle what it holds, as the section above describes, and retry.

### An operation fails with an allocation audit refusal

**Symptom**

A `create_vm`, `create_disk`, `delete_vm`, or `delete_disk` fails, or a `storage-journal` decision is refused, and the error opens with the operation, the word `refused`, and a count of audit findings. Every refusal has the same shape.

```text
<operation> refused: <counts>; <finding>; <finding>; <finding>; and <remainder>; see "An operation fails with an allocation audit refusal" in docs/troubleshooting.md of bosh-proxmox-cpi-release; run '<audit command>' for the full report
```

Here is the refusal a Director raises when two VMs on node-local storage have been live-migrated outside BOSH.

```text
create_vm refused: 2 audit conflicts; VM 4626 on pvupvecf102, recorded pvupvecf101 (node_mismatch), allocation 180f7d1e-08e3-437d-8163-7c9bdfe00dc9; not a move: volume local-lvm:vm-4626-disk-0 is node-local; VM 7014 on pvupvecf103, recorded pvupvecf102 (node_mismatch), allocation 2a4b0f7c-1c2d-4e5f-8a9b-0c1d2e3f4a5b; not a move: volume local-lvm:vm-7014-disk-0 is node-local; see "An operation fails with an allocation audit refusal" in docs/troubleshooting.md of bosh-proxmox-cpi-release; run 'sudo -u vcap /var/vcap/packages/pve_cpi/bin/cpi storage-journal audit --summary --config /var/vcap/jobs/pve_cpi/config/cpi.json' for the full report
```

The counts come first and name `audit conflict`, `VM-scan issue`, or `audit issue`. The error then lists at most three findings, and it takes one finding for each VM or volume before it lists a second one for any of them, so the several conflicts of one moved VM can't hide another VM. A conflict appears in a short form that leads with the VM or volume it concerns and names its allocation, as in `VM 4626 on pvupvecf102, recorded pvupvecf101 (node_mismatch), allocation 180f7d1e-08e3-437d-8163-7c9bdfe00dc9`, and an issue appears in full. The exception is a disk with too many holders, whose short form leads with `disk allocation <id>`. The one short form that can name no allocation is a volume that two VMs share, when only its name ties it to our namespace. When the error leaves findings out, it counts them by kind and names the VMs and volumes that their short forms lead with, as in `and 2 more audit conflicts (VM 7015, VM 7018), 1 more VM-scan issue`. A finding that leads with neither, such as an offline node or an issue whose text opens with `known volume`, is counted but not named. The error then points at this section and ends with the command that prints the full report. When the CPI could not work out the audit command at startup, it ends with "run storage-journal audit --summary as the journal owner on the host that runs this CPI" instead, and the pointer to this section still comes just before it.

The operation at the front tells us which call refused and which findings it refuses on.

| Error opens with | Raised by | Refuses on |
|---|---|---|
| `create_vm refused` | `create_vm` admission | Any conflict, or any issue that left the VM scan incomplete |
| `VM allocation readback refused` | A Director retry of `create_vm` whose allocation already has a record | Any conflict, or any issue that left the VM scan incomplete |
| `create_vm retry refused` or `unsubmitted VM generation inspection refused` | A `create_vm` retry that plans a new attempt or inspects one that was never submitted | Any conflict or issue |
| `storage allocation admission refused` | `create_disk` | Any conflict |
| `create_disk retry refused` | A `create_disk` retry | Any conflict or issue |
| `VM cleanup refused`, `post-destroy VM resource cleanup refused`, or `VM cleanup completion refused` | `delete_vm`, or a `create_vm` retry that cleans up a failed attempt | Any conflict or issue |
| `delete_disk refused` | `delete_disk` | Any conflict or issue |

So a storage listing that failed on one node blocks `delete_vm` and `delete_disk` but not `create_vm`. An offline node blocks every call in the table except `create_disk` admission, which refuses only on a conflict. That exception ends once anything has moved. While the VM scan is incomplete, the audit can't accept any move, so every VM, disk, or parker in the namespace that was moved outside BOSH stays a conflict, and `create_disk` refuses on it too. The refusal names the node the scan missed, as in `not a move: the VM scan is incomplete because pve3 is reported offline, so another sighting could be hidden`. The `storage-journal` actions `cleanup`, `adopt`, and `finalize-cleanup` run audit gates of their own, including the ones for retained VM cleanup. They print the same summary and the pointer to this section inside `allocation decision refused (<class>: <summary>; see "An operation fails with an allocation audit refusal" in docs/troubleshooting.md of bosh-proxmox-cpi-release)`, without the command, because we are already running it.

**Diagnosis**

`bosh tasks` keeps only the first 75 or so characters of a CPI error, which is enough for the operation, the counts, and the start of the first finding. `bosh task <id>` prints the whole message. The CPI's own log for that task is in `bosh task <id> --cpi`, and every refusal writes one Error record there, named `allocation audit gate refused`. That record carries `operation`, `vm_scan_complete`, `complete`, `conflict_count`, `vm_scan_issue_count`, and `issue_count`, along with the full `conflicts`, `vm_scan_issues`, `issues`, and `observed_moves` lists, each joined with ` | `.

For the full report, we run the command the refusal names on the host that runs the CPI. On a Director that means the Director VM, where the journal belongs to `vcap` and no `cpi` is on the `PATH`.

```bash
sudo -u vcap /var/vcap/packages/pve_cpi/bin/cpi storage-journal audit --summary --config /var/vcap/jobs/pve_cpi/config/cpi.json
```

The `sudo -u vcap` matters. The CPI itself runs as `vcap`, but we log in to the Director as another user, so a CPI that runs from `/var/vcap/` always prints the command with `sudo -u` and the journal's owner. Plain `sudo` runs the audit as root, and the journal opens only for its owner, so the CLI stops with `journal <path> is owned by vcap; rerun as that user:` followed by the command to use. Under `bosh create-env` the CPI runs on our workstation as our own user, so the command the refusal prints has no `sudo -u` and uses the workstation's paths.

`--summary` prints one line per finding, so we can read the report on a Director that has no `jq`. The first line gives the overview, and every other line starts with its kind. Here is the summary from a Director where one VM moved with a node-local disk and another moved on shared storage.

```text
audit: complete=false vm_scan_complete=true generation_index_healthy=true cluster_continuity=true records=42
conflict: remote allocation 180f7d1e-08e3-437d-8163-7c9bdfe00dc9 (VM 4626) is outside recorded mutation targets: observed on pvupvecf102, recorded pvupvecf101 (node_mismatch); a migration outside BOSH is the usual cause; not accepted as a move because volume local-lvm:vm-4626-disk-0 is node-local
issue: known volume local-lvm:vm-4626-disk-0 on storage "local-lvm" on node "pvupvecf102" disagrees with recorded physical target: allocation 180f7d1e-08e3-437d-8163-7c9bdfe00dc9 recorded pvupvecf101 (node_local_elsewhere)
observed move: vm allocation 5b1c9a47-2f0e-4d4b-9b3e-7a61e0c2d8f1 (VM 7015) moved from pvupvecf102 to pvupvecf103
runbook: see "An operation fails with an allocation audit refusal" in docs/troubleshooting.md of bosh-proxmox-cpi-release
charging: none
```

In this report, VM 4626 moved with a node-local disk and stays a conflict, while VM 7015 moved on shared storage and was accepted. A `conflict:` line means the audit saw something that contradicts the journal. A `vm-scan issue:` line means the VM scan could not finish, so the audit cannot prove that no other copy of a VM exists. An `issue:` line means some other read failed, or that what the audit read disagrees with the journal in a way that is not a conflict, like the `(node_local_elsewhere)` line above or malformed disk provenance. An `observed move:` line is a move the audit accepted, and it never blocks anything. A `runbook:` line follows the findings whenever the audit raised a conflict or an issue, and it points back at this section. A `planned step:` line appears for each planned step in the journal. A `generation index:` line appears only when the journal's index is unhealthy, and a `skipped disabled storages:` line appears only when the audit skipped one. The command exits 1 when the audit or its VM scan is incomplete, when the index is unhealthy, or when cluster continuity is lost, and any conflict marks the audit incomplete. The findings name the allocation, the VMID, the recorded node, and the observed node, so each one matches one of the cases below.

On releases before 0.9.0, a `create_vm` or `create_disk` could refuse because another create ran at the same moment and the audit saw that create's new VM or volume before the record behind it. The refusal then named `carries unknown allocation <id>`, `recorded no node (not_in_step)`, or a VM configuration that `does not exist`, and an audit we ran afterwards came back clean. In that case we rerun the deploy, and 0.9.0 no longer refuses this way.

**An accepted move on shared storage**

When the cluster operator migrates a VM, a persistent disk's holder, or a parker VM to another node, and everything it holds sits on shared storage the new node can see, the audit accepts the move. There is no refusal, and the summary lists the move instead.

```text
observed move: vm allocation <allocation id> (VM <vmid>) moved from <recorded node> to <observed node>
```

A persistent disk that moved with its VM prints a `disk allocation` line, and a parked disk that moved with its parker prints a `parker allocation` line. The JSON report lists the same moves under `observed_moves`.

The audit accepts a VM move only when all of these hold:

- The VM scan is complete, so no offline node can hide a second copy. When it isn't, the refusal names the node the scan missed, as in `the VM scan is incomplete because pve3 is reported offline`, and it lists every node that was missed when more than one is offline, as in `the VM scan is incomplete because pve3, pve4 are reported offline`.

- The record belongs to our namespace and is in `ready_to_return` or `adopted`, which means the Director already holds the VM's CID. A record that `delete_vm` has since moved into `planned`, `observed`, or `reconciliation_required` also qualifies, but only when the latest delete admission that verified the VM's ownership accepted the same move of the same VMID to the same node.

- The VMID is a target of the record's active attempt, the allocation marker was sighted exactly once, and the VM carries the record's agent digest.

- Every volume in the VM's configuration belongs either to this allocation or to a disk allocation whose provenance the VM carries, and every snapshot configuration could be read.

- Every volume the VM holds, including a hibernation `vmstate` and the volumes of each snapshot, sits on storage that meets the storage conditions below. So does every volume the active attempt recorded.

A moved disk or parker needs the holder VM to be sighted exactly once in a complete VM scan, the volume to be in that VM's configuration, and its storage to meet the same conditions. Each storage has to meet all of these conditions:

- It is shared now, and it was already shared when the owning plan was frozen.

- Its backing is the one the owning plan froze.

- Its node list is empty or includes the new node.

- The new node's listing of that storage, taken in this same audit, shows the volume itself. A successful listing that lacks the volume is not enough, because a `dir` storage whose mount has dropped lists the empty directory underneath. When that listing fails instead, the audit neither accepts nor refuses the move. It raises an `issue:` line that carries `move undecided (listing_failed)` and the listing it could not read, as in `move undecided (listing_failed): storage "<name>" on <node> could not be listed, so volume <volid> is unproven there`, so `create_vm` and `create_disk` go ahead while `delete_vm` and `delete_disk` wait for an audit that can read the listing.

The CPI never records a step for an accepted move in the journal. It decides every move afresh on every audit, and when an operation retains verification evidence, that evidence lists the moves its audit saw. The calls that run later read the same decision. Resume and adoption accept the VM on its new node, and `delete_vm` stops and destroys it there, retains its ephemeral disks there, and heals the provenance of any persistent disk it detaches. While that delete runs, and after it fails partway, the audit keeps reading the VM as moved because the delete admission accepted the move. Other deployments can still create VMs in the meantime, and the next `delete_vm` for that VM finishes the job. A rerun of the deploy makes that call, and for a VM that a create-swap-delete deploy orphaned, the Director's orphaned-VM cleanup makes it on its own schedule. When a crash leaves a stop or destroy step unsettled, a plain `delete_vm` retry refuses and names that step, as in `cleanup has unresolved mutation evidence; step <step id> (vm.delete.destroy) is planned`, just as it does for a VM that never moved, and `storage-journal cleanup` then links that step to the moved VM through the same admission. A `detach_disk` first rewrites the disk's provenance on the VM so that it names the VM's current node, and it does this before the disk moves to its parker. Parker reuse, attaching from a parker, and `delete_disk` of a parked disk accept a moved persistent-disk parker the same way.

For a VM, a persistent disk, or a persistent-disk parker, there is nothing to fix. We can leave it where it is or migrate it back. Downgrading the CPI below this release brings the conflicts back, because an older CPI does not know the rule. The retention parker that `delete_vm` leaves behind for retained ephemeral disks is the exception, and the entry on a retention parker moved by a bulk migrate, further down, covers it.

A few checks stay strict even on shared storage. A VM whose CID the Director never received is not accepted as moved, so `storage-journal cleanup` of it refuses with `allocation decision refused (cleanup_historical_audit: 1 audit conflict; VM <vmid> on <node>, recorded <node> (node_mismatch), allocation <allocation id>; not a move: the record is in state <state>, not ready_to_return or adopted; see "An operation fails with an allocation audit refusal" in docs/troubleshooting.md of bosh-proxmox-cpi-release)`. A `create_disk` whose hinted VM moves while the disk is planned refuses with `create_disk: hinted VM <cid> migrated outside observed nodes: now on <node>, observed <nodes>; no allocation submitted`, and simply retrying the deploy settles that one. ISO cleanup also stays strict about its node, and so does cleanup of a retention parker.

The rule has one blind spot. The CPI trusts the `shared` flag on a `dir` or `lvm` storage. If a storage was declared shared from the start but is really a local directory on each node, and the new node happens to hold a file of the same name, the audit cannot tell that file from the real volume.

**A move that involves node-local storage**

When any volume involved sits on node-local storage, the move stays a conflict, and the conflict says why. A moved VM raises this conflict.

```text
remote allocation <allocation id> (VM <vmid>) is outside recorded mutation targets: observed on <new node>, recorded <recorded node> (node_mismatch); a migration outside BOSH is the usual cause; not accepted as a move because volume <volid> is node-local
```

A moved persistent disk raises this one.

```text
disk ownership provenance disagrees with actual holder node: disk allocation <allocation id> (volume <volid>) held by VM <vmid> on <new node>, provenance names <recorded node>; a migration outside BOSH is the usual cause; not accepted as a move because volume <volid> is node-local
```

The new node's listing of that local storage now shows the volume too, which adds an issue ending in `(node_local_elsewhere)`, as in the summary above. Other reasons after "not accepted as a move because" name the condition that failed, such as `storage "<name>" of volume <volid> is not available on <node>`, `volume <volid> was not listed on storage "<name>" on <node>`, or `the backing of storage "<name>" changed since the plan for volume <volid> was frozen`.

That last reason has a trap. A `dir` storage's backing includes its node list, so adding the new node to a restricted `dir` storage to make the volume visible changes the backing, and the move is refused again for that reason.

The usual cause is a migration outside BOSH, often a live migration with `--with-local-disks` during maintenance. PVE logs a migration on the source node, which is the recorded node, so we look there to see who moved the VM.

```bash
pmx pve task list --node <recorded node> --vmid <vmid> --typefilter qmigrate --userfilter <user>
```

The fix is to move the VM back to the node the journal records.

```bash
pmx pve qemu migrate <vmid> --target-node <recorded node> --online --with-local-disks
```

PVE can give a disk a different name on the target node, so we check afterwards that each volid still matches the journal. We compare the VM's configuration with the volumes the journal recorded for its allocation, and for each persistent disk's allocation. The example path is the usual Director journal directory, and ours is whatever `pve.storage_allocation_journal_dir` names.

```bash
pmx pve qemu config get <vmid> --node <recorded node>
sudo -u vcap find /var/vcap/store/pve_cpi/allocations -name 'allocation-<allocation id>.json' \
  -exec grep -oE '"(intended_volume|volids)":(\[[^]]*\]|"[^"]*")' {} +
```

If the names match, we run the audit again and the conflicts are gone. If a volid changed, the journal no longer describes the VM, and we reconcile that allocation as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes before deploying again.

**A parker moved by a bulk migrate**

Parker VMs are ordinary stopped VMs that hold parked persistent disks, so a bulk migrate or `pvenode migrateall` during a patch cycle moves them along with everything else. On shared storage the audit accepts the move and prints a `parker allocation` line. On node-local storage the parked disk raises the `disk ownership provenance disagrees with actual holder node` conflict shown above, with the parker's VMID as the holder. The fix is the same as for any node-local move. We migrate the parker back to the node its provenance names, with `--with-local-disks`, and check its volids afterwards.

**A retention parker moved by a bulk migrate**

When `delete_vm` keeps a VM's ephemeral disks, it moves them onto a retention parker and leaves the record in `vm_deleted_retained`. That parker's entry carries no allocation ID, so the audit never decides a move for it, and the summary shows neither a conflict nor an `observed move:` line for it. The explicit cleanup that finally deletes those disks still reads the parker on the node it was created on. If a bulk migrate moved the parker, even on shared storage, `storage-journal cleanup` refuses with `allocation decision refused (cleanup_resource_cleanup: <description>)`. The description names the failed read of the parker on its recorded node, and it is usually an HTTP status with PVE's message.

The retention steps in the VM's journal record name the parker's VMID and its recorded node. We read them on the Director like this.

```bash
sudo -u vcap find /var/vcap/store/pve_cpi/allocations -name 'allocation-<allocation id>.json' \
  -exec grep -oE '"kind":"lifecycle_delete_vm_retain_ephemeral_QEMU_Create","target":\{[^}]*\}' {} +
```

The fix is to migrate the retention parker back to its recorded node and then retry the cleanup.

```bash
pmx pve qemu migrate <parker vmid> --target-node <recorded node>
```

**A VM or volume the journal has no record for**

```text
VM <vmid> on <node> carries unknown allocation <allocation id>
volume <volid> on <node> carries unknown allocation <allocation id>
```

The full report gives the same conflict as `remote allocation <allocation id> is missing from retained journal; audit required: observed <VM or volume>`. The VM's Notes, or the volume's name, carry an allocation of our namespace that this journal has no record of. The audit reads the journal a second time after its scan, so a `create_vm` or `create_disk` that wrote its record during the scan no longer causes this. The one exception is a second read that fails, which the CPI logs as a warning that says `storage allocation audit could not read the journal again; its unsettled conflicts stand`. So we run the audit again first, and when the conflict is gone, we rerun the deploy.

A conflict that stays means the resource belongs to an allocation that this journal never saw or has lost. Two Directors or two cpi-config contexts that share one `pve.storage_placement_namespace` can cause it, and so can a journal restored from a backup that is older than the allocation. Before we change anything, we read the full report to see which allocation it names, and we check which Director or context the VM's Notes or the volume's name belong to. Then we reconcile as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes. [Storage-set authorities across clusters](multi-cluster.md#storage-set-authorities-across-clusters) explains how each writer gets its own namespace. We never delete the VM or volume to clear the refusal, because it may be another writer's live resource.

**A VM or volume of an allocation the journal has closed**

```text
<VM or volume> belongs to <deleted or cleaned> allocation <allocation id>
```

The full report gives it as `terminal allocation <allocation id> still has remote provenance; audit required: <deleted or cleaned> record, observed <VM or volume>`. The journal recorded this allocation as deleted or cleaned, and PVE still holds a VM or volume that carries it. The most likely cause is a VM that somebody restored from a backup after BOSH deleted it. No live BOSH VM or disk carries a closed allocation, so once we're sure nobody restored the resource on purpose, we remove it by hand on PVE. `qm destroy` frees each volume that the VM's own configuration section, its `unusedN` entries, its vmstate, or its pending section names, but only when the volume's name carries the VM's VMID. With `--destroy-unreferenced-disks` it also frees every other volume on the enabled storages that carries that VMID, and the GUI's destroy dialog ticks that option by default. For a VM, we first read `qm pending <vmid>` on its node and check that none of the volumes it lists is one that the Director or another VM still uses, and then we destroy it with `qm destroy <vmid>` from the command line, where `--destroy-unreferenced-disks` is off unless we pass it. After the removal, the audit stops reporting the conflict.

**A VM or volume whose allocation has another kind or namespace**

```text
<VM or volume> disagrees with the journal identity of allocation <allocation id>
```

The full report gives it as `remote allocation <allocation id> disagrees with journal identity: record kind <kind> in namespace "<namespace>", observed <vm or volume> evidence <VM or volume>`. The journal's record for this allocation names a different kind of resource, or a different namespace, from the one PVE shows. The CPI doesn't write a marker or a volume name like that, so most likely somebody edited the VM's Notes or renamed a volume by hand. For a VM, we compare the record's kind and namespace in the full report with the VM's Notes, and we restore the Notes block exactly as the CPI wrote it, as the entry on malformed provenance below describes. For a volume, we change nothing. The evidence comes from the volume's name, which no edit to the Notes can correct, so we reconcile the allocation as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes.

**A VM or volume from a closed attempt**

```text
<VM or volume> is from a closed attempt of allocation <allocation id>
```

The full report gives it as `allocation <allocation id> has resources from a closed attempt: <VM or volume>, active attempt <n>`. A `create_vm` or `create_disk` retry closed an earlier attempt of this allocation and started a new one, and PVE still holds a VM or volume that the earlier attempt built. The CPI removes those when it closes an attempt, so this one survived a removal that failed or was cut off. We check that it isn't the VM or disk the Director uses, which `bosh vms --details` and `bosh disks` show. `qm destroy` frees each volume that the VM's own configuration section, its `unusedN` entries, its vmstate, or its pending section names, but only when the volume's name carries the VM's VMID. With `--destroy-unreferenced-disks` it also frees every other volume on the enabled storages that carries that VMID, and the GUI's destroy dialog ticks that option by default. For a VM, we then read `qm pending <vmid>` on its node, and we destroy the VM by hand only when none of the volumes it lists is one of the Director's disks, using `qm destroy <vmid>` from the command line, where `--destroy-unreferenced-disks` is off unless we pass it. If the Director does use it, the journal and PVE disagree about which attempt is live, and we reconcile the allocation as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes.

**A VM whose marker names another agent**

```text
VM <vmid> on <node> carries an agent digest that differs from allocation <allocation id>
```

The full report gives it as `VM allocation <allocation id> has inconsistent agent provenance: VM <vmid> on <node> carries a different agent digest`. The VM's marker names this allocation but a different BOSH agent. The CPI doesn't write that either, so most likely somebody edited the VM's Notes or copied the marker block from another VM. We restore the block as the entry on malformed provenance below describes, with the agent digest that the record holds, and the conflict clears.

**A VM the record targets that lacks our marker**

```text
VM <vmid> on <node> lacks the marker of allocation <allocation id>
```

A live record says that this VMID on this node is ours, and the VM there doesn't carry our marker. The full report gives it as `recorded VM target for allocation <allocation id> lacks matching ownership provenance`, followed by the reason, which is `carries no allocation marker`, `carries a malformed allocation marker`, `carries a marker from namespace "<namespace>"`, or `carries the marker of allocation <other id>`. A malformed marker also raises a VM-scan issue, which the entry on malformed provenance below describes. Either somebody edited the VM's Notes, and we restore the block, or BOSH's VM is gone and an unrelated VM took its VMID on the same node. In that second case we leave the unrelated VM alone and reconcile the allocation, as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes.

**A persistent disk with more than one holder**

```text
disk allocation <allocation id> has <n> holders: <holders>
```

This is the one short form that leads with the allocation instead of a VM or volume. The full report gives it as `disk allocation <allocation id> has multiple active holders or duplicate stable tokens: <holders>`, and each holder reads `volume <volid> on <node> (VM <vmid>)`. Two drives claim the same persistent disk, either because they carry the same disk serial or because each holds the volume the disk's record and provenance name. That happens when somebody copies a VM's configuration with its drive serials, or attaches the disk to a second VM by hand. A volume whose name PVE reused for a later disk no longer causes it. This conflict doesn't come alone. When two VMs hold one volume, the shared-volume conflict below comes with it, and when a copied VM carries the serial on a volume of its own, that volume raises a `not_in_step` conflict as well. Taking the drive away from the VM that shouldn't hold it clears all of them. We find that VM in the list of holders, we stop it or confirm that it is already stopped, and we remove its drive line by hand, as the entry on a volume that two VMs share describes below, without deleting the volume, because the other holder still uses it. When the second drive is a different volume of that VM's own that carries only a copied serial, we can remove just the `serial=` option from its line instead, which keeps that VM's own disk attached.

**A VM-deleted allocation with something outside its kept disks**

```text
<VM or volume> is outside the retained artifacts of allocation <allocation id>
```

The full report gives it as `VM-deleted allocation <allocation id> has provenance outside retained artifacts`, followed by what the audit observed. `delete_vm` destroyed this allocation's VM and kept its ephemeral disks on a retention parker, so the record is in `vm_deleted_retained`. PVE now shows something of this allocation other than those kept disks. A kept disk on node-local storage whose retention parker moved to another node can cause it, and we migrate the parker back as the entry on a retention parker moved by a bulk migrate above describes. The VM itself, restored from a backup, is the other cause. `qm destroy` frees each volume that the VM's own configuration section, its `unusedN` entries, its vmstate, or its pending section names, but only when the volume's name carries the VM's VMID. With `--destroy-unreferenced-disks` it also frees every other volume on the enabled storages that carries that VMID, and the GUI's destroy dialog ticks that option by default. Once we're sure nobody restored it on purpose, we read `qm pending <vmid>` on its node, check that none of the volumes it lists is one of the kept disks, and remove the VM by hand with `qm destroy <vmid>` from the command line, where `--destroy-unreferenced-disks` is off unless we pass it. The kept disks stay on the parker, and the audit accepts the state again.

**A sighting that none of the record's steps explains**

```text
<VM or volume> on <node>, recorded <node> (<reason>), allocation <allocation id>
```

The full report gives it as `remote allocation <allocation id> (<VM or volume>) is outside recorded mutation targets: observed on <node>, recorded <node> (<reason>)`. The move entries above cover the reasons `node_mismatch` and `node_local_elsewhere`. The other reasons say why no step of the record matched what the audit saw.

- `not_in_step`

  No step of the record names this VMID or volume, and `recorded no node` means the record has no step at all. A copy of one of our VMs, made with its Notes, causes it, and so does a sibling create whose record the audit's second journal read couldn't see. We run the audit again, and if the conflict stays, we look for a VM whose Notes carry a marker it shouldn't.

- `external`

  Every step of the record targets something it doesn't own outright, such as a retention parker, so none of them can claim the VM or volume. A record with one ordinary step beside its external ones reports `not_in_step` instead. We reconcile the allocation, as [Multi-storage allocation requires reconciliation](#multi-storage-allocation-requires-reconciliation) describes.

- `storage_unknown`

  PVE no longer defines the volume's storage, or the volume ID can't be read, or the record's frozen plan has no definition for it. When PVE dropped the definition, we restore it under its original name, and the audit accepts the state again.

- `storage_changed`

  The step that names the volume recorded another storage as its target than the one in the volume's own name. The CPI's own steps always record a volume's own storage, and PVE can't change what a record says, so this most likely means that the record was edited or written by something other than this release. We change nothing on PVE for it, and we reconcile the allocation.

- `backing_changed`

  The storage under that name now has a different backing from the one the plan froze, such as another server, export, path, or pool. The full report also shows an issue that names the recorded and the current backing. We put the storage definition back the way it was, and the audit accepts the state again. A `dir` storage's backing includes its node list, so adding a node to it counts as a change too.

**A volume of ours that two VMs share**

```text
volume <volid> is attached to <n> VMs: VM <vmid> on <node>, VM <vmid> on <node>, allocation <allocation id>
```

The full report gives it as `volume <volid> is referenced by more than one VM, so each can write the same disk: <holders>`. The volume is one of ours because its name carries our namespace, a live record names it, or a VM's disk provenance or drive serial ties it to one of our allocations. At least one of the VMs listed references it without owning it, usually through a hand-copied configuration or a disk that someone attached to a second VM by hand. For a persistent disk, the refusal leads with the holder conflict from the entry above and gives this one second. When only the volume's name ties it to us, the short form ends after the last VM with no allocation, and when the storage listing shows the volume, a conflict that reads `carries unknown allocation` comes first. A VM allocation's own volume shows only this one. Guests outside our namespace that share a disk or a passed-through device among themselves never raise this conflict, and neither does an ISO that many VMs mount.

To find the VM that really holds the disk, we start from the Director's own pairing of VM and disk CIDs, as [Auditing parked disks with scripts/disk-audit](operations.md#auditing-parked-disks-with-scriptsdisk-audit) describes. Then we take the extra reference out of the configuration of the VM that shouldn't hold the disk, by editing the configuration file by hand. First we stop that VM, or confirm that it is already stopped, because removing the line doesn't unplug the disk from a running guest, so both VMs keep writing it until that guest stops. Then, on the node that holds that VM, we remove only that drive's line from `/etc/pve/qemu-server/<vmid>.conf`. When the file's `[PENDING]` section names the volume too, we remove that line as well. A snapshot section that names the volume puts the reference back when we roll back to that snapshot, so we either delete that snapshot or make a note of it so that nobody rolls back to it. Last, we confirm with `qm pending <vmid>` that the line is gone and that no `unusedN` entry names the volume.

```bash
qm pending <vmid>
```

We don't use `qm set <vmid> --delete <slot>` or `qm disk unlink` for this. Either one can leave an `unusedN` entry for a volume that the VM owns by its name, and when that entry is removed through PVE, PVE deletes the volume, even though the other VM still uses it. If one of those commands has already left an `unusedN` entry that names the volume, we remove that line by editing the configuration file too, and we never run `qm set <vmid> --delete unusedN`. Then we run `qm pending <vmid>` again. The audit doesn't count an `unusedN` entry as a reference, so a leftover entry doesn't keep the conflict, and the audit says nothing about it. So we check with `qm pending` ourselves, and we count an `unusedN` entry as a reference whenever we decide to destroy a VM. `qm destroy` frees each volume that the VM's own configuration section, its `unusedN` entries, its vmstate, or its pending section names, but only when the volume's name carries the VM's VMID. With `--destroy-unreferenced-disks` it also frees every other volume on the enabled storages that carries that VMID, and the GUI's destroy dialog ticks that option by default. When we do destroy a VM, we run `qm destroy <vmid>` from the command line, where `--destroy-unreferenced-disks` is off unless we pass it. We never delete the volume to clear the refusal.

**A node reported offline**

```text
some cluster nodes could not be inspected: <node>, <node> (reported offline by /cluster/status)
```

This is a VM-scan issue, so it refuses every audit-gated call, `create_vm` included. The one exception is `create_disk` admission, which refuses only on a conflict, and even that exception ends once anything in the namespace has moved outside BOSH. While a node can't be scanned, the audit accepts no move, so every move outside BOSH, on any storage, raises a conflict that ends in `not a move: the VM scan is incomplete because <node> is reported offline, so another sighting could be hidden`. Once the node is back, the audit accepts a move on shared storage again when it meets the move rules. The audit cannot prove that an allocation has no second copy on a node it cannot read. A related issue, `cluster VM enumeration failed: could not list guests on node(s) <nodes>`, means the node was not reported offline but its guest listing failed. When one answer from PVE explains the failure, the issue reads `could not list guests on node <node> (<cause>)`, as in `(HTTP 403: Permission check failed)`. A failed guest listing leaves the audit with no guests at all, so `create_vm` refuses on the VM-scan issue while `create_disk` admission still goes ahead. We bring the node back, or we restore its API if it is up but unreachable. If the node is gone for good, we remove it from the cluster the way PVE documents, and the next audit no longer counts it.

**An unreadable VM configuration**

```text
VM <vmid> configuration could not be inspected on <node>: <error>
```

This is also a VM-scan issue. `<error>` is a safe description of what went wrong, which is an HTTP status with PVE's own message, `request timed out`, `connection to <host>:<port> failed`, `context deadline exceeded`, `context canceled`, or `unclassified error`. The message ends in `PVE returned an empty configuration` when the read succeeded but held nothing. We read the configuration ourselves with `pmx pve qemu config get <vmid> --node <node>`. An HTTP 403 means the CPI's token lacks `VM.Audit` on that VM, and an empty or unreadable configuration usually means a damaged file in `/etc/pve/qemu-server/` on that node. On releases before 0.9.0, a `does not exist` error for a VM that is no longer listed means the VM was deleted during the scan.

**Unproven visibility**

```text
cluster-wide VM and storage audit visibility is unproven: allocation audit requires propagated VM.Audit at /vms
```

The text after the colon says what the audit could not prove. When the token lacks a grant, it names the missing privilege and ACL path, for example `allocation audit requires Sys.Audit at /access`, or `allocation audit visibility is restricted at <path>` when an ACL narrows what the token can see. When one of the check's own reads failed, it names the read, the path, and the kind of failure instead, as in `could not read effective permissions at /access (context deadline exceeded)` or `could not read ACL entries at /access/acl (HTTP 500: <PVE message>)`. When PVE answered with something the CPI couldn't parse, it reads like `PVE returned malformed effective permissions at /vms`. A failed read says nothing about the token's grants, so we look at the PVE API on that node before we change any permissions. PVE filters listings by permission, so a listing the token cannot fully see proves nothing about absence. We grant what the message names, as [Multi-storage audit visibility](pve-api-permissions.md#multi-storage-audit-visibility) describes. The variants that end in `PVE client cannot prove audit visibility (CPI defect)` or `the audit visibility reader is unavailable (CPI defect)` are CPI bugs rather than cluster problems, so we keep the CPI log from `bosh task <id> --cpi` for them.

**Malformed provenance**

```text
VM <vmid> has malformed allocation provenance on <node>: <parse error>
VM <vmid> has malformed disk provenance on <node>: <parse error>
```

The first is a VM-scan issue about the `[bosh_storage_allocation]` block in the VM's Notes, and it refuses `create_vm`. The second is about the `bosh_disk_allocations` or `bosh_parked_disks` provenance, and it names the carrier or key that failed. It refuses `delete_vm`, `delete_disk`, the `create_vm` and `create_disk` retries that plan a new attempt, and the `storage-journal` decisions. It does not refuse `create_vm` admission, `create_disk` admission, or a Director retry that reads back an existing allocation. The parse error is one of the CPI's fixed texts, such as `ambiguous storage allocation provenance` or `malformed JSON provenance`. Both usually mean somebody edited the VM's Notes by hand. We read them with `pmx pve qemu config get <vmid> --node <node>` and restore the block exactly as the CPI wrote it, from a backup of the VM configuration if we have one. We should not delete the block to clear the refusal, because the marker is how the CPI recognizes its own VM.

## Two cpi-config entries on one cluster

Two cpi-config entries can point at the same PVE cluster, although that is not the multi-AZ shape, because each AZ is a separate cluster or standalone host. To spread VMs across the nodes of one cluster we use `placement.az_map` inside a single entry instead, as [Multi-Cluster Deployments](multi-cluster.md#per-entry-placement-and-node-spreading) describes. Entries that do share a cluster also share its VMID space, so the parker warnings in [Multi-Cluster Deployments](multi-cluster.md#parker-bands) apply to them. When two entries do share a cluster, PVE refuses a create for a VMID that already exists, so the entries can't collide on a VMID. What they can share is the cluster's parker band and its allocation journal namespace. The CPI warns about both and refuses neither, so the warnings below are prompts to review the entries rather than failures.

### Moving a parker band while parkers hold disks

Every fix below that touches a parker band follows one rule. We never move a band away from a parker that still holds a disk. The CPI recognizes a parker by its `bosh-parker` tag and by a VMID inside the configured band, and the parker prefix plays no part in that. Once the band no longer covers a parker, the CPI sees an ordinary VM holding the disk. `attach_disk`, `update_disk`, and `delete_disk` then refuse that disk with an error that says the VM "carries the bosh-parker tag but falls outside the configured parker band", so a deploy that needs the disk halts. The refusal stays until the band covers that parker again.

Widening a band so that it still covers every parker is safe. Changing a band to one that leaves out a parker is safe only when that parker holds no disks. When we need to move an entry's band, we follow these steps in order.

1. We run `python3 scripts/disk-audit --config /path/to/audit-config.json` with `parked_disk_vmid_range_start` and `parked_disk_vmid_range_end` in the audit config set to the band we are leaving. The `PARKER VMs` table lists every parker in that band with its `NODE`, and `EMPTY` reads `YES` for a parker that holds nothing.

2. We find every parker in that table that this Director owns, whatever its prefix. For each one, we read its tags with `pvesh get /nodes/<node>/qemu/<vmid>/config --output-format json | jq -r '.tags'`. A parker is ours when its tags include `director--<uuid>` with the UUID that `bosh env` prints for this Director. We also count a parker with no `director--` tag at all as ours, because a park adopts unattributed parkers too. The prefix doesn't narrow this list. A parker left behind by an earlier prefix change still carries our tag and can still hold our disks, and the CPI unparks by tag and band alone, so once the band moves this entry can't unpark a disk from any of them.

3. While any parker on that list holds a disk, we leave the band where it is. The list includes the parkers of any other cpi-config entry for this Director that shares the band, for the same reason. Those disks drain as the Director attaches or deletes them. If they don't drain, we choose a fix that keeps the band, such as a shared parker prefix.

4. When every parker on the list is empty, we run the audit and the tag check once more with no deploy running for this Director, change `pve_parked_disk_vmid_range_start` and `pve_parked_disk_vmid_range_end`, and deploy. A detach between the audit and the deploy could park a disk in the old band, which is why the second check runs with deploys stopped.

5. The parkers we emptied now sit outside the entry's band, and the warnings below keep naming them. We remove only the ones that no cpi-config entry of this Director still parks in. We confirm each one is still empty and remove it by following [Recovering empty parker VMs](operations.md#recovering-empty-parker-vms). We never remove a parker whose `director--` tag names another Director.

If a band already moved while disks were parked, the refusal names the parker VM, and we set the band back to one that covers it, as the refusal says. Then we follow the steps above. We never remove a parker to get rid of the refusal, because destroying a parker that holds disks deletes those disks.

### Parkers of another prefix sit inside the parker band

**Symptom**

```text
WARN parkers with another parker prefix sit inside this entry's parker band; either two cpi_config entries on this cluster share parked_disk_vmid_range and its VMIDs, or these are leftovers from a parker prefix change, and the two look the same from inside one entry. Leftover parkers drain as the Director attaches or deletes their disks. Never move a band away from parkers that still hold disks, because the CPI refuses to attach, update, or delete a disk parked outside the band  listing=list_parkers_for_node parker_band=90000-90999 parker_prefix=az1 count=2 parkers=pve1/90002(az2),pve2/90007(az2)
```

**Diagnosis**

The CPI read this from a parker listing it was already making. That is either a per-node listing that parking, a disk move, or the pool sweep makes (`listing=list_parkers_for_node`), or the cluster listing behind the provenance scan (`listing=provenance_scan`). The transfer-record lookup and the disk-key holder lookup read parker tags too, but they raise neither of these warnings. Each guest in `parkers` carries the `bosh-parker` tag and names another prefix by its `vm-prefix--` tag or by its `<prefix>-parker-<vmid>` name, and the prefix appears in parentheses. The sample stops at 20 guests, and `count` gives the full number. A parker that carries neither a prefix tag nor a parker-shaped name is left out, since its prefix would only be a guess.

Two configurations produce this warning. In the first, two entries share the band with different parker prefixes. A park matches on the prefix, so the entries never fill each other's parkers, and unparking goes by the tag and the band, so either entry can still reach the other's parked disks. The CPI warns about that configuration anyway, for two reasons. The entries allocate parker VMIDs from one range, so each one uses up the other's capacity and counts the other's parkers as foreign guests in its band. And from inside one entry, a sibling's parkers look exactly like the parkers a prefix change leaves behind, so the CPI can't tell a deliberate share from a stale one. In the second configuration, this entry's parker prefix changed, and the parkers created under the old prefix are still standing, as [Retiring parkers after a parker prefix change](operations.md#retiring-parkers-after-a-parker-prefix-change) describes.

A third cause is another BOSH Director on the same cluster. Every Director defaults to the same parker band, so two Directors share it unless one of them changes it. This warning covers only parkers with our Director's `director--` tag or with no `director--` tag. A parker whose tag names another Director, or any tagged parker when the call carries no Director UUID to compare with, gets its own warning, which [Parkers of another Director share the parker band](#parkers-of-another-director-share-the-parker-band) covers.

**Fix**

We look up which cpi-config entry, if any, uses the prefix in parentheses. Before we treat any parker as a leftover, we read its tags as step 2 of [Moving a parker band while parkers hold disks](#moving-a-parker-band-while-parkers-hold-disks) shows. A parker whose `director--` tag names another Director is never ours to remove.

- No entry uses it
  A parker with our `director--` tag, or with none, is a leftover from a prefix change. We change no configuration. They drain as the Director attaches or deletes their disks, and we remove each one once the audit shows it empty, by following [Recovering empty parker VMs](operations.md#recovering-empty-parker-vms). The warning stops when none is left.

- The two entries should share parkers
  We give them the same `pve_parker_prefix`. That is safe at any time, because no parker leaves the band. The renamed entry's old parkers become leftovers, and they keep the warning going until they drain and we remove them as above.

- The two entries should stay apart
  We give one entry its own `pve_parked_disk_vmid_range_start` and `pve_parked_disk_vmid_range_end`, as [Multi-Cluster Deployments](multi-cluster.md#disjoint-vmid-banding-the-multi-cluster-safety-pattern) describes. We do that only when no parker this Director owns in the old band holds a disk, whatever its prefix, and in the order [Moving a parker band while parkers hold disks](#moving-a-parker-band-while-parkers-hold-disks) gives.

### Parkers of another Director share the parker band

**Symptom**

```text
WARN parkers with another parker prefix and a director tag this call can't match to its own director share this entry's parker band; another BOSH Director on this cluster may own them and can park disks on them at any time, so never remove them. Give each Director its own parked_disk_vmid_range  listing=provenance_scan parker_band=90000-90999 parker_prefix=az1 director_known=true count=1 parkers=pve1/90004(bosh)
```

**Diagnosis**

Each guest in `parkers` carries the `bosh-parker` tag, another parker prefix, and a `director--` tag that doesn't name the Director making this call. That is usually a second BOSH Director on the same cluster that kept the default band. The CPI reads the tags from the listing it already made, so the check adds no PVE call. When `director_known=false`, the call carried no Director UUID, so the CPI couldn't compare and reports every director-tagged parker of another prefix here, including parkers of our own other entries. Our CPI never parks a disk on these parkers, because a park matches on the prefix and the Director attribution. The other Director's CPI does park on them, and it can do so at any moment.

**Fix**

We never remove or edit these parkers. The other Director can park a disk on one between our audit and a destroy, and `qm destroy --purge` would then delete that disk. We confirm the owner by comparing the UUID in each parker's `director--` tag with the UUID `bosh env` prints for each Director. To stop the warning, we give one Director its own `pve.parked_disk_vmid_range_start` and `pve.parked_disk_vmid_range_end`, following [Moving a parker band while parkers hold disks](#moving-a-parker-band-while-parkers-hold-disks) from that Director's side. When `director_known=false` and the UUID turns out to be ours, the parkers belong to another cpi-config entry of this Director, and [Parkers of another prefix sit inside the parker band](#parkers-of-another-prefix-sit-inside-the-parker-band) applies.

### Parkers with our director tag sit outside the parker band

**Symptom**

```text
WARN parkers carrying this director's tag and parker prefix sit outside the configured parker band; another cpi_config entry for this director may use a different parked_disk_vmid_range with the same prefix, or the band was moved while disks were parked. This entry refuses to attach, update, or delete a disk parked on one of them, so while they hold disks set parked_disk_vmid_range_start/end to cover them again instead of removing them. Remove a parker only after confirming it holds no disks, as Recovering empty parker VMs in operations.md describes  listing=provenance_scan parker_band=90000-90999 parker_prefix=az1 count=1 parkers=pve2/91500
```

**Diagnosis**

Each guest in `parkers` carries the `bosh-parker` tag, a `director--<uuid>` tag naming the Director that made the call, and the entry's own parker prefix, yet its VMID falls outside the band in `parker_band`. Either a second entry for the same Director uses the same parker prefix with a different band, or somebody moved this entry's band while disks were still parked. An unattributed parker outside the band is left out, because it could belong to anyone. The warning comes from a listing that reads no parker config, so it can't say whether these parkers still hold disks. This entry refuses `attach_disk`, `update_disk`, and `delete_disk` for any disk parked on them.

**Fix**

We run `python3 scripts/disk-audit` with the audit config's parked range set to cover the VMIDs in `parkers`, and read the `EMPTY` column for each of them.

- The band moved while disks were parked
  While any of these parkers holds a disk, we set `pve_parked_disk_vmid_range_start` and `pve_parked_disk_vmid_range_end` back to a band that covers them, so the CPI can unpark those disks again. We then follow [Moving a parker band while parkers hold disks](#moving-a-parker-band-while-parkers-hold-disks) if we still want the new band. Once a parker is empty and outside every band in use, we remove it by following [Recovering empty parker VMs](operations.md#recovering-empty-parker-vms), and the warning stops when none is left.

- A second entry uses the same prefix with another band
  The parkers belong to that entry, and we leave them alone. We either give the two entries one band that covers all of their parkers, which is safe because widening a band strands nothing, or give one entry its own `pve_parker_prefix`. A new prefix keeps every parker inside its band, but the old parkers keep this warning going until they drain and we remove them.

We never remove a parker that holds disks. Destroying it deletes the disks it holds.

### The journal namespace has a new entry binding

**Symptom**

```text
WARN allocation journal entry binding is new to this namespace, which has already recorded 1 other binding(s); two cpi_config entries on one cluster may share this storage_placement_namespace, or a prefix or VMID band was edited. Give each entry its own namespace or matching prefixes and bands. This warning appears once for each new binding, and storage-journal audit lists them all  namespace=director new_binding=... changed_fields=vm_prefix,parker_prefix recorded_bindings_count=1 recorded_bindings="vm_prefix=az2 ... first seen 2026-10-01T00:00:00Z"
```

`cpi storage-journal audit --summary` lists every recorded binding and adds a finding when there is more than one.

```text
entry binding 1: vm_prefix=az2 parker_prefix=az2 ... first seen 2026-10-01T00:00:00Z
entry binding 2: vm_prefix=az1 parker_prefix=az1 ... first seen 2026-10-02T09:30:00Z
entry binding finding: namespace has recorded 2 entry bindings, and the job-level configuration matches binding 2. Two cpi_config entries on this cluster may share storage_placement_namespace, or a prefix or VMID band was edited. This audit compares against the job-level configuration only, not the cpi_config entries. After confirming every binding but the current one came from an intended edit, delete entry-binding.json from the namespace directory to reset the set
```

**Diagnosis**

The CPI keeps an `entry-binding.json` file in each journal namespace. It holds the set of entry bindings that have admitted a `create_vm` or `create_disk` there, each with the time it was first seen. A binding is the VM prefix, the resolved parker prefix, and the VM, disk, and parked-disk VMID bands of one entry. The CPI adds a binding only after the audit admits the create, so a refused create records nothing. The first binding in a namespace is recorded quietly. Each later binding that is new to the set is added and logged once with this warning, and `changed_fields` compares it with the newest binding already recorded. A binding already in the set is never written again, so two entries that alternate creates warn once each and then stay quiet, and the audit keeps listing both.

The set holds up to 32 bindings. Past that, the CPI drops the oldest, and the warning names them in `dropped_bindings`. A process that finds the file's lock busy for more than a second skips the update without a warning, and a later create records the binding.

`storage-journal audit` loads only the job-level configuration. It can't see the cpi-config entries, so a namespace whose only binding came from a correctly configured entry can still show a finding that the binding differs from this configuration.

Related warnings can appear.

- `allocation journal entry binding is unreadable`
  The file failed the journal's checks. The CPI starts a fresh set holding the current binding.

- `allocation journal entry binding was written by a newer CPI release`
  A newer release wrote the file in a format this one doesn't read. The CPI leaves the file untouched and skips the check, so a downgrade never erases what the newer release recorded. The audit reports the same thing.

- `allocation journal entry binding could not be read` or `could not be recorded`
  A permission or filesystem problem got in the way. The CPI leaves the file alone and carries on with the create.

The file is advisory, so none of these ever fails a CPI call, and no journal record, scan, or recovery reads it.

**Fix**

When every binding but the current one came from an intended edit, we delete `entry-binding.json` from the namespace directory, and the next create records the current binding quietly. When two entries share the namespace, we have two quiet configurations. The first gives the entries the same prefixes and bands. The second gives one entry its own `pve_storage_placement_namespace`, as [Storage-set authorities across clusters](multi-cluster.md#storage-set-authorities-across-clusters) describes. Changing an entry's prefixes or bands to match brings in the parker rules above, so we follow [Moving a parker band while parkers hold disks](#moving-a-parker-band-while-parkers-hold-disks) for any band change.
