#!/usr/bin/env bash
# debian-install.sh - install or upgrade kouja on a fresh Debian host.
#
# The script is self-contained. It:
#   1. verifies the host is Debian on x86_64 and stops if kouja is already
#      installed under /opt/kouja (unless --force is given);
#   2. installs the runtime packages with apt;
#   3. downloads the latest (or requested) GitHub release, verifies its
#      SHA-256 checksum, and extracts it;
#   4. installs the binaries under /opt/kouja;
#   5. writes /etc/kouja/config.yaml from the KOUJA_* environment variables;
#   6. creates a local CA/server/client certificates when none exist;
#   7. installs the systemd units, enables them, and starts the agent.
#
# Usage:
#   sudo ./deploy/debian-install.sh [options]
#
# Options:
#   --force, --reinstall   Reinstall/upgrade even if already installed.
#   --version <tag>        Install a specific release tag (for example v0.1.0).
#   --reset-config         Regenerate /etc/kouja/config.yaml from the
#                          environment (a timestamped .bak is kept).
#   --no-start             Install everything but do not start the services.
#   --skip-kernel-setup    Do not load modules or configure tlshd/configfs.
#   -h, --help             Show this help.
#
# Common environment variables (all optional):
#   KOUJA_PREFIX                 install prefix (default: /opt/kouja)
#   KOUJA_CONFIG_DIR             config directory (default: /etc/kouja)
#   KOUJA_CONFIG_FILE            config file (default: <config>/config.yaml)
#   KOUJA_DATA_DIR               state directory (default: /var/lib/kouja)
#   KOUJA_TLS_DIR                TLS directory (default: <config>/tls)
#   KOUJA_LISTEN_ADDRESS         mTLS listener (default: 0.0.0.0:9443)
#   KOUJA_ADMIN_UI_ENABLED       enable loopback admin UI (default: false)
#   KOUJA_ADMIN_UI_ADDRESS       admin UI address (default: 127.0.0.1:9444)
#   KOUJA_STORAGE_VGS            comma-separated volume groups
#   KOUJA_STORAGE_CLASSES        comma-separated class=vg mappings
#   KOUJA_ISCSI_ENABLED          enable the iSCSI target (default: true)
#   KOUJA_ISCSI_ADDR             iSCSI portal IPv4 (default: 0.0.0.0)
#   KOUJA_ISCSI_PORT             iSCSI port (default: 3260)
#   KOUJA_NVME_ENABLED           enable NVMe/TCP (default: false)
#   KOUJA_NVME_ADDR              NVMe/TCP portal IPv4 (default: 0.0.0.0)
#   KOUJA_NVME_PORT              NVMe/TCP port (default: 4420)
#   KOUJA_BACKUP_TARGET          off-host backup mount (default: empty)
#   KOUJA_GENERATE_TLS           generate local TLS if missing (default: true)
#   KOUJA_GENERATE_CLIENT_CERTS  generate admin/caller certs (default: true)
#   KOUJA_SERVER_SANS            comma-separated server DNS names/IPs
#   KOUJA_VERSION                release tag to install (same as --version)
#   KOUJA_SHA256                 expected archive SHA-256 (skips .sha256 fetch)
#   KOUJA_ARCHIVE_URL            alternate https archive URL (mirror/testing)
#   KOUJA_SKIP_CHECKSUM          set to 1 only for a trusted mirror
#   KOUJA_NO_START               same as --no-start
#   KOUJA_SKIP_KERNEL_SETUP      same as --skip-kernel-setup
#   KOUJA_REGENERATE_TLS         replace the existing TLS files (default: false)
#   KOUJA_RESET_CONFIG           same as --reset-config
#
# TLS: if server.crt/server.key/client-ca.crt are absent, the script creates a
# local CA and certificates. That is convenient for a self-contained host but
# is not a substitute for an operator PKI. Use KOUJA_GENERATE_TLS=0 and install
# certificates from your PKI for production.
set -Eeuo pipefail
umask 022
# Agent tools such as lvs and udevadm may live in sbin directories that are
# missing from a minimal provisioning environment's PATH.
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}"

readonly KOUJA_REPO="voidstarit/kouja"
readonly KOUJA_GITHUB="https://github.com/${KOUJA_REPO}"
readonly KOUJA_DEFAULT_PREFIX="/opt/kouja"
readonly KOUJA_DEFAULT_CONFIG_DIR="/etc/kouja"
readonly KOUJA_DEFAULT_DATA_DIR="/var/lib/kouja"

PREFIX="${KOUJA_PREFIX:-$KOUJA_DEFAULT_PREFIX}"
CONFIG_DIR="${KOUJA_CONFIG_DIR:-$KOUJA_DEFAULT_CONFIG_DIR}"
CONFIG_FILE="${KOUJA_CONFIG_FILE:-$CONFIG_DIR/config.yaml}"
DATA_DIR="${KOUJA_DATA_DIR:-$KOUJA_DEFAULT_DATA_DIR}"
TLS_DIR="${KOUJA_TLS_DIR:-$CONFIG_DIR/tls}"

FORCE="${KOUJA_FORCE:-0}"
NO_START="${KOUJA_NO_START:-0}"
RESET_CONFIG="${KOUJA_RESET_CONFIG:-0}"
SKIP_KERNEL_SETUP="${KOUJA_SKIP_KERNEL_SETUP:-0}"
VERSION="${KOUJA_VERSION:-}"

WORKDIR=""
STAGE=""
ARCHIVE=""
ARCHIVE_URL=""
INSTALLED_BINS=()
CLIENT_CERTS=()
GENERATED_TLS=0
CONFIG_CHANGED=0
KEEP_CONFIG=0

if [[ -t 1 ]]; then
  BOLD=$'\033[1m'; RED=$'\033[31m'; GREEN=$'\033[32m'
  YELLOW=$'\033[33m'; RESET=$'\033[0m'
else
  BOLD=""; RED=""; GREEN=""; YELLOW=""; RESET=""
fi

say() { printf '%s\n' "$*"; }
step() { printf '\n%s==> %s%s\n' "$BOLD" "$*" "$RESET"; }
warn() { printf '%sWARN:%s %s\n' "$YELLOW" "$RESET" "$*" >&2; }
die() { printf '%sERROR:%s %s\n' "$RED" "$RESET" "$*" >&2; exit 1; }

on_error() {
  local status=$?
  printf '%sERROR:%s command failed with status %s (line %s): %s\n' \
    "$RED" "$RESET" "$status" "$1" "$BASH_COMMAND" >&2
  exit "$status"
}
trap 'on_error "$LINENO"' ERR

cleanup() {
  if [[ -n "$WORKDIR" && -d "$WORKDIR" ]]; then
    rm -rf -- "$WORKDIR"
  fi
}
trap cleanup EXIT

usage() {
  awk 'NR == 1 { next } /^set -Eeuo pipefail$/ { exit } { sub(/^# ?/, ""); print }' "$0"
}

trim() {
  local value="$1"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "$value"
}

truthy() {
  case "${1,,}" in
    1|true|yes|on) return 0 ;;
    *) return 1 ;;
  esac
}

require_scalar() {
  local name="$1" value="$2"
  [[ "$value" != *$'\n'* && "$value" != *$'\r'* ]] ||
    die "$name must not contain newlines"
}

require_abs_path() {
  local name="$1" value="$2"
  require_scalar "$name" "$value"
  [[ "$value" == /* ]] || die "$name must be an absolute path: $value"
}

require_install_path() {
  local name="$1" value="$2"
  require_abs_path "$name" "$value"
  [[ "$value" != *[[:space:]]* ]] || die "$name must not contain whitespace: $value"
  [[ "$value" != *'%'* && "$value" != *'#'* ]] ||
    die "$name must not contain '%' or '#': $value"
}

require_safe_dir() {
  local name="$1" value="$2"
  require_install_path "$name" "$value"
  case "$value" in
    /|/bin|/boot|/dev|/etc|/home|/lib|/lib64|/opt|/proc|/root|/run|/sbin|/sys|/tmp|/usr|/var|/var/lib|/var/log)
      die "$name must not be a system directory: $value"
      ;;
  esac
}

require_safe_sed_path() {
  local name="$1" value="$2"
  require_install_path "$name" "$value"
  [[ "$value" != *'|'* && "$value" != *'&'* && "$value" != *\\* ]] ||
    die "$name contains characters that cannot be written to a systemd unit: $value"
}

normalize_bool() {
  case "${1,,}" in
    1|true|yes|on) printf 'true' ;;
    0|false|no|off|'') printf 'false' ;;
    *) die "invalid boolean value: $1" ;;
  esac
}

require_uint() {
  local name="$1" value="$2"
  [[ "$value" =~ ^[0-9]+$ ]] || die "$name must be a non-negative integer: $value"
  printf '%s' "$((10#$value))"
}

require_port() {
  local name="$1" value="$2"
  [[ "$value" =~ ^[0-9]{1,5}$ ]] || die "$name must be a port number: $value"
  local port=$((10#$value))
  ((port >= 1 && port <= 65535)) || die "$name must be between 1 and 65535: $value"
  printf '%s' "$port"
}

require_ipv4() {
  local name="$1" value="$2"
  [[ "$value" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] ||
    die "$name must be an IPv4 address: $value"
}

require_host_port() {
  local name="$1" value="$2" port
  require_scalar "$name" "$value"
  [[ "$value" == *:* ]] || die "$name must be host:port: $value"
  [[ -n "${value%:*}" ]] || die "$name must include a host: $value"
  port="${value##*:}"
  [[ "$port" =~ ^[0-9]{1,5}$ ]] || die "$name has an invalid port: $value"
  port=$((10#$port))
  ((port >= 1 && port <= 65535)) || die "$name has an invalid port: $value"
}

yaml_quote() {
  local value="$1"
  value="${value//\'/\'\'}"
  printf "'%s'" "$value"
}

yaml_list() {
  # Print a YAML block sequence from a comma-separated value at the given indent.
  local indent="$1" raw="$2" item
  local -a items=()
  IFS=',' read -r -a items <<<"$raw"
  for item in "${items[@]}"; do
    item="$(trim "$item")"
    if [[ -n "$item" ]]; then
      printf '%s- %s\n' "$indent" "$(yaml_quote "$item")"
    fi
  done
}

parse_args() {
  while (($#)); do
    case "$1" in
      --force|--reinstall)
        FORCE=1
        shift
        ;;
      --version)
        [[ $# -ge 2 ]] || die "--version requires a release tag"
        VERSION="$2"
        shift 2
        ;;
      --version=*)
        VERSION="${1#*=}"
        shift
        ;;
      --reset-config)
        RESET_CONFIG=1
        shift
        ;;
      --no-start)
        NO_START=1
        shift
        ;;
      --skip-kernel-setup)
        SKIP_KERNEL_SETUP=1
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die "unknown option: $1 (use --help)"
        ;;
    esac
  done
}

require_root() {
  [[ "${EUID:-$(id -u)}" -eq 0 ]] || die "must run as root (use sudo)"
}

check_os() {
  [[ -r /etc/os-release ]] || die "/etc/os-release not found; this installer supports Debian only"
  local os_id os_version_id major
  # shellcheck disable=SC1091
  os_id="$(. /etc/os-release; printf '%s' "${ID:-}")"
  # shellcheck disable=SC1091
  os_version_id="$(. /etc/os-release; printf '%s' "${VERSION_ID:-}")"
  [[ "$os_id" == "debian" ]] ||
    die "this installer supports Debian only (found ID=${os_id:-unknown})"

  major="${os_version_id:-0}"
  major="${major%%.*}"
  case "$major" in
    13|14) ;;
    12)
      warn "Debian 12 is supported for iSCSI; NVMe/TCP TLS requires Debian 13/Linux 6.12"
      ;;
    *)
      warn "Debian ${os_version_id:-unknown} is not a tested release; continuing"
      ;;
  esac

  case "$(uname -m)" in
    x86_64|amd64) ;;
    *) die "only linux/amd64 releases are published (found $(uname -m))" ;;
  esac
  if command -v dpkg >/dev/null 2>&1; then
    local arch
    arch="$(dpkg --print-architecture 2>/dev/null || true)"
    [[ "$arch" == "amd64" ]] || die "dpkg architecture must be amd64 (found ${arch:-unknown})"
  fi
}

installed_version() {
  local marker="$PREFIX/.installed"
  [[ -r "$marker" ]] || return 1
  sed -n 's/^version=//p' "$marker" | head -n1
}

systemd_available() {
  [[ -d /run/systemd/system ]] && command -v systemctl >/dev/null 2>&1
}

check_existing_install() {
  if [[ -e "$PREFIX" && ! -d "$PREFIX" ]]; then
    die "$PREFIX exists but is not a directory"
  fi

  if [[ -f "$PREFIX/.installed" && -x "$PREFIX/kouja-agent" ]] && ! truthy "$FORCE"; then
    local version
    version="$(installed_version || true)"
    say "kouja is already installed at $PREFIX${version:+ (version $version)}."
    if systemd_available; then
      say "  service: $(systemctl is-active kouja-agent.service 2>/dev/null || true)"
    fi
    say "Re-run with --force to reinstall or upgrade."
    exit 0
  fi

  if [[ -d "$PREFIX" && -n "$(ls -A "$PREFIX" 2>/dev/null)" && ! -f "$PREFIX/.installed" ]]; then
    warn "$PREFIX is not empty but has no kouja installation marker; completing the installation"
  fi
}

install_packages() {
  step "Installing required packages"
  export DEBIAN_FRONTEND=noninteractive
  command -v apt-get >/dev/null 2>&1 || die "apt-get not found"

  apt-get update -qq

  # Runtime requirements of kouja-agent plus the tools this installer needs to
  # download the release, generate TLS material, and install the systemd unit:
  #   lvm2        - lvs, vgs, pvs, lvcreate, lvremove, lvchange
  #   udev        - udevadm
  #   util-linux  - findmnt, blockdev, mountpoint
  #   systemd     - systemctl and systemd-tmpfiles
  #   kmod        - modprobe
  #   openssl     - local CA/server/client certificates
  #   curl/tar/gzip/ca-certificates - release download and extraction
  apt-get install -y -qq --no-install-recommends \
    ca-certificates curl gzip kmod lvm2 openssl systemd tar udev util-linux

  # nvme-cli and ktls-utils are only needed when this agent serves NVMe/TCP.
  if [[ "$NVME_ENABLED" == "true" ]]; then
    apt-get install -y -qq --no-install-recommends nvme-cli ||
      die "NVMe/TCP is enabled but nvme-cli could not be installed"
    apt-get install -y -qq --no-install-recommends ktls-utils ||
      die "NVMe/TCP is enabled but ktls-utils (tlshd) could not be installed"
  else
    say "NVMe/TCP is disabled; skipping nvme-cli and ktls-utils"
  fi

  local -a missing=()
  local cmd
  # These are kouja-agent's startup requirements plus the installer's own
  # download, checksum, extraction, and service-management tools.
  for cmd in lvs vgs pvs lvcreate lvremove lvchange udevadm findmnt blockdev \
             curl openssl install sha256sum tar modprobe systemctl; do
    command -v "$cmd" >/dev/null 2>&1 || missing+=("$cmd")
  done
  if [[ "$NVME_ENABLED" == "true" ]]; then
    command -v nvme >/dev/null 2>&1 || missing+=("nvme")
  fi
  ((${#missing[@]} == 0)) || die "missing required commands after apt: ${missing[*]}"
}

normalize_tag() {
  local tag="$1"
  [[ "$tag" != */* && "$tag" != *[[:space:]]* ]] || die "invalid release tag: $tag"
  [[ "$tag" == v* ]] || tag="v${tag}"
  [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$ ]] ||
    die "release tag must look like v0.1.0: $tag"
  printf '%s' "$tag"
}

resolve_latest_tag() {
  local url
  url="$(curl -fsSL --retry 3 --retry-delay 2 --connect-timeout 15 \
    -o /dev/null -w '%{url_effective}' \
    "${KOUJA_GITHUB}/releases/latest")" ||
    die "could not resolve the latest release (set KOUJA_VERSION to install a specific tag)"
  url="${url%/}"
  case "$url" in
    */releases/tag/*) printf '%s' "${url##*/}" ;;
    *) die "unexpected GitHub response while resolving the latest release: $url" ;;
  esac
}

resolve_archive() {
  step "Resolving kouja release"
  if [[ -n "${KOUJA_ARCHIVE_URL:-}" ]]; then
    require_scalar KOUJA_ARCHIVE_URL "$KOUJA_ARCHIVE_URL"
    [[ "$KOUJA_ARCHIVE_URL" == https://* ]] ||
      die "KOUJA_ARCHIVE_URL must be an https:// URL"
    ARCHIVE_URL="$KOUJA_ARCHIVE_URL"
    VERSION="${VERSION:-custom}"
    if [[ "$VERSION" != "custom" ]]; then
      VERSION="$(normalize_tag "$VERSION")"
    fi
  else
    if [[ -n "$VERSION" ]]; then
      VERSION="$(normalize_tag "$VERSION")"
    else
      VERSION="$(resolve_latest_tag)"
      [[ "$VERSION" =~ ^v[0-9] ]] || die "latest release tag is not a version: $VERSION"
    fi
    ARCHIVE_URL="${KOUJA_GITHUB}/releases/download/${VERSION}/kouja-${VERSION}-linux-amd64.tar.gz"
  fi
  say "Release: $VERSION"
  say "Archive: $ARCHIVE_URL"
}

download_archive() {
  step "Downloading release archive"
  local archive_name="${ARCHIVE_URL##*/}"
  [[ -n "$archive_name" && "$archive_name" != */* ]] || archive_name="kouja-linux-amd64.tar.gz"
  ARCHIVE="$WORKDIR/$archive_name"

  local -a curl_opts=(
    --fail --location --retry 3 --retry-delay 2 --connect-timeout 15
    --proto '=https' --tlsv1.2
  )
  if [[ -t 1 ]]; then
    curl_opts+=(--progress-bar)
  else
    curl_opts+=(--silent --show-error)
  fi

  curl "${curl_opts[@]}" -o "$ARCHIVE" "$ARCHIVE_URL" ||
    die "download failed: $ARCHIVE_URL"
  [[ -s "$ARCHIVE" ]] || die "downloaded archive is empty"

  if truthy "${KOUJA_SKIP_CHECKSUM:-0}"; then
    warn "KOUJA_SKIP_CHECKSUM=1: archive checksum was not verified"
    return
  fi

  local expected="${KOUJA_SHA256:-}"
  if [[ -n "$expected" ]]; then
    expected="${expected%%[[:space:]]*}"
  fi
  if [[ -z "$expected" ]]; then
    local checksum_url="${ARCHIVE_URL}.sha256" checksum_file
    checksum_file="$WORKDIR/${archive_name}.sha256"
    curl "${curl_opts[@]}" -o "$checksum_file" "$checksum_url" ||
      die "checksum download failed: $checksum_url (set KOUJA_SKIP_CHECKSUM=1 only if you trust the source)"
    expected="$(awk 'NR == 1 {print $1}' "$checksum_file")"
  fi
  [[ "$expected" =~ ^[0-9a-fA-F]{64}$ ]] || die "invalid SHA-256 checksum for $archive_name"

  local actual
  actual="$(sha256sum "$ARCHIVE" | awk '{print $1}')"
  [[ "${actual,,}" == "${expected,,}" ]] ||
    die "SHA-256 mismatch for $archive_name (expected $expected, got $actual)"
  say "SHA-256 verified: $actual"
}

extract_archive() {
  step "Extracting release archive"
  if tar -tzf "$ARCHIVE" | grep -E '(^/|(^|/)\.\.(/|$))' >/dev/null; then
    die "archive contains an unsafe path"
  fi

  local extract_dir="$WORKDIR/extract"
  mkdir -p "$extract_dir"
  tar -xzf "$ARCHIVE" -C "$extract_dir"

  local candidate="$extract_dir/kouja-${VERSION}-linux-amd64"
  if [[ -x "$candidate/kouja-agent" ]]; then
    STAGE="$candidate"
  else
    local found
    while IFS= read -r -d '' found; do
      STAGE="${found%/kouja-agent}"
      break
    done < <(find "$extract_dir" -maxdepth 2 -type f -name kouja-agent -print0)
  fi
  [[ -n "$STAGE" && -x "$STAGE/kouja-agent" ]] ||
    die "archive does not contain an executable kouja-agent"
  say "Staged release: $STAGE"
}

prepare_directories() {
  step "Preparing directories"
  install -d -m 0755 "$PREFIX"
  install -d -m 0700 "$CONFIG_DIR" "$TLS_DIR" "$DATA_DIR" "$DATA_DIR/backups"
  chmod 0700 "$CONFIG_DIR" "$TLS_DIR" "$DATA_DIR" "$DATA_DIR/backups"
  if [[ "$CA_ENABLED" == "true" ]]; then
    install -d -m 0700 "$CA_CERT_DIR"
    chmod 0700 "$CA_CERT_DIR"
  fi
}

compute_settings() {
  HOST_ID_FILE="${KOUJA_HOST_ID_FILE:-$DATA_DIR/host-id}"
  SECRET_KEY_FILE="${KOUJA_SECRET_KEY_FILE:-$DATA_DIR/secret.key}"
  EMERGENCY_LOG="${KOUJA_EMERGENCY_LOG:-$DATA_DIR/emergency.log}"
  REVOCATION_LOG_FILE="${KOUJA_REVOCATION_LOG_FILE:-$DATA_DIR/revoked-serials.log}"

  TLS_CERT_FILE="${KOUJA_TLS_CERT_FILE:-$TLS_DIR/server.crt}"
  TLS_KEY_FILE="${KOUJA_TLS_KEY_FILE:-$TLS_DIR/server.key}"
  TLS_CLIENT_CA_FILE="${KOUJA_TLS_CLIENT_CA_FILE:-$TLS_DIR/client-ca.crt}"
  LISTEN_ADDRESS="${KOUJA_LISTEN_ADDRESS:-0.0.0.0:9443}"

  ADMIN_UI_ENABLED="$(normalize_bool "${KOUJA_ADMIN_UI_ENABLED:-0}")"
  ADMIN_UI_ADDRESS="${KOUJA_ADMIN_UI_ADDRESS:-127.0.0.1:9444}"

  CA_ENABLED="$(normalize_bool "${KOUJA_CA_ENABLED:-0}")"
  CA_KEY_FILE="${KOUJA_CA_KEY_FILE:-$TLS_DIR/ca.key}"
  CA_CERT_DIR="${KOUJA_CA_CERT_DIR:-$TLS_DIR/clients}"
  CA_REVOCATION_LOG_FILE="${KOUJA_CA_REVOCATION_LOG_FILE:-$REVOCATION_LOG_FILE}"
  CA_DEFAULT_TTL_DAYS="$(require_uint KOUJA_CA_DEFAULT_TTL_DAYS "${KOUJA_CA_DEFAULT_TTL_DAYS:-30}")"
  CA_MAX_TTL_DAYS="$(require_uint KOUJA_CA_MAX_TTL_DAYS "${KOUJA_CA_MAX_TTL_DAYS:-365}")"
  CA_MAX_ACTIVE_CERTIFICATES="$(require_uint KOUJA_CA_MAX_ACTIVE_CERTIFICATES "${KOUJA_CA_MAX_ACTIVE_CERTIFICATES:-1000}")"

  HEADROOM_PERCENT="$(require_uint KOUJA_HEADROOM_PERCENT "${KOUJA_HEADROOM_PERCENT:-5}")"
  HEADROOM_MIN_BYTES="$(require_uint KOUJA_HEADROOM_MIN_BYTES "${KOUJA_HEADROOM_MIN_BYTES:-1073741824}")"
  WIPE_TIMEOUT_SECONDS="$(require_uint KOUJA_WIPE_TIMEOUT_SECONDS "${KOUJA_WIPE_TIMEOUT_SECONDS:-1800}")"
  STORAGE_VGS="${KOUJA_STORAGE_VGS:-}"
  STORAGE_CLASSES="${KOUJA_STORAGE_CLASSES:-}"

  ISCSI_ENABLED="$(normalize_bool "${KOUJA_ISCSI_ENABLED:-1}")"
  ISCSI_ADDR="${KOUJA_ISCSI_ADDR:-0.0.0.0}"
  ISCSI_PORT="$(require_port KOUJA_ISCSI_PORT "${KOUJA_ISCSI_PORT:-3260}")"
  IQN_PREFIX="${KOUJA_ISCSI_IQN_PREFIX:-iqn.2026-11.io.kouja}"

  NVME_ENABLED="$(normalize_bool "${KOUJA_NVME_ENABLED:-0}")"
  NVME_ADDR="${KOUJA_NVME_ADDR:-0.0.0.0}"
  NVME_PORT="$(require_port KOUJA_NVME_PORT "${KOUJA_NVME_PORT:-4420}")"
  NQN_PREFIX="${KOUJA_NVME_NQN_PREFIX:-nqn.2026-11.io.kouja}"
  NVME_KEYRING="${KOUJA_NVME_KEYRING:-.nvme}"
  NVME_TLSHD_SERVICE="${KOUJA_NVME_TLSHD_SERVICE:-tlshd}"

  METRICS_ENABLED="$(normalize_bool "${KOUJA_METRICS_ENABLED:-0}")"
  METRICS_ADDRESS="${KOUJA_METRICS_ADDRESS:-127.0.0.1:9100}"

  BACKUP_TARGET="${KOUJA_BACKUP_TARGET:-}"
  BACKUP_INTERVAL_SECONDS="$(require_uint KOUJA_BACKUP_INTERVAL_SECONDS "${KOUJA_BACKUP_INTERVAL_SECONDS:-900}")"
  BACKUP_RETENTION_SHORT="$(require_uint KOUJA_BACKUP_RETENTION_SHORT "${KOUJA_BACKUP_RETENTION_SHORT:-96}")"
  BACKUP_RETENTION_DAILY="$(require_uint KOUJA_BACKUP_RETENTION_DAILY "${KOUJA_BACKUP_RETENTION_DAILY:-7}")"
  BACKUP_RETENTION_WEEKLY="$(require_uint KOUJA_BACKUP_RETENTION_WEEKLY "${KOUJA_BACKUP_RETENTION_WEEKLY:-4}")"

  require_safe_dir KOUJA_PREFIX "$PREFIX"
  require_safe_sed_path KOUJA_PREFIX "$PREFIX"
  require_safe_sed_path KOUJA_CONFIG_FILE "$CONFIG_FILE"
  require_safe_dir KOUJA_CONFIG_DIR "$CONFIG_DIR"
  require_safe_dir KOUJA_DATA_DIR "$DATA_DIR"
  require_safe_dir KOUJA_TLS_DIR "$TLS_DIR"
  require_abs_path KOUJA_HOST_ID_FILE "$HOST_ID_FILE"
  require_abs_path KOUJA_SECRET_KEY_FILE "$SECRET_KEY_FILE"
  require_abs_path KOUJA_EMERGENCY_LOG "$EMERGENCY_LOG"
  require_abs_path KOUJA_REVOCATION_LOG_FILE "$REVOCATION_LOG_FILE"
  require_abs_path KOUJA_TLS_CERT_FILE "$TLS_CERT_FILE"
  require_abs_path KOUJA_TLS_KEY_FILE "$TLS_KEY_FILE"
  require_abs_path KOUJA_TLS_CLIENT_CA_FILE "$TLS_CLIENT_CA_FILE"
  require_abs_path KOUJA_CA_KEY_FILE "$CA_KEY_FILE"
  require_safe_dir KOUJA_CA_CERT_DIR "$CA_CERT_DIR"
  require_abs_path KOUJA_CA_REVOCATION_LOG_FILE "$CA_REVOCATION_LOG_FILE"
  require_host_port KOUJA_LISTEN_ADDRESS "$LISTEN_ADDRESS"
  require_host_port KOUJA_ADMIN_UI_ADDRESS "$ADMIN_UI_ADDRESS"
  require_host_port KOUJA_METRICS_ADDRESS "$METRICS_ADDRESS"
  require_scalar KOUJA_STORAGE_VGS "$STORAGE_VGS"
  require_scalar KOUJA_STORAGE_CLASSES "$STORAGE_CLASSES"
  require_scalar KOUJA_ISCSI_IQN_PREFIX "$IQN_PREFIX"
  require_scalar KOUJA_NVME_NQN_PREFIX "$NQN_PREFIX"
  require_scalar KOUJA_NVME_KEYRING "$NVME_KEYRING"
  require_scalar KOUJA_NVME_TLSHD_SERVICE "$NVME_TLSHD_SERVICE"
  require_scalar KOUJA_BACKUP_TARGET "$BACKUP_TARGET"

  if [[ "$HEADROOM_PERCENT" -gt 100 ]]; then
    die "KOUJA_HEADROOM_PERCENT must be between 0 and 100"
  fi
  if [[ "$WIPE_TIMEOUT_SECONDS" -eq 0 ]]; then
    die "KOUJA_WIPE_TIMEOUT_SECONDS must be positive"
  fi
  if [[ "$BACKUP_INTERVAL_SECONDS" -eq 0 || "$BACKUP_RETENTION_SHORT" -eq 0 ||
        "$BACKUP_RETENTION_DAILY" -eq 0 || "$BACKUP_RETENTION_WEEKLY" -eq 0 ]]; then
    die "backup interval and retention values must be positive"
  fi
  if [[ "$CA_DEFAULT_TTL_DAYS" -lt 1 || "$CA_DEFAULT_TTL_DAYS" -gt 365 ]]; then
    die "KOUJA_CA_DEFAULT_TTL_DAYS must be between 1 and 365"
  fi
  if [[ "$CA_MAX_TTL_DAYS" -lt 1 || "$CA_MAX_TTL_DAYS" -gt 365 ]]; then
    die "KOUJA_CA_MAX_TTL_DAYS must be between 1 and 365"
  fi
  if [[ "$CA_MAX_TTL_DAYS" -lt "$CA_DEFAULT_TTL_DAYS" ]]; then
    die "KOUJA_CA_MAX_TTL_DAYS must be >= KOUJA_CA_DEFAULT_TTL_DAYS"
  fi
  if [[ "$CA_MAX_ACTIVE_CERTIFICATES" -eq 0 ]]; then
    die "KOUJA_CA_MAX_ACTIVE_CERTIFICATES must be positive"
  fi

  # Validate the fields that have stricter formats before handing them to YAML.
  if [[ "$ADMIN_UI_ENABLED" == "true" ]]; then
    local admin_host="${ADMIN_UI_ADDRESS%:*}"
    [[ "$admin_host" == "127.0.0.1" || "$admin_host" == "[::1]" ]] ||
      die "KOUJA_ADMIN_UI_ADDRESS must be 127.0.0.1:<port> or [::1]:<port>"
  fi
  if [[ "$ISCSI_ENABLED" == "true" ]]; then
    require_ipv4 KOUJA_ISCSI_ADDR "$ISCSI_ADDR"
    [[ -n "$IQN_PREFIX" ]] || die "KOUJA_ISCSI_IQN_PREFIX must not be empty"
  fi
  if [[ "$NVME_ENABLED" == "true" ]]; then
    require_ipv4 KOUJA_NVME_ADDR "$NVME_ADDR"
    [[ -n "$NQN_PREFIX" ]] || die "KOUJA_NVME_NQN_PREFIX must not be empty"
    [[ -n "$NVME_KEYRING" ]] || die "KOUJA_NVME_KEYRING must not be empty"
    [[ -n "$NVME_TLSHD_SERVICE" ]] || die "KOUJA_NVME_TLSHD_SERVICE must not be empty"
  fi
  if [[ "$METRICS_ENABLED" == "true" ]]; then
    require_host_port KOUJA_METRICS_ADDRESS "$METRICS_ADDRESS"
  fi
  if [[ -n "$BACKUP_TARGET" ]]; then
    require_abs_path KOUJA_BACKUP_TARGET "$BACKUP_TARGET"
  fi
}

tls_complete() {
  [[ -s "$TLS_CERT_FILE" && -s "$TLS_KEY_FILE" && -s "$TLS_CLIENT_CA_FILE" ]]
}

default_tls_paths() {
  [[ "$TLS_CERT_FILE" == "$TLS_DIR/server.crt" &&
     "$TLS_KEY_FILE" == "$TLS_DIR/server.key" &&
     "$TLS_CLIENT_CA_FILE" == "$TLS_DIR/client-ca.crt" ]]
}

server_san_entries() {
  local input="$1" item output="" sep=""
  local -a parts=()
  IFS=',' read -r -a parts <<<"$input"
  for item in "${parts[@]}"; do
    item="$(trim "$item")"
    [[ -n "$item" ]] || continue
    [[ "$item" =~ ^[A-Za-z0-9._:-]+$ ]] ||
      die "invalid server SAN '$item' (use DNS names or IP addresses separated by commas)"
    if [[ "$item" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ || "$item" == *:* ]]; then
      output+="${sep}IP:${item}"
    else
      output+="${sep}DNS:${item}"
    fi
    sep=","
  done
  [[ -n "$output" ]] || die "at least one server DNS name or IP SAN is required"
  printf '%s' "$output"
}

default_server_sans() {
  local host ip output=""
  host="$(hostname -f 2>/dev/null || hostname 2>/dev/null || uname -n)"
  output="$host,localhost,127.0.0.1"
  if command -v hostname >/dev/null 2>&1; then
    for ip in $(hostname -I 2>/dev/null || true); do
      [[ -n "$ip" ]] || continue
      ip="${ip%%\%*}"
      [[ -n "$ip" ]] || continue
      case ",$output," in
        *",$ip,"*) ;;
        *) output+=",$ip" ;;
      esac
    done
  fi
  printf '%s' "$output"
}

generate_ca() {
  local ca_cert="$TLS_DIR/ca.crt" ca_key="$TLS_DIR/ca.key"
  say "Generating a local CA (${ca_cert})"
  openssl genrsa -out "$ca_key" 4096 >/dev/null
  openssl req -x509 -new -nodes -key "$ca_key" -sha256 -days 3650 \
    -subj "/CN=kouja-local-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -out "$ca_cert" >/dev/null
  chmod 0600 "$ca_key"
  chmod 0644 "$ca_cert"
}

generate_server_cert() {
  local ca_cert="$TLS_DIR/ca.crt" ca_key="$TLS_DIR/ca.key"
  local sans="$1" ext="$WORKDIR/server.ext" csr="$WORKDIR/server.csr"
  say "Generating server certificate for SANs: $sans"
  openssl genrsa -out "$TLS_KEY_FILE" 3072 >/dev/null
  openssl req -new -key "$TLS_KEY_FILE" -subj "/CN=kouja-agent" -out "$csr" >/dev/null
  cat >"$ext" <<EOF
[server_ext]
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=${sans}
EOF
  openssl x509 -req -in "$csr" -CA "$ca_cert" -CAkey "$ca_key" \
    -CAcreateserial -out "$TLS_CERT_FILE" -days 825 -sha256 \
    -extfile "$ext" -extensions server_ext >/dev/null
  chmod 0600 "$TLS_KEY_FILE"
  chmod 0644 "$TLS_CERT_FILE"
}

generate_client_cert() {
  local role="$1" name="$2"
  local cert="$CA_CERT_DIR/${role}-${name}.crt"
  local key="$CA_CERT_DIR/${role}-${name}.key"
  local csr="$WORKDIR/${role}-${name}.csr"
  local ext="$WORKDIR/${role}-${name}.ext"
  openssl genrsa -out "$key" 3072 >/dev/null
  openssl req -new -key "$key" -subj "/CN=kouja-${role}-${name}" -out "$csr" >/dev/null
  cat >"$ext" <<EOF
[client_ext]
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:spiffe://kouja/${role}/${name}
EOF
  openssl x509 -req -in "$csr" -CA "$TLS_DIR/ca.crt" -CAkey "$TLS_DIR/ca.key" \
    -CAcreateserial -out "$cert" -days 825 -sha256 \
    -extfile "$ext" -extensions client_ext >/dev/null
  chmod 0600 "$key"
  chmod 0644 "$cert"
  CLIENT_CERTS+=("$cert")
}

prepare_tls() {
  step "Preparing TLS material"

  if tls_complete && ! truthy "${KOUJA_REGENERATE_TLS:-0}"; then
    say "Using existing TLS files under $TLS_DIR"
    return
  fi

  if ! truthy "${KOUJA_GENERATE_TLS:-1}"; then
    die "TLS files are missing and KOUJA_GENERATE_TLS=0; install $TLS_CERT_FILE, $TLS_KEY_FILE, and $TLS_CLIENT_CA_FILE"
  fi
  if ! default_tls_paths; then
    die "cannot generate TLS for custom paths; provide $TLS_CERT_FILE, $TLS_KEY_FILE, and $TLS_CLIENT_CA_FILE"
  fi

  if [[ -e "$TLS_DIR" && -n "$(find "$TLS_DIR" -type f -print -quit)" ]]; then
    local backup
    backup="$TLS_DIR.bak.$(date +%Y%m%d%H%M%S).$$"
    cp -a "$TLS_DIR" "$backup"
    say "Backed up existing TLS files to $backup"
    find "$TLS_DIR" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
  fi
  install -d -m 0700 "$TLS_DIR" "$CA_CERT_DIR"
  chmod 0700 "$TLS_DIR" "$CA_CERT_DIR"

  generate_ca

  local sans_input sans
  sans_input="${KOUJA_SERVER_SANS:-$(default_server_sans)}"
  require_scalar KOUJA_SERVER_SANS "$sans_input"
  sans="$(server_san_entries "$sans_input")"
  generate_server_cert "$sans"

  cp -f "$TLS_DIR/ca.crt" "$TLS_CLIENT_CA_FILE"
  chmod 0644 "$TLS_CLIENT_CA_FILE"

  if truthy "${KOUJA_GENERATE_CLIENT_CERTS:-1}"; then
    local admin_name="${KOUJA_ADMIN_CLIENT_NAME:-admin}"
    local caller_name="${KOUJA_CALLER_CLIENT_NAME:-caller}"
    [[ "$admin_name" =~ ^[A-Za-z0-9._-]+$ ]] || die "KOUJA_ADMIN_CLIENT_NAME contains invalid characters"
    [[ "$caller_name" =~ ^[A-Za-z0-9._-]+$ ]] || die "KOUJA_CALLER_CLIENT_NAME contains invalid characters"
    generate_client_cert admin "$admin_name"
    generate_client_cert caller "$caller_name"
    say "Generated admin and caller client certificates under $CA_CERT_DIR"
  fi

  rm -f "$TLS_DIR/ca.srl"
  GENERATED_TLS=1

  openssl verify -CAfile "$TLS_DIR/ca.crt" "$TLS_CERT_FILE" >/dev/null 2>&1 ||
    warn "could not verify the generated server certificate"
}

validate_config_paths() {
  local path
  for path in "$TLS_CERT_FILE" "$TLS_KEY_FILE" "$TLS_CLIENT_CA_FILE"; do
    [[ -s "$path" && -r "$path" ]] || die "TLS file is missing or unreadable: $path"
  done
  if [[ "$CA_ENABLED" == "true" ]]; then
    [[ -s "$CA_KEY_FILE" && -r "$CA_KEY_FILE" ]] ||
      die "certificate authority is enabled but its key is missing: $CA_KEY_FILE"
  fi
}

write_config() {
  local out="$1"
  local -a vg_items=() class_entries=() classes=()
  local entry class vg

  IFS=',' read -r -a vg_items <<<"$STORAGE_VGS"
  IFS=',' read -r -a class_entries <<<"$STORAGE_CLASSES"
  declare -A class_map=()
  for entry in "${class_entries[@]}"; do
    entry="$(trim "$entry")"
    [[ -n "$entry" ]] || continue
    [[ "$entry" == *=* ]] || die "KOUJA_STORAGE_CLASSES entry must be class=vg: $entry"
    class="$(trim "${entry%%=*}")"
    vg="$(trim "${entry#*=}")"
    [[ -n "$class" && -n "$vg" ]] || die "KOUJA_STORAGE_CLASSES entry must be class=vg: $entry"
    [[ -z "${class_map[$class]+x}" ]] || die "duplicate storage class: $class"
    class_map["$class"]="$vg"
  done
  classes=("${!class_map[@]}")
  if ((${#classes[@]} > 1)); then
    mapfile -t classes < <(printf '%s\n' "${classes[@]}" | sort)
  fi

  {
    printf '# Generated by debian-install.sh on %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf 'host_id_file: %s\n' "$(yaml_quote "$HOST_ID_FILE")"
    printf 'data_dir: %s\n' "$(yaml_quote "$DATA_DIR")"
    printf 'secret_key_file: %s\n' "$(yaml_quote "$SECRET_KEY_FILE")"
    printf 'emergency_log: %s\n' "$(yaml_quote "$EMERGENCY_LOG")"
    printf 'listen:\n'
    printf '  address: %s\n' "$(yaml_quote "$LISTEN_ADDRESS")"
    printf '  tls:\n'
    printf '    cert_file: %s\n' "$(yaml_quote "$TLS_CERT_FILE")"
    printf '    key_file: %s\n' "$(yaml_quote "$TLS_KEY_FILE")"
    printf '    client_ca_file: %s\n' "$(yaml_quote "$TLS_CLIENT_CA_FILE")"
    printf '    min_version: TLS1.3\n'
    printf 'admin_ui:\n'
    printf '  enabled: %s\n' "$ADMIN_UI_ENABLED"
    printf '  address: %s\n' "$(yaml_quote "$ADMIN_UI_ADDRESS")"
    printf 'certificate_authority:\n'
    printf '  enabled: %s\n' "$CA_ENABLED"
    printf '  key_file: %s\n' "$(yaml_quote "$CA_KEY_FILE")"
    printf '  certificate_dir: %s\n' "$(yaml_quote "$CA_CERT_DIR")"
    printf '  revocation_log_file: %s\n' "$(yaml_quote "$CA_REVOCATION_LOG_FILE")"
    printf '  default_ttl_days: %s\n' "$CA_DEFAULT_TTL_DAYS"
    printf '  max_ttl_days: %s\n' "$CA_MAX_TTL_DAYS"
    printf '  max_active_certificates: %s\n' "$CA_MAX_ACTIVE_CERTIFICATES"
    printf 'storage:\n'
    printf '  headroom_percent: %s\n' "$HEADROOM_PERCENT"
    printf '  headroom_min_bytes: %s\n' "$HEADROOM_MIN_BYTES"
    printf '  wipe_timeout_seconds: %s\n' "$WIPE_TIMEOUT_SECONDS"
    local found_vg=0 item
    for item in "${vg_items[@]}"; do
      item="$(trim "$item")"
      if [[ -n "$item" ]]; then
        found_vg=1
      fi
    done
    if ((found_vg)); then
      printf '  vgs:\n'
      yaml_list '    ' "$STORAGE_VGS"
    else
      printf '  vgs: []\n'
    fi
    if ((${#classes[@]} > 0)); then
      printf '  classes:\n'
      for class in "${classes[@]}"; do
        printf '    %s: %s\n' "$(yaml_quote "$class")" "$(yaml_quote "${class_map[$class]}")"
      done
    else
      printf '  classes: {}\n'
    fi
    printf 'targets:\n'
    printf '  iscsi:\n'
    printf '    enabled: %s\n' "$ISCSI_ENABLED"
    printf '    iqn_prefix: %s\n' "$(yaml_quote "$IQN_PREFIX")"
    printf '    portals:\n'
    printf '      - address: %s\n' "$(yaml_quote "$ISCSI_ADDR")"
    printf '        port: %s\n' "$ISCSI_PORT"
    printf '  nvme_tcp:\n'
    printf '    enabled: %s\n' "$NVME_ENABLED"
    printf '    nqn_prefix: %s\n' "$(yaml_quote "$NQN_PREFIX")"
    printf '    portals:\n'
    printf '      - address: %s\n' "$(yaml_quote "$NVME_ADDR")"
    printf '        port: %s\n' "$NVME_PORT"
    printf '    tls:\n'
    printf '      enabled: true\n'
    printf '      keyring: %s\n' "$(yaml_quote "$NVME_KEYRING")"
    printf '      tlshd_service: %s\n' "$(yaml_quote "$NVME_TLSHD_SERVICE")"
    printf 'operations:\n'
    printf '  max_attempts: 3\n'
    printf '  total_timeout_seconds: 300\n'
    printf '  step_timeout_seconds:\n'
    printf '    create: 120\n'
    printf '    export: 60\n'
    printf '    delete: 120\n'
    printf '    resize: 120\n'
    printf 'admission:\n'
    printf '  max_concurrent_operations: 64\n'
    printf '  per_caller_operations: 10\n'
    printf '  capacity_requests_per_second: 10\n'
    printf 'observability:\n'
    printf '  metrics:\n'
    printf '    enabled: %s\n' "$METRICS_ENABLED"
    printf '    address: %s\n' "$(yaml_quote "$METRICS_ADDRESS")"
    printf '  otel:\n'
    printf '    enabled: false\n'
    printf '    service_name: kouja-agent\n'
    printf 'state:\n'
    printf '  backup_dir: %s\n' "$(yaml_quote "$DATA_DIR/backups")"
    printf '  backup_target: %s\n' "$(yaml_quote "$BACKUP_TARGET")"
    printf '  backup_interval_seconds: %s\n' "$BACKUP_INTERVAL_SECONDS"
    printf '  backup_retention_short: %s\n' "$BACKUP_RETENTION_SHORT"
    printf '  backup_retention_daily: %s\n' "$BACKUP_RETENTION_DAILY"
    printf '  backup_retention_weekly: %s\n' "$BACKUP_RETENTION_WEEKLY"
    printf '  integrity_check_interval_seconds: 86400\n'
    printf '  reconcile_interval_seconds: 60\n'
    printf '  audit_retention_days: 90\n'
    printf '  s3_backup:\n'
    printf '    enabled: false\n'
  } >"$out"
  chmod 0600 "$out"
}

prepare_config() {
  step "Preparing configuration"
  if [[ "$KEEP_CONFIG" == "1" ]]; then
    say "Keeping existing configuration: $CONFIG_FILE"
    local output
    if ! output="$("$STAGE/kouja-agent" --check-config --config "$CONFIG_FILE" 2>&1)"; then
      printf '%s\n' "$output" >&2
      die "existing configuration failed validation; fix it or re-run with --reset-config"
    fi
    return
  fi

  local tmp_config="$WORKDIR/config.yaml" output
  write_config "$tmp_config"
  if ! output="$("$STAGE/kouja-agent" --check-config --config "$tmp_config" 2>&1)"; then
    printf '%s\n' "$output" >&2
    die "generated configuration failed validation"
  fi
  CONFIG_CHANGED=1
  say "Validated generated configuration"
}

setup_host() {
  step "Configuring host target support"
  if truthy "$SKIP_KERNEL_SETUP"; then
    warn "KOUJA_SKIP_KERNEL_SETUP=1: skipped configfs, kernel module, and tlshd setup"
    return
  fi

  if [[ -d /sys/kernel/config ]]; then
    if ! mountpoint -q /sys/kernel/config 2>/dev/null; then
      mount -t configfs configfs /sys/kernel/config 2>/dev/null ||
        warn "could not mount configfs at /sys/kernel/config"
    elif awk '$2 == "/sys/kernel/config" && $4 ~ /(^|,)ro(,|$)/ { found = 1 } END { exit !found }' /proc/mounts; then
      mount -o remount,rw /sys/kernel/config 2>/dev/null ||
        warn "configfs is mounted read-only; kouja cannot create targets until /sys/kernel/config is writable"
    fi
  else
    warn "/sys/kernel/config is missing; the kernel may not provide configfs"
  fi

  local -a modules=() missing=() loaded=()
  if [[ "$ISCSI_ENABLED" == "true" ]]; then
    modules+=(target_core_mod target_core_iblock iscsi_target_mod)
  fi
  if [[ "$NVME_ENABLED" == "true" ]]; then
    modules+=(nvmet nvmet_tcp)
  fi
  local module
  for module in "${modules[@]}"; do
    if modprobe "$module" 2>/dev/null; then
      loaded+=("$module")
    else
      missing+=("$module")
    fi
  done
  if ((${#missing[@]} > 0)); then
    warn "kernel modules could not be loaded: ${missing[*]}"
    warn "the agent will not start while an enabled target protocol is missing its kernel modules"
  fi

  # The agent writes directly into configfs. Fail before installing or
  # restarting services if the kernel did not create the target fabric.
  if [[ "$ISCSI_ENABLED" == "true" ]]; then
    if [[ ! -d /sys/kernel/config/target/core || ! -d /sys/kernel/config/target/iscsi ]]; then
      die "iSCSI target fabric is unavailable at /sys/kernel/config/target; load target_core_mod, target_core_iblock, and iscsi_target_mod (or set KOUJA_ISCSI_ENABLED=0 to install without iSCSI)"
    fi
  fi
  if [[ "$NVME_ENABLED" == "true" ]]; then
    if [[ ! -d /sys/kernel/config/nvmet/ports || ! -d /sys/kernel/config/nvmet/subsystems ]]; then
      die "NVMe target fabric is unavailable at /sys/kernel/config/nvmet; load nvmet and nvmet_tcp (or set KOUJA_NVME_ENABLED=false to install without NVMe)"
    fi
  fi
  if ((${#loaded[@]} > 0)); then
    install -d -m 0755 /etc/modules-load.d
    {
      printf '# Generated by debian-install.sh; keep kouja target modules loaded after reboot.\n'
      printf '%s\n' "${loaded[@]}"
    } >/etc/modules-load.d/kouja.conf
    chmod 0644 /etc/modules-load.d/kouja.conf
  elif [[ -f /etc/modules-load.d/kouja.conf ]]; then
    rm -f /etc/modules-load.d/kouja.conf
  fi

  if [[ "$NVME_ENABLED" == "true" ]]; then
    if command -v tlshd >/dev/null 2>&1; then
      if systemd_available; then
        systemctl enable --now "$NVME_TLSHD_SERVICE" 2>/dev/null ||
          warn "could not enable $NVME_TLSHD_SERVICE"
      else
        warn "systemd is not running; start $NVME_TLSHD_SERVICE before using NVMe/TCP"
      fi
      ensure_tlshd_keyring
    else
      warn "tlshd is not installed; NVMe/TCP will fail until ktls-utils is installed and $NVME_TLSHD_SERVICE is active"
    fi
  fi
}

ensure_tlshd_keyring() {
  local conf="/etc/tlshd.conf"
  if [[ ! -e "$conf" ]]; then
    printf '[authenticate]\nkeyrings=%s\n' "$NVME_KEYRING" >"$conf"
    chmod 0600 "$conf"
    say "Created $conf with keyring $NVME_KEYRING"
    return
  fi
  if ! grep -Fq "keyrings=" "$conf" || ! grep -Fq "$NVME_KEYRING" "$conf"; then
    warn "$conf does not appear to include keyring '$NVME_KEYRING'; add this under [authenticate]:"
    warn "  keyrings=$NVME_KEYRING"
  fi
}

install_files() {
  step "Installing kouja $VERSION to $PREFIX"
  local bin
  for bin in kouja-agent kouja-backup kouja-restore; do
    if [[ -x "$STAGE/$bin" ]]; then
      install -m 0755 "$STAGE/$bin" "$PREFIX/.${bin}.new"
      mv -f "$PREFIX/.${bin}.new" "$PREFIX/$bin"
      INSTALLED_BINS+=("$bin")
    else
      warn "release archive does not contain $bin"
    fi
  done
  [[ -x "$PREFIX/kouja-agent" ]] || die "failed to install kouja-agent"

  if [[ -f "$STAGE/config.example.yaml" ]]; then
    install -m 0644 "$STAGE/config.example.yaml" "$PREFIX/config.example.yaml"
  fi
  if [[ -f "$STAGE/kouja-init.sh" ]]; then
    install -m 0755 "$STAGE/kouja-init.sh" "$PREFIX/kouja-init.sh"
  fi
  if [[ -f "$STAGE/README.md" ]]; then
    install -D -m 0644 "$STAGE/README.md" "$PREFIX/share/doc/kouja/README.md"
  fi
  if [[ -f "$STAGE/LICENSE" ]]; then
    install -D -m 0644 "$STAGE/LICENSE" "$PREFIX/share/doc/kouja/LICENSE"
  fi
}

install_config() {
  if [[ "$CONFIG_CHANGED" != "1" ]]; then
    return
  fi
  if [[ -f "$CONFIG_FILE" ]]; then
    local backup
    backup="${CONFIG_FILE}.bak.$(date +%Y%m%d%H%M%S).$$"
    cp -a "$CONFIG_FILE" "$backup"
    say "Backed up existing config to $backup"
  fi
  install -D -m 0600 "$WORKDIR/config.yaml" "$CONFIG_FILE"
  say "Wrote $CONFIG_FILE"
}

render_agent_unit() {
  local dest="$1" src="$STAGE/deploy/systemd/kouja-agent.service" tmp="$WORKDIR/kouja-agent.service"
  if [[ -f "$src" ]]; then
    sed -e "s|/usr/local/bin/kouja-agent|$PREFIX/kouja-agent|g" \
      -e "s|/etc/kouja/config.yaml|$CONFIG_FILE|g" "$src" >"$tmp"
  else
    cat >"$tmp" <<EOF
[Unit]
Description=kouja per-host block storage agent
After=network-online.target tlshd.service
Wants=network-online.target

[Service]
Type=simple
User=root
KeyringMode=shared
ExecStart=$PREFIX/kouja-agent --config $CONFIG_FILE
Restart=on-failure
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF
  fi
  install -D -m 0644 "$tmp" "$dest"
}

render_backup_unit() {
  local dest="$1" src="$STAGE/deploy/systemd/kouja-backup.service" tmp="$WORKDIR/kouja-backup.service"
  if [[ -f "$src" ]]; then
    sed -e "s|/usr/local/bin/kouja-backup|$PREFIX/kouja-backup|g" \
      -e "s|/etc/kouja/config.yaml|$CONFIG_FILE|g" "$src" >"$tmp"
  else
    cat >"$tmp" <<EOF
[Unit]
Description=kouja recovery backup worker
After=network-online.target kouja-agent.service
Wants=network-online.target

[Service]
Type=oneshot
User=root
KeyringMode=shared
Nice=10
IOSchedulingClass=best-effort
IOSchedulingPriority=7
ExecStart=$PREFIX/kouja-backup --config $CONFIG_FILE
EOF
  fi
  install -D -m 0644 "$tmp" "$dest"
}

install_units() {
  step "Installing systemd units"
  render_agent_unit "/etc/systemd/system/kouja-agent.service"

  if [[ -x "$PREFIX/kouja-backup" ]]; then
    render_backup_unit "/etc/systemd/system/kouja-backup.service"
    cat >"$WORKDIR/kouja-backup.timer" <<EOF
[Unit]
Description=Periodic kouja recovery backup

[Timer]
OnBootSec=5min
OnUnitActiveSec=${BACKUP_INTERVAL_SECONDS}s
RandomizedDelaySec=30s
Unit=kouja-backup.service

[Install]
WantedBy=timers.target
EOF
    install -D -m 0644 "$WORKDIR/kouja-backup.timer" \
      "/etc/systemd/system/kouja-backup.timer"
  fi

  cat >"$WORKDIR/kouja-tmpfiles.conf" <<EOF
d $PREFIX 0755 root root -
d $CONFIG_DIR 0700 root root -
d $TLS_DIR 0700 root root -
d $DATA_DIR 0700 root root -
d $DATA_DIR/backups 0700 root root -
d $CA_CERT_DIR 0700 root root -
EOF
  install -D -m 0644 "$WORKDIR/kouja-tmpfiles.conf" "/etc/tmpfiles.d/kouja-agent.conf"

  if command -v systemd-tmpfiles >/dev/null 2>&1; then
    systemd-tmpfiles --create /etc/tmpfiles.d/kouja-agent.conf ||
      warn "systemd-tmpfiles could not create all directories"
  fi
}

start_services() {
  if truthy "$NO_START"; then
    if systemd_available; then
      systemctl daemon-reload 2>/dev/null || warn "could not reload systemd units"
    fi
    warn "KOUJA_NO_START=1 / --no-start: services were installed but not started"
    return
  fi
  if ! systemd_available; then
    warn "systemd is not running; units are installed but services were not started"
    return
  fi

  step "Starting services"
  if systemctl list-unit-files --no-legend target.service 2>/dev/null |
       grep -E '^target\.service[[:space:]]' >/dev/null; then
    systemctl disable --now target.service 2>/dev/null || true
  fi

  systemctl daemon-reload
  systemctl enable kouja-agent.service >/dev/null
  if ! systemctl restart kouja-agent.service; then
    systemctl status kouja-agent.service --no-pager || true
    journalctl -u kouja-agent.service -n 40 --no-pager || true
    die "kouja-agent.service failed to start"
  fi

  if [[ -x "$PREFIX/kouja-backup" && -f /etc/systemd/system/kouja-backup.timer ]]; then
    systemctl enable --now kouja-backup.timer >/dev/null ||
      warn "could not enable kouja-backup.timer"
  fi

  local attempt=0
  while ((attempt < 10)); do
    systemctl is-active --quiet kouja-agent.service && break
    sleep 0.5
    attempt=$((attempt + 1))
  done
  if ! systemctl is-active --quiet kouja-agent.service; then
    systemctl status kouja-agent.service --no-pager || true
    journalctl -u kouja-agent.service -n 40 --no-pager || true
    die "kouja-agent.service is not active"
  fi
  say "kouja-agent.service is active"
}

write_marker() {
  {
    printf 'version=%s\n' "$VERSION"
    printf 'installed_at=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf 'archive=%s\n' "$ARCHIVE_URL"
    printf 'prefix=%s\n' "$PREFIX"
    printf 'config=%s\n' "$CONFIG_FILE"
  } >"$PREFIX/.installed.new"
  chmod 0644 "$PREFIX/.installed.new"
  mv -f "$PREFIX/.installed.new" "$PREFIX/.installed"
  printf '%s\n' "$VERSION" >"$PREFIX/VERSION"
  chmod 0644 "$PREFIX/VERSION"
}

print_summary() {
  local host_for_client="${LISTEN_ADDRESS%:*}" listen_port="${LISTEN_ADDRESS##*:}"
  case "$host_for_client" in
    0.0.0.0|'[::]'|::|'') host_for_client="127.0.0.1" ;;
  esac

  say ""
  say "${GREEN}kouja $VERSION installed.${RESET}"
  say "  Prefix:    $PREFIX"
  say "  Binaries:  ${INSTALLED_BINS[*]:-none}"
  say "  Config:    $CONFIG_FILE"
  say "  Data:      $DATA_DIR"
  say "  TLS:       $TLS_DIR"
  if systemd_available; then
    say "  Agent:     $(systemctl is-active kouja-agent.service 2>/dev/null || echo inactive)"
  fi
  if ((${#INSTALLED_BINS[@]} > 0)); then
    say ""
    say "  Included helpers:"
    if [[ -f "$PREFIX/kouja-init.sh" ]]; then
      say "    $PREFIX/kouja-init.sh"
    fi
    if [[ -f "$PREFIX/config.example.yaml" ]]; then
      say "    $PREFIX/config.example.yaml"
    fi
  fi

  if [[ "$GENERATED_TLS" == "1" ]]; then
    say ""
    warn "A local test CA and certificates were generated."
    warn "For production use certificates from your operator PKI."
    say "  Client CA:   $TLS_CLIENT_CA_FILE"
    if ((${#CLIENT_CERTS[@]} > 0)); then
      say "  Client certs:"
      local cert
      for cert in "${CLIENT_CERTS[@]}"; do
        say "    $cert"
      done
    fi
    say "  Test with:"
    say "    curl --cacert $TLS_CLIENT_CA_FILE \\"
    if ((${#CLIENT_CERTS[@]} > 0)); then
      local main_cert="${CLIENT_CERTS[0]}" main_key="${CLIENT_CERTS[0]%.crt}.key"
      say "      --cert $main_cert --key $main_key \\"
    fi
    say "      https://${host_for_client}:${listen_port}/v1/admin/vgs"
  fi

  if [[ "$ADMIN_UI_ENABLED" == "true" ]]; then
    warn "The admin UI has no authentication and is loopback-only; do not proxy or port-forward it."
  fi

  say ""
  say "Next steps:"
  if [[ -z "$STORAGE_VGS" && -z "$STORAGE_CLASSES" ]]; then
    say "  1. Create or register an LVM volume group for kouja (do not use the root VG)."
  else
    say "  1. Verify the configured volume groups exist: vgs"
  fi
  say "  2. Review $CONFIG_FILE and restart with: systemctl restart kouja-agent"
  say "  3. Allow these ports on the storage network:"
  say "       9443/tcp control API (mTLS)"
  [[ "$ISCSI_ENABLED" == "true" ]] && say "       ${ISCSI_PORT}/tcp iSCSI"
  [[ "$NVME_ENABLED" == "true" ]] && say "       ${NVME_PORT}/tcp NVMe/TCP"
  [[ "$METRICS_ENABLED" == "true" ]] && say "       ${METRICS_ADDRESS} metrics (keep loopback or firewall it)"
  say "  4. Follow the agent: journalctl -u kouja-agent -f"
}

main() {
  parse_args "$@"
  require_root
  check_os
  check_existing_install
  compute_settings

  # A forced reinstall must not leave an old completion marker behind if the
  # upgrade fails halfway through; otherwise a later run would mistake the
  # partially replaced installation for a completed one.
  if truthy "$FORCE"; then
    rm -f "$PREFIX/.installed"
  fi

  if [[ -f "$CONFIG_FILE" ]] && ! truthy "$RESET_CONFIG"; then
    KEEP_CONFIG=1
  fi

  prepare_directories

  WORKDIR="$(mktemp -d "${TMPDIR:-/var/tmp}/kouja-install.XXXXXX")"
  [[ -d "$WORKDIR" ]] || die "could not create a temporary directory"

  install_packages
  resolve_archive
  download_archive
  extract_archive
  if [[ "$KEEP_CONFIG" != "1" ]]; then
    prepare_tls
    validate_config_paths
  fi
  prepare_config
  setup_host
  install_files
  install_config
  install_units
  start_services
  write_marker
  print_summary
}

main "$@"
