# kouja

[![CI](https://github.com/voidstarit/kouja/actions/workflows/ci.yml/badge.svg)](https://github.com/voidstarit/kouja/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/go-1.26%2B-00ADD8?logo=go)](https://go.dev/)
[![License: Dual Apache-2.0 / Commercial](https://img.shields.io/badge/license-Apache--2.0%20%2F%20Commercial-blue.svg)](#license)

**kouja is a per-host block-storage agent for Linux.** It creates thick LVM
logical volumes and exports them to one initiator over iSCSI with CHAP or
NVMe-oF/TCP with TLS 1.3 PSK. It exposes an mTLS gRPC and HTTP/JSON API and
includes a Kubernetes CSI driver.

kouja is deliberately small in scope: there is no cluster membership, no
peer-to-peer coordination, and no scheduler inside the agent. The caller owns
placement and decides which host should receive a volume. Each storage host
runs its own `kouja-agent`, its own SQLite database, and its own target
configuration.

> **Status:** early public preview (Stage 2). The data paths, CSI driver,
> placement records, credential grants, and online expansion are implemented
> and tested, but the API and deployment manifests may still change.

## Why kouja?

A storage host needs four things that are easy to get subtly wrong:

1. Allocate a real block device and remember who owns it.
2. Configure LIO or nvmet exactly once, including ACLs, LUNs, portals, and TLS.
3. Recover that state after a reboot without silently changing ownership.
4. Hand a caller a credential without putting the secret everywhere.

kouja treats the SQLite database as the authority for intent and ownership. The
kernel target state is observed and reported as `drift` when it disagrees; kouja
does not silently repair a disagreement. Changes are journaled, idempotent, and
serialized per volume and per volume group.

## What it does

| Capability | Behavior |
|---|---|
| Storage | Thick LVM logical volumes in administrator-registered volume groups. |
| iSCSI | LIO target with CHAP, one initiator, explicit ACLs, and session checks. |
| NVMe-oF | nvmet subsystem over TCP with TLS 1.3 PSK and one host NQN. |
| Control API | gRPC and generated HTTP/JSON on one mTLS listener. |
| State | SQLite with WAL, foreign keys, full synchronous writes, and backups. |
| Credentials | AES-256-GCM encrypted at rest; per-attachment rotation; node grants. |
| Recovery | Startup restore of recorded exports, automatic target/ACL repair, drift reporting, and admin actions. |
| Kubernetes | CSI controller and node plugin for provisioning, attach/detach, mount, expansion, and cleanup. |
| Observability | `/healthz`, `/readyz`, mTLS and optional plaintext metrics listeners, OpenTelemetry per-LV metrics, structured logs, and audit rows. |
| Local admin UI | Optional loopback-only configuration and status page; no authentication, disabled by default. |

Not supported by v1: thin provisioning, snapshots, clones, replication,
multi-initiator/RWX volumes, automatic high availability, or encryption of data
at rest. A host is a single point of failure for the volumes on it.

## Architecture

```text
                        mTLS control API
  caller (VM control plane)  ──────────────────┐
  Kubernetes CSI    ──────────────────────────┤
                                               ▼
                                      ┌─────────────────┐
                                      │   kouja-agent   │
                                      │  (root, systemd)│
                                      └────────┬────────┘
                                               │
                 ┌─────────────────────────────┼───────────────────────────┐
                 ▼                             ▼                           ▼
          SQLite state                    LVM backend                 Target adapters
     intent, ownership, grants      thick LVs, capacity       LIO / nvmet configfs
                 │
                 ▼
          AES-GCM secret key

  iSCSI:     initiator  ── CHAP ──────────────► LIO portal :3260
  NVMe-oF:   initiator  ── TLS 1.3 PSK ───────► nvmet portal :4420
```

The CSI driver is deliberately outside the storage host. The controller selects
an agent from a static host list or DNS SRV record, records the placement in a
cluster-scoped `KoujaVolumePlacement` resource, and grants the scheduled node
access to the volume credential. The node plugin authenticates to the agent and
performs the iSCSI login or NVMe/TCP TLS connect.

## Requirements

### Storage host

The reference host is **Debian 13 with Linux 6.12**. Debian 12/Linux 6.1 is not
supported for the TLS-required NVMe path.

- `lvm2`
- kernel target support for `target_core_mod`, `target_core_iblock`,
  `iscsi_target_mod`, `nvmet`, and `nvmet_tcp`, either built in (`=y`) or
  loaded as modules (`=m`)
- `CONFIG_NVME_TARGET_TCP_TLS=y` for NVMe/TCP
- `ktls-utils` with `tlshd` active for NVMe/TCP
- `nvme-cli` for PSK generation and validation
- configfs mounted at `/sys/kernel/config`
- one or more LVM volume groups dedicated to kouja; do not point kouja at the root VG
- a server certificate, server private key, and client CA for mTLS

### Initiator nodes

- iSCSI: `open-iscsi`/`iscsid` and the `iscsi_tcp` module
- NVMe/TCP: `nvme-cli`, `ktls-utils`, an active `tlshd`, and the
  `nvme_tcp`/`nvme_fabrics` modules
- a client certificate trusted by the agent's client CA

`tlshd` is required on **both** the target and the initiator for NVMe/TCP.
Without it the kernel reports `failed to start TLS: -3` even when the PSK is
correct.

See [Kernel and Host Support](docs/kernel.md) for the tested matrix and
configfs details.

## Build from source

Go 1.26 or newer is required.

```sh
git clone https://github.com/voidstarit/kouja.git
cd kouja

make all                # build the embedded UI, binaries, bin/kouja-init.sh, and bin/config.example.yaml (Node 22.12)
make build              # build the Preact UI, then all Go packages (Node 22.12)
make build-go           # Go-only build with the fallback admin page, no Node
make test               # unit tests
make test-bdd           # Ginkgo/Gomega BDD suite
make coverage-check     # enforce >= 80% coverage under ./internal
make lint               # go vet + golangci-lint
```

All unit test packages now run through [Ginkgo](https://onsi.github.io/ginkgo/)
suites; the existing case functions execute through Ginkgo's `GinkgoTB` adapter.
The BDD-style suite in `test/bdd` uses [Gomega](https://onsi.github.io/gomega/)
assertions to exercise the public volume lifecycle: create/export,
active-session refusal, credential rotation, and delete. GoMock is not required
yet because the core interfaces are covered by focused in-package test doubles.

`make tools` installs the optional protobuf, CRD, and lint tools. Add
`$(go env GOPATH)/bin` to `PATH` before running `make lint` or `make proto`.

To create standalone binaries explicitly:

```sh
mkdir -p bin
CGO_ENABLED=0 go build -trimpath -o bin/kouja-agent ./cmd/kouja-agent
CGO_ENABLED=0 go build -trimpath -o bin/kouja-backup ./cmd/kouja-backup
CGO_ENABLED=0 go build -trimpath -o bin/kouja-csi-controller ./cmd/kouja-csi-controller
CGO_ENABLED=0 go build -trimpath -o bin/kouja-csi-node ./cmd/kouja-csi-node
CGO_ENABLED=0 go build -trimpath -o bin/kouja-restore ./cmd/kouja-restore
```

Protocol generation and CRD generation require the tools installed by
`make tools`, followed by `make proto` and `make generate`.

## Client SDK

Generated gRPC stubs and the HTTP/JSON gateway live in `gen/kouja/v1`. The
merged OpenAPI 2.0 document is generated at
`gen/openapi/openapi.swagger.json`. The generated `gen/client` package wraps
both transports with mTLS helpers and typed methods for every RPC:

```go
grpcClient, err := client.NewGRPCFromFiles(target, certFile, keyFile, caFile)
httpClient, err := client.NewHTTPFromFiles("https://"+target, certFile, keyFile, caFile)
```

See [Client SDK](docs/clients.md) for complete examples, request-ID
propagation, and regeneration instructions. Error reasons and retryability are
documented in [Client Errors and Retries](docs/client-errors.md).

## Local admin UI

The optional admin UI is embedded in `kouja-agent` and is disabled by default.
Enable it only on a single-administrator host:

```yaml
admin_ui:
  enabled: true
  address: 127.0.0.1:9444
  client_cert_dir: /etc/kouja/tls/clients
  client_ca_key_file: /etc/kouja/tls/ca.key
```

Restart the agent once, then open `http://127.0.0.1:9444`. The listener is
loopback-only and has **no authentication**. Any local process that can reach
it can rewrite the root-owned configuration and change live VG/class mappings;
this is a root-equivalent trust boundary. Do not proxy or port-forward it, and
do not use it on a host with untrusted local users or host-network containers.
The accepted deployment precondition is a single-administrator host with no
SSRF-capable local service.

The UI shows per-volume state, serving status, sessions, observations, VGs,
iSCSI enablement/IQN/portals, the TLS server certificate’s DNS/IP subject
alternative names, client certificate files, and problem operations. It also
shows live iSCSI traffic from LIO configfs: cumulative read/write bytes,
commands, session RX/TX, sampled read/write/command rates, LUN status, and
login/session/abort/reset error counters. It also shows established client
IP/port connections, matched to the target and initiator where the session
endpoint is unambiguous. These counters are best-effort and never block the
status view. Each live iSCSI target has a **Disable** action: it force-removes
the live LIO target and drops active sessions while retaining the volume and
export definition in SQLite. The volume row then shows **Enable target** to
recreate the target from the stored definition and reinstall the same CHAP
credential.
It can edit the full YAML file with validation and atomic writes, and it can
register/deregister VGs and add/remove class mappings live through the same VG
logic as the mTLS admin API. It never restarts the service. A binding-socket
change sets `restart_required`; restart manually with
`systemctl restart kouja-agent`. Other startup-bound changes produce warnings.

Client certificates are listed from `admin_ui.client_cert_dir` (default:
`<tls cert directory>/clients`). Only regular `.crt`, `.key`, and `.pem` files
directly inside that directory are downloadable; symlinks, the CA key, and the
server private key are never exposed. The public client CA
(`listen.tls.client_ca_file`) is available from
**Configuration → Client certificates → Download client CA** or directly at
`GET /api/ca`. The list includes client private keys, so keep that directory
root-owned at `0700` and treat downloads as sensitive.

The same panel can issue a new **client (caller)** or **admin** certificate.
It signs a new client keypair with the configured client CA private key
(`admin_ui.client_ca_key_file`, default `<directory of client_ca_file>/ca.key`),
writes the `.crt` and `.key` files into `client_cert_dir`, and leaves both
available for download. The CA private key must be root-owned at `0600` (or
stricter); it is never listed or served. Existing files are never overwritten.
`.bak` is the immediate pre-save copy; `.last-good` is the startup
configuration that last reached readiness. Live class changes may need to be
reapplied after a failed-start recovery.

`make build` requires Node 22.12 and builds the embedded UI. `make build-go`
builds without Node and serves the fallback page from `internal/adminui`.

## Install the agent

### 1. Prepare the host

Create or choose an LVM volume group, and load the target stack:

```sh
sudo vgcreate kouja /dev/disk/by-id/<your-disk>
sudo mountpoint -q /sys/kernel/config || sudo mount -t configfs none /sys/kernel/config

sudo modprobe target_core_mod
sudo modprobe target_core_iblock
sudo modprobe iscsi_target_mod
sudo modprobe nvmet
sudo modprobe nvmet_tcp

sudo systemctl enable --now tlshd
```

Make sure `/etc/tlshd.conf` includes the `.nvme` keyring:

```ini
[authenticate]
keyrings=.nvme
```

### 2. Initialize TLS and configuration

The fastest path on a fresh host is the interactive initializer shipped with
the release binaries:

```sh
sudo ./bin/kouja-init.sh
# or, from a checkout:
sudo ./deploy/kouja-init.sh
```

It requires `openssl` and walks through the configuration step by step, then:

- generates a local test CA, server certificate, and `client-ca.crt`;
- generates an admin client certificate and a caller client certificate by
  default, with optional controller and node client certificates;
- writes the certificate files under `/etc/kouja/tls` with private keys at
  `0600` and the TLS directory at `0700`;
- validates the generated YAML with `kouja-agent --check-config`;
- backs up any existing config and installs `/etc/kouja/config.yaml` at `0600`.

The generated CA is a convenience for a self-contained host. For production,
prefer your operator PKI and choose the “use existing certificate files” path,
or install the files manually:

```text
/etc/kouja/tls/server.crt       # server certificate
/etc/kouja/tls/server.key       # server private key
/etc/kouja/tls/client-ca.crt    # CA used to verify API client certificates
```

The server certificate must include the DNS names and IP addresses clients use
to reach the agent. Client certificate URI SANs determine roles:

- `spiffe://kouja/admin/<name>` — administrator
- `spiffe://kouja/caller/<name>` — volume caller
- `spiffe://kouja/controller/<name>` — CSI controller
- `spiffe://kouja/node/<name>` — CSI node

You can validate any configuration, including one written by hand, without
starting the agent:

```sh
bin/kouja-agent --config /etc/kouja/config.yaml --check-config
```

The generated CA certificate is public and can be copied to clients manually:

```sh
sudo cat /etc/kouja/tls/client-ca.crt
# or
scp root@storage-host:/etc/kouja/tls/client-ca.crt .
```

When the admin UI is enabled, use **Configuration → Client certificates →
Download client CA**. The CA private key (`ca.key`) is never served by the UI.

`make all` places the initializer, the release binaries, and
`bin/config.example.yaml` in `bin/`.

### 3. Run the installer

From the repository root:

```sh
sudo ./deploy/install/install.sh bin/kouja-agent
```

The installer:

- installs `kouja-agent`, `kouja-backup`, and `kouja-restore` when built;
- installs the systemd units, backup timer, and tmpfiles configuration;
- creates `/etc/kouja`, `/var/lib/kouja`, and the backup directory;
- creates a starter `/etc/kouja/config.yaml` if one does not exist;
- disables the legacy `target.service`;
- enables and starts `kouja-agent.service` and `kouja-backup.timer`.

The installer itself does **not** create certificates or register volume
groups; `kouja-init.sh` is the separate interactive helper for that. If you
install first, run the initializer afterward and restart:

```sh
sudoedit /etc/kouja/config.yaml
sudo systemctl restart kouja-agent
sudo journalctl -u kouja-agent -f
```

A minimal iSCSI configuration:

```yaml
host_id_file: /var/lib/kouja/host-id
data_dir: /var/lib/kouja
secret_key_file: /var/lib/kouja/secret.key
emergency_log: /var/lib/kouja/emergency.log

listen:
  address: 0.0.0.0:9443
  tls:
    cert_file: /etc/kouja/tls/server.crt
    key_file: /etc/kouja/tls/server.key
    client_ca_file: /etc/kouja/tls/client-ca.crt
    min_version: TLS1.3

storage:
  headroom_percent: 5
  headroom_min_bytes: 1073741824
  wipe_timeout_seconds: 1800
  vgs: [kouja]

targets:
  iscsi:
    enabled: true
    iqn_prefix: iqn.2026-11.io.kouja
    portals:
      - address: 0.0.0.0
        port: 3260

operations:
  max_attempts: 3
  total_timeout_seconds: 300

admission:
  max_concurrent_operations: 64
  per_caller_operations: 10
  capacity_requests_per_second: 10

state:
  backup_dir: /var/lib/kouja/backups
  backup_target: ""
```

For NVMe/TCP, add:

```yaml
targets:
  iscsi:
    enabled: true
    iqn_prefix: iqn.2026-11.io.kouja
    portals:
      - address: 0.0.0.0
        port: 3260
  nvme_tcp:
    enabled: true
    nqn_prefix: nqn.2026-11.io.kouja
    portals:
      - address: 0.0.0.0
        port: 4420
    tls:
      enabled: true
      keyring: .nvme
      tlshd_service: tlshd
```

The VGs listed under `storage.vgs` are registered on startup. An administrator
can also register one through the admin API.

### Multiple storage classes on one host

A single agent can serve several LVM backends. Map a stable class name to each
volume group, for example the NVMe, SSD, and HDD pools on one physical machine:

```yaml
storage:
  headroom_percent: 5
  headroom_min_bytes: 1073741824
  wipe_timeout_seconds: 1800
  classes:
    nvme: kouja-nvme
    ssd: kouja-ssd
    hdd: kouja-hdd
```

The VGs referenced by `classes` are added to the first-start registration set.

```sh
sudo vgcreate kouja-nvme /dev/disk/by-id/<nvme-device>
sudo vgcreate kouja-ssd  /dev/disk/by-id/<ssd-device>
sudo vgcreate kouja-hdd  /dev/disk/by-id/<hdd-device>
```

Callers select a class in the API with `storage_class`, or in Kubernetes with
the StorageClass parameter `class`. The agent resolves the class to its VG and
reports the class on capacity and volume responses. A raw `vg` parameter still
works for existing callers; when no class map is configured, the VG name is
used as its own class. The VG remains the durable backend identity; the class
is the selection and presentation label.

## API quick start

All API calls require a client certificate trusted by the agent. A caller with
the `admin` role can create and inspect volumes.

Check readiness and capacity:

```sh
CURL=(curl --http2 --cacert ca.crt --cert admin.crt --key admin.key)

"${CURL[@]}" https://storage.example:9443/healthz
"${CURL[@]}" https://storage.example:9443/v1/info
"${CURL[@]}" https://storage.example:9443/v1/capacity
"${CURL[@]}" https://storage.example:9443/v1/storage-classes
```

`GET /v1/storage-classes` is available to any authenticated client, not only
administrators. It returns the configured class name, backing VG, availability,
and capacity:

```json
{
  "classes": [
    {
      "name": "hdd",
      "vgName": "kouja-hdd",
      "vgState": "active",
      "allocatableBytes": "264241152",
      "maxVolumeBytes": "264241152"
    }
  ]
}
```

Create and export a 1 GiB iSCSI volume:

```sh
"${CURL[@]}" -X POST \
  -H 'Content-Type: application/json' \
  -d '{
    "volumeId": "example-1",
    "sizeBytes": 1073741824,
    "vg": "kouja",
    "export": true,
    "protocol": "PROTOCOL_ISCSI",
    "initiator": "iqn.2026-11.io.example:consumer",
    "wipe": false
  }' \
  "https://storage.example:9443/v1/volumes"
```

For NVMe/TCP, use `"protocol": "PROTOCOL_NVME_TCP"` and an NQN as
`initiator`.

Fetch the connection information and current credential:

```sh
"${CURL[@]}" "https://storage.example:9443/v1/volumes/example-1"
"${CURL[@]}" "https://storage.example:9443/v1/volumes/example-1/credential"
```

On the consumer, configure CHAP and log in to the returned target and portal.
For NVMe/TCP, install the PSK and connect with `nvme connect --tls`; the
end-to-end record in [docs/e2e.md](docs/e2e.md) shows the exact handshake and
commands.

Other useful endpoints:

```text
POST   /v1/volumes/{id}:export
POST   /v1/volumes/{id}:unexport
POST   /v1/volumes/{id}:resize
POST   /v1/volumes/{id}:rotate-credential
DELETE /v1/volumes/{id}
GET    /v1/volumes
GET    /v1/volumes/{id}/credential
GET    /v1/capacity
GET    /v1/storage-classes
POST   /v1/admin/vgs
GET    /v1/admin/vgs
POST   /v1/admin/drift/{id}:resolve
```

The protobuf contract is in [`proto/kouja/v1`](proto/kouja/v1).

## Kubernetes CSI

The in-project CSI driver name is `kouja.csi.voidstarit.com`. It provides:

- dynamic provisioning and deletion;
- controller attach/detach;
- `ReadWriteOncePod` access mode (one pod per volume) and the legacy `SINGLE_NODE_WRITER` capability required for CSI sidecar compatibility;
- iSCSI or NVMe/TCP node connection and mounting;
- durable `KoujaVolumePlacement` records;
- static host lists or DNS SRV discovery;
- per-node credential grants;
- online expansion with the external-resizer;
- periodic cleanup of unreferenced kouja volumes and leftover placement records;
- `nodeFailurePolicy: wait` or `force` for node failures.

### Build the CSI images

Release builds publish an unprivileged `csi-controller` image for the
controller Deployment, plus a combined `csi-driver` image containing both
plugins; see [Releases](docs/releases.md).

The root `Dockerfile` compiles the controller and copies only that binary into
a minimal image that runs as UID/GID 65532:

```sh
docker build --target csi-controller -t kouja/csi-controller:latest .
```

The node plugin image is built from the node Dockerfile, which expects the
binary in its build context:

```sh
mkdir -p build/csi-node

CGO_ENABLED=0 go build -trimpath -o build/csi-node/kouja-csi-node ./cmd/kouja-csi-node
cp deploy/kubernetes/csi/Dockerfile.node build/csi-node/Dockerfile
cp deploy/kubernetes/csi/entrypoint-node.sh build/csi-node/

docker build -t kouja/csi-node:latest build/csi-node
```

Push the images to a registry reachable by the cluster, or load them into the
node runtime. The sample manifest points the controller at
`ghcr.io/voidstarit/csi-controller:v0.3.3`; replace that with the release tag
you publish, or with the locally built tag. Published images use immutable
version tags only; no `latest` or `major.minor` tags are pushed.

### Prepare Kubernetes secrets

Create the namespace, the placement CRD, and two TLS Secrets. The controller
Secret contains the controller client certificate. Each node Secret contains a
node certificate whose URI SAN is `spiffe://kouja/node/<node-name>`.

```sh
kubectl apply -f deploy/kubernetes/crd-koujavolumeplacement.yaml
kubectl create namespace kouja-csi

kubectl -n kouja-csi create secret generic kouja-csi-tls \
  --from-file=ca.crt=controller-ca.crt \
  --from-file=tls.crt=controller.crt \
  --from-file=tls.key=controller.key

kubectl -n kouja-csi create secret generic kouja-csi-node-tls \
  --from-file=ca.crt=node-ca.crt \
  --from-file=tls.crt=node.crt \
  --from-file=tls.key=node.key
```

The sample manifest uses one node Secret. For a multi-node cluster, provide a
matching per-node Secret and project it into the DaemonSet, or use an external
certificate controller.

### Configure and install the driver

Edit `deploy/kubernetes/csi/kouja-csi.yaml` before applying it:

- set the controller `--hosts` list or `--srv-record`;
- set the node `--agent-endpoint`;
- set the StorageClass `initiator` to the node IQN/NQN;
- set the image names to the images built above;
- choose `protocol: iscsi` or `protocol: nvme-tcp`.

Then apply:

```sh
kubectl apply -f deploy/kubernetes/csi/kouja-csi.yaml
kubectl -n kouja-csi rollout status deploy/kouja-csi-controller
kubectl -n kouja-csi rollout status ds/kouja-csi-node
kubectl get storageclass kouja-e2e kouja-nvme
```

Each node using NVMe/TCP must have `tlshd` active. Each node using iSCSI must
have `iscsid` active. The node plugin mounts the host `/dev`, `/run`,
`/etc/iscsi`, and `/etc/nvme`; it does not create kernel sessions from a Docker
network namespace. A kind node is therefore not a supported full data-path
environment. Use a real VM or k3s installed directly on the host.

See [docs/csi.md](docs/csi.md) for the full StorageClass parameter reference,
credential-rotation behavior, placement, grants, and node-failure semantics.

## Testing

Fast, non-destructive checks:

```sh
make test
make coverage-check
make lint
```

`make coverage-check` enforces at least 80% statement coverage across
`./internal/...`; generated protobuf code and command entry points are excluded
from that gate. The CI workflow uploads `coverage.out` as an artifact.

Integration tests require root and disposable loop devices:

```sh
make integration
```

They create a temporary loop-backed VG and real LIO/nvmet objects. Do not run
them on a production host.

The CSI end-to-end test runs against an existing kubeconfig and installed
driver:

```sh
KOUJA_E2E=1 KOUJA_E2E_STORAGECLASS=kouja-e2e \
  go test -tags=e2e -v ./test/e2e
```

Set `KOUJA_E2E_STORAGECLASS=kouja-nvme` for the NVMe/TCP StorageClass. The
disposable VM probes under `hack/phase0-*` are destructive test aids; read
them before running.

The CI workflow is [`.github/workflows/ci.yml`](.github/workflows/ci.yml). It
runs unit tests, the coverage gate, formatting, `go vet`, and `golangci-lint`.

## Operations and recovery

- **State:** `/var/lib/kouja/state.db` is authoritative for volume ownership,
  exports, operations, credentials, grants, and audit records.
- **Credentials:** `/var/lib/kouja/secret.key` is separate from SQLite and must
  be backed up independently. Without it, encrypted credentials cannot be
  recovered.
- **Backups:** `kouja-backup` runs from `kouja-backup.timer`. Set
  `state.backup_target` to an off-host directory. Backups include the database,
  key, host ID, and a `restore.json` manifest. The worker does not run inside
  `kouja-agent`.
- **Health:** `/healthz` is liveness. `/readyz` returns JSON with readiness,
  volume, export, target, and drift counts; it is not ready while startup
  reconciliation runs and when SQLite expects exports but the host observes no
  live targets. `/metrics` exposes `kouja_ready`, `kouja_volumes`,
  `kouja_exports`, `kouja_targets`, and `kouja_drift_volumes`.
- **Drift:** if an LV, target, ACL, namespace, size, or initiator disagrees with
  the database, the volume enters `drift`. A missing target or ACL is repaired
  automatically from SQLite. Other drift reasons require an administrator
  (`RETRY`, `RECREATE_EXPORT`, or an explicit mark action); never edit configfs
  by hand.
- **Restart:** the agent always restores SQLite intent, reactivates LVs,
  reinstalls NVMe PSKs, and recreates recorded exports and ACLs. The host UUID
  is stable across reboots. The CSI node plugin persists its connection map so
  unpublish survives a plugin restart, and on startup it re-logs in recorded
  manual iSCSI sessions that a storage outage left down.
- **Never force-delete:** `force=true` bypasses the live-session guard and can
  destroy data on an active mount. Use it only after confirming the node is
  gone and data loss is acceptable; it is not a drift repair path.
- **Node failure:** `nodeFailurePolicy: wait` preserves an unreachable node's
  export. `force` allows the controller to force-unexport after Kubernetes has
  marked the node NotReady or out-of-service; Kubernetes must still release the
  old pod and VolumeAttachment.

See [docs/recovery.md](docs/recovery.md) for the operator runbook, readiness
alerting, credential-safe repair, and CSI volume health guidance.

The agent runs as root because LVM and configfs require it. Put the control API
on a management network and the iSCSI/NVMe portals on a storage network. CHAP
does not encrypt iSCSI payloads; use an isolated storage network or IPsec for
iSCSI. NVMe/TCP uses TLS 1.3.

## Repository layout

```text
cmd/                         agent, backup, restore, and CSI entry points
internal/agent/              API services, reconciliation, admission, startup
internal/lvm/                LVM command backend
internal/target/             direct configfs iSCSI and nvmet adapters
internal/operations/         journaled, idempotent volume operations
internal/state/              SQLite schema and persistence
internal/credential/         encrypted credential storage and rotation
internal/csi/                CSI controller and node implementation
proto/kouja/v1/              protobuf API contract
deploy/kubernetes/           CRD and CSI manifests
deploy/systemd/              agent, backup service, and timer units
test/                        unit, integration, e2e, fault, and CSI suites
docs/                        design, kernel, CSI, and validation records
```

## Documentation

- [Design](docs/designs/kouja.md) — architecture, state model, API, failure
  behavior, and implementation plan
- [CSI driver](docs/csi.md) — StorageClass parameters and Kubernetes behavior
- [Kernel and host support](docs/kernel.md) — kernel, package, and configfs
  requirements
- [End-to-end validation](docs/e2e.md) — tested iSCSI, NVMe/TCP, CSI, drain,
  node-failure, and expansion runs
- [OpenTelemetry metrics](docs/observability.md) — per-LV pull metrics and
  configuration
- [Releases](docs/releases.md) — tagging, static binary builds, release
  archives, and container images
- [Phase 0 readiness](docs/phase0.md) — kernel matrix and validation findings
- [Target-manager decision](docs/decisions/target-manager.md) — why kouja uses
  direct configfs instead of targetcli/nvmetcli

## Limitations

- No high availability: each volume is tied to one storage host.
- No snapshots, clones, replication, thin provisioning, or multi-initiator/RWX.
- No data-at-rest encryption; TLS-PSK protects transport only.
- nvmet does not expose session counts on the supported Linux 6.12 kernel, so
  NVMe teardown uses an explicit force path and reports `SESSION_UNKNOWN`.
- Per-node certificate issuance is not automated; the sample manifest uses one
  node Secret for a single-node test.
- The CSI controller needs a usable Kubernetes client for placement and
  attachment generation; without it, it falls back to a legacy static mode.
- The project is early; review the design and test record before production use.

## License

kouja is **dual-licensed**:

- **Apache License 2.0** — the public open-source license. The full text is in
  [`LICENSE`](LICENSE).
- **Commercial/proprietary license** — held by **Void Star IT Inc.** for
  commercial use. The Apache 2.0 license does not grant these commercial
  terms; contact Void Star IT Inc. for commercial licensing details.

The Apache 2.0 option applies to the source distributed in this repository.
The proprietary option is kept by Void Star IT Inc. and is not granted by
this repository.
