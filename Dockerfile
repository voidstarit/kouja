# syntax=docker/dockerfile:1

# Three runtime images are built from this file:
#
#   docker build --target kouja-agent    -t kouja-agent    .
#   docker build --target csi-controller -t csi-controller .
#   docker build --target csi-driver     -t csi-driver     .
#
# kouja-agent contains the host-side commands (kouja-agent, kouja-backup, and
# kouja-restore). csi-driver contains the Kubernetes CSI controller and node
# plugins. csi-controller is the control-plane-only image for the Kubernetes
# Deployment: it speaks gRPC over the CSI socket and mTLS to the agents, never
# touches block devices, and runs unprivileged.
#
# The agent and CSI node are host-level services: they manage LVM volume
# groups, write LIO and nvmet configfs trees, and run as root. Those images
# therefore include the client tooling those commands shell out to, but they
# still need the host's kernel modules, configfs, and block devices to do
# useful work.

ARG ALPINE_VERSION=3.24
ARG GO_VERSION=1.26
ARG NODE_VERSION=22

# ---------------------------------------------------------------------------
# Build the Preact admin UI that is embedded into the agent binary.
# ---------------------------------------------------------------------------
FROM node:${NODE_VERSION}-alpine AS ui

WORKDIR /src

COPY web/package.json web/package-lock.json ./web/
RUN npm --prefix web ci

COPY web ./web
RUN npm --prefix web run build

# ---------------------------------------------------------------------------
# Compile the host-side commands statically. Only these three binaries are
# present in the kouja-agent image.
# ---------------------------------------------------------------------------
FROM golang:${GO_VERSION}-alpine AS build-agent

RUN apk add --no-cache ca-certificates git

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# The UI stage writes to internal/adminui/assets, which assets.go embeds.
# Copy it after the source so the freshly built bundle always wins.
COPY --from=ui /src/internal/adminui/assets/ /src/internal/adminui/assets/

ARG VERSION=dev
RUN set -eux; \
    for package in ./cmd/kouja-agent ./cmd/kouja-backup ./cmd/kouja-restore; do \
        name="$(basename "${package}")"; \
        ldflags="-s -w"; \
        if [ "${name}" = "kouja-agent" ]; then \
            ldflags="${ldflags} -X main.agentVersion=${VERSION}"; \
        fi; \
        CGO_ENABLED=0 GOOS=linux go build -trimpath \
            -ldflags "${ldflags}" \
            -o "/out/${name}" "${package}"; \
    done

# ---------------------------------------------------------------------------
# Compile the Kubernetes CSI commands statically. The CSI binaries do not
# embed the admin UI, so this stage skips the Node build.
# ---------------------------------------------------------------------------
FROM golang:${GO_VERSION}-alpine AS build-csi

RUN apk add --no-cache ca-certificates git

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN set -eux; \
    for package in ./cmd/kouja-csi-controller ./cmd/kouja-csi-node; do \
        name="$(basename "${package}")"; \
        CGO_ENABLED=0 GOOS=linux go build -trimpath \
            -ldflags "-s -w" \
            -o "/out/${name}" "${package}"; \
    done

# ---------------------------------------------------------------------------
# Runtime packages shared by both images.
# ---------------------------------------------------------------------------
FROM alpine:${ALPINE_VERSION} AS runtime

# lvm2 provides the LVM report/scan/display tools (pvs, vgs, lvs, pvscan,
# vgscan, lvscan, pvdisplay, vgdisplay, lvdisplay, lvmdiskscan) and the
# readiness-checked binaries; device-mapper adds dmsetup and dmstats; eudev
# provides udevadm; util-linux provides findmnt, blockdev, mountpoint, lsblk,
# and blkid; nvme-cli generates NVMe/TCP TLS keys; open-iscsi and the
# filesystem tools are required by the CSI node plugin; e2fsprogs-extra and
# xfsprogs-extra add resize2fs/xfs_growfs.
# Upgrade the base package set first so security fixes (for example zlib) land
# even when the pinned Alpine tag's cached index predates them.
RUN apk upgrade --no-cache \
    && apk add --no-cache \
        ca-certificates \
        device-mapper \
        e2fsprogs \
        e2fsprogs-extra \
        eudev \
        lvm2 \
        nvme-cli \
        open-iscsi \
        tzdata \
        util-linux \
        xfsprogs \
        xfsprogs-extra \
    && mkdir -p /etc/kouja /var/lib/kouja \
    && chmod 0700 /etc/kouja /var/lib/kouja

# ---------------------------------------------------------------------------
# Control-plane-only CSI controller image for the Kubernetes Deployment.
#
# The controller needs neither the host tooling installed in the runtime stage
# nor privilege: it serves the CSI socket and calls the kouja agents over mTLS.
# It runs as UID/GID 65532, so the Pod must set fsGroup 65532 to let it create
# /csi/csi.sock in the shared emptyDir.
# ---------------------------------------------------------------------------
FROM alpine:${ALPINE_VERSION} AS csi-controller

RUN apk upgrade --no-cache \
    && apk add --no-cache ca-certificates \
    && addgroup -S -g 65532 kouja \
    && adduser -S -D -H -u 65532 -G kouja kouja

COPY --from=build-csi /out/kouja-csi-controller /usr/local/bin/kouja-csi-controller

STOPSIGNAL SIGTERM

USER 65532:65532

ENTRYPOINT ["/usr/local/bin/kouja-csi-controller"]

# ---------------------------------------------------------------------------
# Combined Kubernetes CSI driver image.
# ---------------------------------------------------------------------------
FROM runtime AS csi-driver

COPY --from=build-csi /out/ /usr/local/bin/
COPY deploy/kubernetes/csi/entrypoint-node.sh /usr/local/bin/entrypoint-node.sh
COPY deploy/kubernetes/csi/entrypoint-csi.sh /usr/local/bin/entrypoint-csi.sh
RUN chmod 0755 /usr/local/bin/*

STOPSIGNAL SIGTERM

# The CSI node must run as root to connect targets, format filesystems, and
# mount block devices.
USER root

# The image contains both plugins. The entrypoint defaults to the controller
# and accepts "node" as its first argument to run the node plugin.
ENTRYPOINT ["/usr/local/bin/entrypoint-csi.sh"]

# ---------------------------------------------------------------------------
# Host-side kouja-agent image.
# ---------------------------------------------------------------------------
FROM runtime AS kouja-agent

COPY --from=build-agent /out/ /usr/local/bin/
COPY deploy/config.example.yaml /usr/share/kouja/config.example.yaml
RUN chmod 0755 /usr/local/bin/*

# Persistent state: SQLite database, host ID, secret key, and backups.
VOLUME ["/var/lib/kouja"]

# 9443 control API (mTLS), 9444 local admin UI, 3260 iSCSI, 4420 NVMe/TCP,
# 9100 optional plaintext metrics.
EXPOSE 9443 9444 3260 4420 9100

STOPSIGNAL SIGTERM

# The agent must run as root to manage LVM, configfs, and mounts.
USER root

# No ENTRYPOINT keeps the image usable for every host-side command:
#   docker run --rm IMAGE kouja-backup -config /etc/kouja/config.yaml
# The default command is the agent.
CMD ["/usr/local/bin/kouja-agent", "-config", "/etc/kouja/config.yaml"]
