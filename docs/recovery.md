# Recovery Runbook

This runbook covers the storage-host agent, the CSI controller, and the CSI
node plugin. It is written for an operator with the admin mTLS certificate.
Never paste CHAP secrets, NVMe PSKs, or private keys into shell history,
tickets, chat, or command arguments that other users can read.

## Automatic recovery

On every agent start the agent:

1. verifies the registered volume groups;
2. activates every managed LV and waits for its device;
3. recreates every export recorded as `exported` in SQLite from the recorded
   target, portal, initiator, LUN/NSID, and active credential;
4. reinstalls NVMe/TCP TLS PSKs into the `.nvme` keyring;
5. observes every volume and export, marks unresolved mismatches as `drift`,
   and only then reports ready.

A periodic reconciliation pass also repairs a missing target or ACL for a
volume that is otherwise healthy. `TARGET_ABSENT` and `ACL_ABSENT` are
recoverable from SQLite without an administrator decision. Every other drift
reason remains administrator-only.

The agent never recreates a missing LV, never invents a new credential for an
existing export, and never edits configfs state that is not represented in
SQLite.

## Readiness and alerts

`GET /readyz` returns JSON:

```json
{
  "ready": true,
  "startup_complete": true,
  "volumes": 4,
  "exports": 3,
  "targets": 3,
  "drift_volumes": 0,
  "degraded": false,
  "observed_at": "2026-11-29T18:00:00Z"
}
```

`ready` is false while startup reconciliation is in progress and when SQLite
expects exports but the host observes no live targets. A host with zero
expected exports is ready so a new host can be provisioned. `degraded` is true
when volumes are in drift or some expected exports have no live target; the
remaining volumes can still serve.

Relevant Prometheus gauges:

- `kouja_ready`
- `kouja_volumes`
- `kouja_exports`
- `kouja_targets`
- `kouja_drift_volumes`

Recommended alerts:

- `kouja_ready == 0` for more than two scrape intervals.
- `kouja_drift_volumes > 0` for more than one reconcile interval.
- `kouja_exports > kouja_targets` for more than one reconcile interval.

Also alert on the CSI volume conditions described below.

## Never force-delete

`force=true` on `UnexportVolume`, `DeleteVolume`, or the admin delete/wipe
actions bypasses the live-session guard. It can tear down a session that still
has mounted or dirty data. Use it only after confirming that the node is gone
and that data loss is acceptable. Force is not a repair mechanism and must not
be the first response to drift.

Prefer, in order:

1. let the controller complete `ControllerUnpublishVolume` after Kubernetes
   releases the pod and `VolumeAttachment`;
2. use the CSI node plugin's unmount and logout path;
3. use `force=true` only with an explicit incident decision and an audit note.

Never run `lvremove --force`, `targetcli`/`nvmetcli` delete commands, or
`iscsiadm --logout` by hand while the agent owns the volume.

## Recoverable drift: target or ACL missing

The agent repairs this automatically. If it does not, check:

```sh
journalctl -u kouja-agent --since '15 min ago' | grep -E 'startup|repair|drift'
curl --http2 --cacert ca.crt --cert admin.crt --key admin.key \
  https://storage.example:9443/readyz
```

Then inspect the volume through the API and confirm the LV exists:

- `lv_absent` or a missing device means the LV is the problem; restore the
  backing device or LV first. Do not create an empty LV in place of a volume
  that should contain data.
- `CREDENTIAL_MISSING` means the active credential row is gone. Restore the
  state database and secret key from a backup. Do not generate a new secret
  over an existing export without rotating it through the API.
- `RESTORE_FAILED` or `RESTORE_TIMEOUT` means configfs or the target stack
  rejected the rebuild. Keep the target down, collect the agent log, and use
  `ResolveDrift` only after the target stack is healthy.

The admin-only escape hatch recreates a target from SQLite without rotating
the credential:

```sh
curl --http2 --cacert ca.crt --cert admin.crt --key admin.key \
  -X POST https://storage.example:9443/v1/admin/drift/<volume-id>:resolve \
  -H 'Content-Type: application/json' \
  -d '{"owner":"spiffe://kouja/caller/example","action":"RESOLVE_ACTION_RECREATE_EXPORT","reason":"operator repair after target loss"}'
```

The controller certificate deliberately cannot call this endpoint. If the CSI
controller reports the volume as unhealthy, an operator with the admin
certificate performs the repair.

## Non-recoverable drift

Use the admin `ResolveDrift` actions only after reading the observed state:

- `MARK_FAILED` when the volume should stop serving.
- `MARK_AVAILABLE` when the LV is present and the target is intentionally gone.
- `MARK_EXPORTED` when the LV, target, and ACL are present and correct.
- `MARK_DELETED` when the LV and target are both absent and the data is gone.
- `RETRY` for a failed operation whose cause is fixed.

Do not use a mark action to hide a missing LV or an initiator mismatch. Those
need an operator decision about the data and the consumer.

## Interrupted and stale operations

If the agent process exits or restarts while an operation is running, the
operation row cannot remain `running` after the new process starts. On startup
the agent marks every stale `running` operation `needs_attention` and its
volume `failed` with `OPERATION_NEEDS_ATTENTION`. The restart does not replay
partial side effects blindly.

Inspect the volume with `GetVolume`, confirm the LV, target, and export state,
then use the admin API with the admin certificate:

- `ResolveDrift` action `RETRY` re-arms the recorded operation when the observed
  state is safe to continue (for example, a create whose LV exists but was never
  exported).
- A `MARK_*` action records the intended state when the partially applied
  operation should not be replayed.

Caller cancellation and step timeouts are also journaled as `failed`, not left
`running`: an operation that performed a side effect uses a short detached
database write for its terminal state. Subsequent retries with the same
`request_id` therefore receive the recorded failure instead of
`OPERATION_IN_PROGRESS` forever.

The periodic reconciler also runs a storage-side-effect-free consistency
audit for operation rows. It considers a `running` row stale only when its
deadline has passed and this process is not executing it. Under the per-volume lock it
rechecks the row, marks it `needs_attention`, writes an audit row, logs a
warning, and increments `kouja_stale_operations_recovered_total`. If the row is
still the volume's latest operation and the volume is in a transitional state
(`creating`, `exporting`, `unexporting`, `resizing`, or `deleting`), the volume
is marked `failed` with `OPERATION_NEEDS_ATTENTION`. It never retries an
operation, changes an export, or deletes an LV or target. Live operations are
protected by an in-process active-operation registry and the per-volume lock.

## CSI node and controller restarts

The agent rebuilds targets from SQLite on start. The CSI node plugin persists
its connection map at:

```
/var/lib/kubelet/plugins/kouja.csi.voidstarit.com/connections.json
```

The file is written with mode `0600` and is removed/updated on unpublish. It
lets `NodeUnpublishVolume` log out and delete the iSCSI node entry after the
plugin process restarts. Unpublish and delete are also idempotent when the
agent target is already absent.

At startup the node plugin re-logs in recorded iSCSI sessions whose
`node.startup` is `manual` and whose session is gone. This covers a volume that
stayed mounted through a storage outage: kubelet only calls
`NodePublishVolume` for new attachments, so the plugin, not kubelet, has to
restore the session. Automatic/onboot sessions are left to `iscsid`. Check the
recovery in the node plugin log:

```sh
kubectl -n kouja-csi logs ds/kouja-csi-node -c kouja-node | grep -E 'reconcil|reconnect'
```

If a manual session was not restored, confirm the node record still exists and
is manual, and that the agent target is back:

```sh
iscsiadm -m node -T <target> -p <portal> -o show | grep node.startup
iscsiadm -m session
```

Restarting the node plugin daemon triggers another reconciliation pass; it does
not require deleting the pod or the PVC.

The default node path is set by `--state-file`; pass an empty value only for
ephemeral test installations.

## CSI volume health

The controller implements `ControllerGetVolume` and reports a CSI
`VolumeCondition` with `Abnormal: true` when the agent reports drift. The node
plugin implements `NodeGetVolumeStats` and reports `Abnormal: true` when the
mount path is inaccessible, the filesystem is mounted read-only, or filesystem
statistics are unavailable.

Deploy the SIG Storage external-health-monitor controller and node sidecars to
turn those conditions into Kubernetes events. Example alerting:

- a `VolumeConditionAbnormal` event for any volume;
- a pod whose volume was mounted read-only for more than one scrape interval;
- a node with `NodeGetVolumeStats` returning an abnormal condition.

A pod normally stays `Running` when its storage fails; Kubernetes does not
evict a pod merely because a CSI volume reports abnormal. Use the
external-health-monitor events for alerting and an operator or policy
controller for eviction. Do not rely on the pod phase alone.
