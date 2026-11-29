#!/usr/bin/env bash
# debian-init.sh - early-boot wrapper for kouja on a Debian root filesystem.
#
# PHASE 5:
#   * preflight the already-mounted root filesystem
#   * parse admin_console=... from the kernel command line
#   * start a detached interactive root bash on that console
#   * set root's password from the ROOT_PWD environment variable, if present
#   * prepare systemd-networkd DHCP configuration for all interfaces
#   * launch systemd --system in mount/PID/UTS/IPC namespaces with the network
#     namespace shared
#   * wait until systemd and multi-user.target are ready
#   * run the kouja installer through nsenter inside that systemd namespace
#
# This script is intended to run as PID 1 before systemd. It must never exit
# silently while PID 1; after installation it supervises the nested systemd.
#
# Test overrides:
#   KOUJA_INIT_TEST_EXIT=1   return instead of holding PID 1
#   KOUJA_CMDLINE_FILE=...   read a fake kernel command line
#   KOUJA_DEV_DIR=...        use a fake /dev directory
#   KOUJA_RUN_DIR=...        use a fake /run directory
#   KOUJA_ADMIN_TERM=...     TERM for the console shell (default: linux)
#   INSTALLER_FILE=...       installer filename next to debian-init.sh
#                             (default: debian-install.sh)
#   KOUJA_INIT_SKIP_INSTALL=1 stop after systemd readiness without installing
#   KOUJA_KEEP_INSTALLER_DIR=1 keep /run/rookery after the installer runs
#   KOUJA_INIT_LOG=...       persistent wrapper log (default: /var/log/kouja-init.log)
set -Eeuo pipefail
umask 022
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}"

readonly PROG="kouja-init"
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
KMSG="${KOUJA_KMSG:-/dev/kmsg}"
LOGFILE="${KOUJA_INIT_LOG:-/var/log/kouja-init.log}"
RUN_DIR="${KOUJA_RUN_DIR:-/run}"
DEV_DIR="${KOUJA_DEV_DIR:-/dev}"
CMDLINE_FILE="${KOUJA_CMDLINE_FILE:-/proc/cmdline}"
ADMIN_TERM="${KOUJA_ADMIN_TERM:-linux}"

PID1=0
[[ "$$" -eq 1 ]] && PID1=1

RW_TEST=""
ADMIN_CONSOLE_RAW=""
ADMIN_CONSOLE_NAME=""
ADMIN_CONSOLE_DEV=""
ACTIVE_CONSOLE_NAMES=()
ACTIVE_CONSOLE_DEVS=()
ADMIN_SHELL_PID=""
STARTED_SHELL_PID=""
ADMIN_CONSOLE_EXISTING=0
ACTIVE_CONSOLE_EXISTING=0
SHELL_STARTED=0
ROOT_PASSWORD_STATUS="unchanged"
PREFLIGHT_WARNINGS=0
SYSTEMD_BIN=""
SYSTEMD_HOST_PID=""
UNSHARE_PID=""
SYSTEMD_NSENTER_ARGS=()
GETTY_MASK_MARKER="/etc/kouja-init-getty-masked"
INSTALLER_FILE="${INSTALLER_FILE:-${KOUJA_INSTALLER_FILE:-}}"
INSTALLER_NAME=""
STAGE_DIR="/opt/kouja-install"
INSTALLER_VIEW_MOUNTED=0
INSTALLER_NESTED_MOUNT=0

_kmsg() {
  local level="$1"
  shift
  if [[ -w "$KMSG" ]]; then
    printf '<%s>%s: %s\n' "$level" "$PROG" "$*" >"$KMSG" 2>/dev/null || true
  fi
}

_log_file() {
  local level="$1"
  shift
  printf '%s %s[%s]: %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ' 2>/dev/null || true)" \
    "$PROG" "$level" "$*" >>"$LOGFILE" 2>/dev/null || true
}

# True when the fd already points at a console/tty. In that case writing to
# /dev/kmsg as well would print the same line twice on that console.
fd_is_console() {
  local fd="$1" target=""
  if [[ -r "/proc/self/fd/$fd" ]]; then
    target="$(readlink "/proc/self/fd/$fd" 2>/dev/null || true)"
  fi
  case "$target" in
    /dev/kmsg|/dev/console|/dev/tty*|/dev/hvc*|/dev/pts/*) return 0 ;;
  esac
  [[ -t "$fd" ]]
}

log() {
  printf '%s: %s\n' "$PROG" "$*"
  _log_file INFO "$*"
  if ! fd_is_console 1; then
    _kmsg 6 "$*"
  fi
}

warn() {
  printf '%s: WARN: %s\n' "$PROG" "$*" >&2
  _log_file WARN "$*"
  if ! fd_is_console 2; then
    _kmsg 4 "$*"
  fi
}

err() {
  printf '%s: ERROR: %s\n' "$PROG" "$*" >&2
  _log_file ERROR "$*"
  if ! fd_is_console 2; then
    _kmsg 3 "$*"
  fi
}

preflight_warn() {
  warn "$*"
  PREFLIGHT_WARNINGS=$((PREFLIGHT_WARNINGS + 1))
}

cleanup() {
  if [[ -n "$RW_TEST" ]]; then
    rm -f -- "$RW_TEST" 2>/dev/null || true
  fi
}

hold_pid1() {
  if [[ "$PID1" -eq 1 ]]; then
    log "holding PID 1 for diagnostics"
    if [[ -n "$SYSTEMD_HOST_PID" ]] && process_alive "$SYSTEMD_HOST_PID"; then
      supervise_systemd_shutdown
    fi
    while :; do
      sleep 3600
    done
  fi
}

die() {
  err "$*"
  hold_pid1
  exit 1
}

on_error() {
  local status=$?
  err "command failed (line $1, status $status): $BASH_COMMAND"
  hold_pid1
  exit "$status"
}

trap cleanup EXIT
trap 'on_error "$LINENO"' ERR
# PID 1 must survive getty vhangup/HUP while a separate console is in use.
trap '_kmsg 4 "ignoring SIGHUP"' HUP
trap '_kmsg 4 "ignoring SIGTERM"' TERM
trap '_kmsg 4 "ignoring SIGINT"' INT
trap '' PIPE

is_mounted() {
  local path="$1"
  [[ -r /proc/mounts ]] || return 1
  awk -v p="$path" '$2 == p { found = 1 } END { exit !found }' /proc/mounts
}

preflight_basic() {
  [[ "${EUID:-$(id -u)}" -eq 0 ]] || die "must run as root"

  local cmd
  for cmd in bash setsid awk grep sleep mkdir cat env rm chmod readlink cp ln date mount mountpoint umount install dirname tee sync; do
    command -v "$cmd" >/dev/null 2>&1 ||
      die "required command missing: $cmd"
  done

  [[ -r "$CMDLINE_FILE" ]] || die "cannot read kernel command line: $CMDLINE_FILE"
  [[ -d "$DEV_DIR" ]] || die "device directory missing: $DEV_DIR"

  local path
  for path in /proc /sys /dev; do
    is_mounted "$path" || die "$path is not mounted"
  done

  if [[ ! -d "$RUN_DIR" ]]; then
    mkdir -p "$RUN_DIR" || die "cannot create run directory: $RUN_DIR"
  fi
  [[ -w "$RUN_DIR" ]] || die "run directory is not writable: $RUN_DIR"

  RW_TEST="/.kouja-init-rw-test.$$"
  if ! ( : >"$RW_TEST" ) 2>/dev/null; then
    die "root filesystem is not writable"
  fi
  rm -f -- "$RW_TEST"
  RW_TEST=""

  log "PID1=$PID1 pid=$$ rootfs=writable"
}

parse_admin_console() {
  local -a tokens=()
  local token raw name

  read -r -a tokens <<<"$(<"$CMDLINE_FILE")"
  raw=""
  for token in "${tokens[@]}"; do
    case "$token" in
      admin_console=*) raw="${token#admin_console=}" ;;
    esac
  done

  if [[ -z "$raw" ]]; then
    log "no admin_console= in kernel command line"
    return 0
  fi

  name="$raw"
  if [[ "$name" == /dev/* ]]; then
    name="${name#/dev/}"
  elif [[ "$name" == /* ]]; then
    err "admin_console must be a /dev/ path or a bare device name: $raw"
    return 1
  fi

  if [[ -z "$name" || "$name" == "." || "$name" == ".." ]]; then
    err "invalid admin_console device: $raw"
    return 1
  fi
  if [[ ! "$name" =~ ^[A-Za-z0-9._-]+$ ]]; then
    err "invalid admin_console device name: $name"
    return 1
  fi

  ADMIN_CONSOLE_RAW="$raw"
  ADMIN_CONSOLE_NAME="$name"
  ADMIN_CONSOLE_DEV="$DEV_DIR/$name"
  log "admin_console=$ADMIN_CONSOLE_DEV (raw=$ADMIN_CONSOLE_RAW, name=$ADMIN_CONSOLE_NAME)"
}

wait_for_device() {
  local dev="$1" attempt=0
  while ((attempt < 20)); do
    [[ -c "$dev" ]] && return 0
    sleep 0.25
    attempt=$((attempt + 1))
  done
  return 1
}

setsid_supports_ctty() {
  setsid --help 2>&1 | grep -F -- '--ctty' >/dev/null
}

# Launch the shell with or without --ctty. Returns success only if it is still
# alive after a short settle period.
try_launch_shell() {
  local dev="$1" use_ctty="$2"
  local -a args=()
  local pid

  if [[ "$use_ctty" == "1" ]]; then
    args+=(--ctty)
  fi

  # The console is both the shell's stdin and stdout by design.
  # shellcheck disable=SC2094
  # Do not expose ROOT_PWD to the interactive admin shell or its children.
  setsid "${args[@]}" env -u ROOT_PWD TERM="$ADMIN_TERM" HOME=/root SHELL=/bin/bash \
    bash -i <"$dev" >"$dev" 2>&1 &
  pid=$!

  sleep 0.3
  if kill -0 "$pid" 2>/dev/null; then
    STARTED_SHELL_PID="$pid"
    return 0
  fi
  wait "$pid" 2>/dev/null || true
  return 1
}

start_shell() {
  local dev="$1" label="$2" pidfile="$3"
  local old

  if [[ -f "$pidfile" ]]; then
    old="$(cat "$pidfile" 2>/dev/null || true)"
    if [[ "$old" =~ ^[0-9]+$ ]] && kill -0 "$old" 2>/dev/null; then
      log "$label is already running (pid $old)"
      SHELL_STARTED=1
      ADMIN_SHELL_PID="$old"
      return 0
    fi
    rm -f -- "$pidfile"
  fi

  printf '\n%s: %s on %s (raw root shell, no login)\n' \
    "$PROG" "$label" "$dev" >"$dev" 2>/dev/null || true

  STARTED_SHELL_PID=""
  if setsid_supports_ctty && try_launch_shell "$dev" 1; then
    :
  else
    if setsid_supports_ctty; then
      warn "could not set $dev as the controlling terminal; retrying without --ctty"
    else
      warn "setsid does not support --ctty; starting $label without a controlling terminal"
    fi
    if ! try_launch_shell "$dev" 0; then
      err "$label exited immediately on $dev"
      return 1
    fi
  fi

  printf '%s\n' "$STARTED_SHELL_PID" >"$pidfile"
  chmod 0600 "$pidfile"
  SHELL_STARTED=1
  ADMIN_SHELL_PID="$STARTED_SHELL_PID"
  log "$label running on $dev (pid $ADMIN_SHELL_PID)"
}

console_holders() {
  local dev="$1" fd target pid found=""
  for fd in /proc/[0-9]*/fd/0 /proc/[0-9]*/fd/1 /proc/[0-9]*/fd/2; do
    [[ -e "$fd" ]] || continue
    target="$(readlink "$fd" 2>/dev/null || true)"
    [[ "$target" == "$dev" ]] || continue
    pid="${fd#/proc/}"
    pid="${pid%%/*}"
    [[ "$pid" == "$$" ]] && continue
    case " $found " in
      *" $pid "*) ;;
      *) found+=" $pid" ;;
    esac
  done
  [[ -n "$found" ]] || return 1
  printf '%s' "${found# }"
}

add_active_console() {
  local name="$1" existing
  [[ -n "$name" ]] || return 0
  [[ "$name" =~ ^[A-Za-z0-9._-]+$ ]] || return 0
  for existing in "${ACTIVE_CONSOLE_NAMES[@]}"; do
    [[ "$existing" == "$name" ]] && return 0
  done
  ACTIVE_CONSOLE_NAMES+=("$name")
  ACTIVE_CONSOLE_DEVS+=("$DEV_DIR/$name")
}

detect_active_consoles() {
  local raw
  local -a tokens=()
  local from_sys=0
  if [[ -r /sys/class/tty/console/active ]]; then
    read -r -a tokens <<<"$(cat /sys/class/tty/console/active)"
    if [[ ${#tokens[@]} -gt 0 ]]; then
      from_sys=1
    fi
  fi
  if [[ "$from_sys" -eq 1 ]]; then
    for raw in "${tokens[@]}"; do
      [[ "$raw" == /dev/* ]] && raw="${raw#/dev/}"
      add_active_console "$raw"
    done
  else
    read -r -a tokens <<<"$(<"$CMDLINE_FILE")"
    for raw in "${tokens[@]}"; do
      case "$raw" in
        console=*) raw="${raw#console=}" ;;
        *) continue ;;
      esac
      raw="${raw%%,*}"
      [[ "$raw" == /dev/* ]] && raw="${raw#/dev/}"
      add_active_console "$raw"
    done
  fi
  if [[ ${#ACTIVE_CONSOLE_NAMES[@]} -gt 0 ]]; then
    log "active console(s): ${ACTIVE_CONSOLE_NAMES[*]}"
  else
    warn "could not determine the active kernel console"
  fi
  if [[ -n "$ADMIN_CONSOLE_NAME" && ${#ACTIVE_CONSOLE_NAMES[@]} -gt 0 ]]; then
    local found=0 name
    for name in "${ACTIVE_CONSOLE_NAMES[@]}"; do
      [[ "$name" == "$ADMIN_CONSOLE_NAME" ]] && found=1
    done
    if [[ "$found" -eq 0 ]]; then
      warn "admin_console=/dev/$ADMIN_CONSOLE_NAME is not the kernel active console (active: ${ACTIVE_CONSOLE_NAMES[*]}); using it as a separate admin console"
    fi
  fi
}

start_admin_console() {
  local holders="" dev
  if [[ "$PID1" -eq 0 && ( -t 0 || -t 1 || -t 2 ) ]]; then
    warn "started from an existing interactive terminal; not starting another admin shell"
    ADMIN_CONSOLE_EXISTING=1
  fi
  if [[ -n "$ADMIN_CONSOLE_DEV" ]]; then
    if ! wait_for_device "$ADMIN_CONSOLE_DEV"; then
      err "admin_console device not found after 5s: $ADMIN_CONSOLE_DEV"
      return 1
    fi
    if holders="$(console_holders "$ADMIN_CONSOLE_DEV")"; then
      warn "admin console $ADMIN_CONSOLE_DEV is already held by pid(s) $holders; not starting a second shell"
      ADMIN_CONSOLE_EXISTING=1
    fi
  fi

  # Detect an outer session on the kernel-active console even when the admin
  # console is a separate device. This only suppresses a duplicate nested
  # getty; it does not prevent the raw admin shell on its own console.
  for dev in "${ACTIVE_CONSOLE_DEVS[@]}"; do
    [[ "$dev" == "$ADMIN_CONSOLE_DEV" ]] && continue
    if holders="$(console_holders "$dev")"; then
      warn "active console $dev is already held by pid(s) $holders"
      ACTIVE_CONSOLE_EXISTING=1
    fi
  done

  if [[ -z "$ADMIN_CONSOLE_DEV" || "$ADMIN_CONSOLE_EXISTING" -eq 1 ]]; then
    return 0
  fi
  start_shell "$ADMIN_CONSOLE_DEV" "admin console" \
    "$RUN_DIR/kouja-init-admin.pid"
}

root_shadow_present() {
  [[ -r /etc/shadow ]] &&
    awk -F: '$1 == "root" && $2 ~ /^\$/ { found = 1 } END { exit !found }' /etc/shadow
}

configure_root_password() {
  local password="${ROOT_PWD:-}"
  local hash="" ok=0

  # Remove the secret from this process immediately. The interactive console
  # was already started with ROOT_PWD stripped from its environment.
  unset ROOT_PWD

  if [[ -z "$password" ]]; then
    log "ROOT_PWD is not set; leaving root password unchanged"
    ROOT_PASSWORD_STATUS="unchanged"
    return 0
  fi

  if [[ "$password" == *$'\n'* || "$password" == *$'\r'* ]]; then
    die "ROOT_PWD must not contain newlines"
  fi

  log "ROOT_PWD is set; updating root password"

  # chpasswd is the least intrusive path, but its input format is
  # root:password, so a colon in the password needs the hashing fallback.
  if [[ "$password" != *:* ]] && command -v chpasswd >/dev/null 2>&1; then
    if printf 'root:%s\n' "$password" | chpasswd 2>/dev/null; then
      ok=1
    else
      warn "chpasswd failed; trying the SHA-512 fallback"
    fi
  fi

  if [[ "$ok" != "1" ]] && command -v openssl >/dev/null 2>&1; then
    if hash="$(printf '%s' "$password" | openssl passwd -6 -stdin 2>/dev/null)" &&
       [[ -n "$hash" ]]; then
      if command -v chpasswd >/dev/null 2>&1 &&
         printf 'root:%s\n' "$hash" | chpasswd -e 2>/dev/null; then
        ok=1
      elif command -v usermod >/dev/null 2>&1 &&
           usermod -p "$hash" root 2>/dev/null; then
        ok=1
      else
        warn "could not apply the root password hash"
      fi
    else
      warn "openssl could not hash the root password"
    fi
    unset hash
  fi

  if [[ "$ok" != "1" ]]; then
    die "could not set the root password from ROOT_PWD"
  fi
  if ! root_shadow_present; then
    die "root password update did not produce a usable /etc/shadow entry"
  fi

  ROOT_PASSWORD_STATUS="updated"
  log "root password updated"
}

find_unit_bin() {
  local name="$1" dir
  for dir in /lib/systemd /usr/lib/systemd; do
    if [[ -x "$dir/$name" ]]; then
      printf '%s' "$dir/$name"
      return 0
    fi
  done
  return 1
}

find_unit_file() {
  local name="$1" dir
  for dir in /usr/lib/systemd/system /lib/systemd/system; do
    if [[ -f "$dir/$name" ]]; then
      printf '%s' "$dir/$name"
      return 0
    fi
  done
  return 1
}

enable_unit() {
  local unit="$1" target="$2" src
  if command -v systemctl >/dev/null 2>&1 &&
     systemctl --root=/ enable "$unit" >/dev/null 2>&1; then
    return 0
  fi
  if ! src="$(find_unit_file "$unit")"; then
    return 1
  fi
  mkdir -p "/etc/systemd/system/$target.wants"
  ln -sfn "$src" "/etc/systemd/system/$target.wants/$unit"
}

configure_dns() {
  local backup
  if find_unit_bin systemd-resolved >/dev/null 2>&1; then
    if ! enable_unit systemd-resolved.service multi-user.target; then
      warn "could not enable systemd-resolved.service"
      return 0
    fi
    if [[ -L /etc/resolv.conf ]] &&
       readlink /etc/resolv.conf | grep -F 'systemd/resolve' >/dev/null; then
      log "/etc/resolv.conf already points at systemd-resolved"
      return 0
    fi
    # Keep a working static resolver for the pre-systemd admin shell. Phase 5
    # can switch to resolved after systemd is up if the static file is unusable.
    if grep -Eq '^[[:space:]]*nameserver[[:space:]]+' /etc/resolv.conf 2>/dev/null; then
      log "keeping existing /etc/resolv.conf; systemd-resolved is enabled but not yet selected"
      return 0
    fi
    if [[ -e /etc/resolv.conf ]]; then
      backup="/etc/resolv.conf.kouja-bak.$(date +%Y%m%d%H%M%S).$$"
      cp -a /etc/resolv.conf "$backup"
      log "backed up /etc/resolv.conf to $backup"
    fi
    if ln -sfn /run/systemd/resolve/stub-resolv.conf /etc/resolv.conf; then
      log "linked /etc/resolv.conf to systemd-resolved"
    else
      warn "could not link /etc/resolv.conf to systemd-resolved"
    fi
    return 0
  fi

  if grep -Eq '^[[:space:]]*nameserver[[:space:]]+' /etc/resolv.conf 2>/dev/null; then
    log "systemd-resolved is missing; using the existing /etc/resolv.conf DNS"
  else
    warn "systemd-resolved is missing and /etc/resolv.conf has no nameserver"
    warn "apt inside systemd may fail until DNS is provided"
  fi
}

configure_network() {
  if ! find_unit_bin systemd-networkd >/dev/null 2>&1; then
    die "systemd-networkd binary not found"
  fi
  if ! find_unit_file systemd-networkd.service >/dev/null 2>&1; then
    die "systemd-networkd.service unit not found"
  fi

  mkdir -p /etc/systemd/network

  cat >/etc/systemd/network/09-kouja-lo.network <<'EOF'
# Generated by kouja debian-init.sh: loopback must not use DHCP.
[Match]
Name=lo

[Network]
DHCP=no
LinkLocalAddressing=no
IPv6AcceptRA=no
EOF

  cat >/etc/systemd/network/10-kouja-all.network <<'EOF'
# Generated by kouja debian-init.sh: DHCP on every non-loopback interface.
[Match]
Name=*

[Network]
DHCP=yes
IPv6AcceptRA=yes

[DHCP]
UseDNS=yes
EOF

  chmod 0644 /etc/systemd/network/09-kouja-lo.network     /etc/systemd/network/10-kouja-all.network

  if ! enable_unit systemd-networkd.service multi-user.target; then
    die "could not enable systemd-networkd.service"
  fi
  if find_unit_file systemd-networkd.socket >/dev/null 2>&1; then
    if ! enable_unit systemd-networkd.socket sockets.target; then
      warn "could not enable systemd-networkd.socket"
    fi
  else
    warn "systemd-networkd.socket not found"
  fi

  configure_dns

  local wait_bin=""
  for wait_bin in /usr/lib/systemd/systemd-networkd-wait-online \
                  /lib/systemd/systemd-networkd-wait-online; do
    [[ -x "$wait_bin" ]] && break
    wait_bin=""
  done
  if [[ -n "$wait_bin" ]]; then
    install -d -m 0755 /etc/systemd/system/systemd-networkd-wait-online.service.d
    cat >/etc/systemd/system/systemd-networkd-wait-online.service.d/10-kouja-any.conf <<EOF
[Service]
ExecStart=
ExecStart=$wait_bin --any --timeout=30
EOF
    chmod 0644 /etc/systemd/system/systemd-networkd-wait-online.service.d/10-kouja-any.conf
    log "network-online wait bounded to any link, 30s"
  else
    warn "systemd-networkd-wait-online binary not found; boot may wait for all links"
  fi

  log "networkd DHCP configuration prepared for all non-loopback interfaces"
}

admin_console_is_active() {
  local name
  [[ -n "$ADMIN_CONSOLE_NAME" ]] || return 1
  for name in "${ACTIVE_CONSOLE_NAMES[@]}"; do
    [[ "$name" == "$ADMIN_CONSOLE_NAME" ]] && return 0
  done
  return 1
}

getty_mask_all() {
  admin_console_is_active && return 0
  [[ "$ACTIVE_CONSOLE_EXISTING" -eq 1 ]] && return 0
  return 1
}

mask_admin_getty() {
  local name unit
  local all=0
  local -a admin_names=() names=()
  [[ -n "$ADMIN_CONSOLE_NAME" ]] && admin_names+=("$ADMIN_CONSOLE_NAME")
  getty_mask_all && all=1

  if [[ "$all" -eq 1 ]]; then
    names=("${admin_names[@]}")
    for name in "${ACTIVE_CONSOLE_NAMES[@]}"; do
      local have=0 existing
      for existing in "${names[@]}"; do
        [[ "$existing" == "$name" ]] && have=1
      done
      [[ "$have" -eq 1 ]] || names+=("$name")
    done
  else
    names=("${admin_names[@]}")
  fi
  [[ ${#names[@]} -gt 0 ]] || return 0

  mkdir -p /etc/systemd/system
  if [[ "$all" -eq 1 ]]; then
    for unit in getty.target console-getty.service getty@.service \
                serial-getty@.service autovt@.service; do
      if ! ln -sfn /dev/null "/etc/systemd/system/$unit"; then
        warn "could not mask $unit"
      fi
    done
  fi
  for name in "${names[@]}"; do
    for unit in "getty@$name.service" "serial-getty@$name.service" "autovt@$name.service"; do
      if ! ln -sfn /dev/null "/etc/systemd/system/$unit"; then
        warn "could not mask $unit"
      fi
    done
  done

  : >"$GETTY_MASK_MARKER"
  for name in "${names[@]}"; do
    printf '%s\n' "getty@$name.service" "serial-getty@$name.service" \
      "autovt@$name.service"
  done >"$GETTY_MASK_MARKER"
  if [[ "$all" -eq 1 ]]; then
    printf '%s\n' getty.target console-getty.service getty@.service \
      serial-getty@.service autovt@.service >>"$GETTY_MASK_MARKER"
  fi
  chmod 0600 "$GETTY_MASK_MARKER"
  if [[ "$all" -eq 1 ]]; then
    log "masked all getty units; admin and active consoles overlap or are held"
  else
    log "masked getty units only for separate admin console ${names[*]}"
  fi
}

unmask_admin_getty() {
  local unit name
  local -a names=()
  [[ -n "$ADMIN_CONSOLE_NAME" ]] && names+=("$ADMIN_CONSOLE_NAME")
  for name in "${ACTIVE_CONSOLE_NAMES[@]}"; do
    local have=0 existing
    for existing in "${names[@]}"; do
      [[ "$existing" == "$name" ]] && have=1
    done
    [[ "$have" -eq 1 ]] || names+=("$name")
  done

  if [[ -f "$GETTY_MASK_MARKER" ]]; then
    while IFS= read -r unit; do
      [[ -n "$unit" ]] || continue
      if [[ -L "/etc/systemd/system/$unit" ]] &&
         [[ "$(readlink "/etc/systemd/system/$unit")" == "/dev/null" ]]; then
        rm -f "/etc/systemd/system/$unit"
      fi
    done <"$GETTY_MASK_MARKER"
    rm -f "$GETTY_MASK_MARKER"
    log "removed kouja getty masks; a getty/login may run on the active console"
    return 0
  fi

  for unit in getty.target console-getty.service getty@.service \
              serial-getty@.service autovt@.service; do
    if [[ -L "/etc/systemd/system/$unit" ]] &&
       [[ "$(readlink "/etc/systemd/system/$unit")" == "/dev/null" ]]; then
      rm -f "/etc/systemd/system/$unit"
    fi
  done
  for name in "${names[@]}"; do
    for unit in "getty@$name.service" "serial-getty@$name.service" "autovt@$name.service"; do
      if [[ -L "/etc/systemd/system/$unit" ]] &&
         [[ "$(readlink "/etc/systemd/system/$unit")" == "/dev/null" ]]; then
        rm -f "/etc/systemd/system/$unit"
      fi
    done
  done
}

process_alive() {
  local pid="$1" state
  [[ -r "/proc/$pid/stat" ]] || return 1
  read -r _ _ state _ <"/proc/$pid/stat" 2>/dev/null || return 1
  [[ "$state" != "Z" ]]
}

prepare_machine_id() {
  if [[ -s /etc/machine-id ]]; then
    return 0
  fi
  if command -v systemd-machine-id-setup >/dev/null 2>&1; then
    log "initializing /etc/machine-id"
    systemd-machine-id-setup
    return 0
  fi
  die "systemd-machine-id-setup is missing and /etc/machine-id is empty"
}

start_systemd() {
  local -a args=()
  if ! find_systemd_bin; then
    die "systemd binary not found"
  fi
  if [[ -e /run/systemd/private ]]; then
    die "systemd already appears to be running outside the namespace"
  fi
  if ! unshare --help 2>&1 | grep -F -- '--mount-proc' >/dev/null; then
    die "unshare does not support --mount-proc"
  fi

  if [[ "${KOUJA_INIT_SKIP_INSTALL:-0}" != "1" ]]; then
    mount_installer_view
  fi

  prepare_machine_id
  if [[ "$SHELL_STARTED" -eq 1 || "$ADMIN_CONSOLE_EXISTING" -eq 1 ||
        "$ACTIVE_CONSOLE_EXISTING" -eq 1 || -n "$ADMIN_CONSOLE_DEV" ]]; then
    mask_admin_getty
  else
    unmask_admin_getty
    warn "no admin shell is active; leaving a nested getty available as fallback"
  fi

  args+=(--fork --pid --mount --mount-proc --uts --ipc)
  if unshare --help 2>&1 | grep -F -- '--kill-child' >/dev/null; then
    args+=(--kill-child)
  fi
  if unshare --help 2>&1 | grep -F -- '--propagation' >/dev/null; then
    args+=(--propagation private)
  fi
  # Keep the cgroup namespace shared: nested systemd is more reliable when it
  # manages the inherited cgroup hierarchy. Mount/PID/UTS/IPC remain isolated.
  log "starting systemd in mount, PID, UTS, IPC namespaces (network and cgroup shared)"

  # Run systemd directly under unshare. The forked child is PID 1 inside the
  # new namespaces; the outer wrapper tracks that child as the real systemd
  # process for nsenter.
  unshare "${args[@]}" env -u ROOT_PWD "$SYSTEMD_BIN" \
    --system --unit=multi-user.target &
  UNSHARE_PID=$!
  log "namespace process pid $UNSHARE_PID"
}

wait_for_systemd() {
  local attempt=0 child state

  while ((attempt < 30)); do
    child="$(cat "/proc/$UNSHARE_PID/task/$UNSHARE_PID/children" 2>/dev/null || true)"
    if [[ -z "$child" ]] && command -v ps >/dev/null 2>&1; then
      child="$(ps -o pid= --ppid "$UNSHARE_PID" 2>/dev/null | awk 'NR == 1 { print $1 }')"
    fi
    if [[ -z "$child" ]] && command -v pgrep >/dev/null 2>&1; then
      child="$(pgrep -P "$UNSHARE_PID" 2>/dev/null | awk 'NR == 1 { print $1 }')"
    fi
    if [[ -n "$child" ]]; then
      SYSTEMD_HOST_PID="${child%% *}"
      break
    fi
    if ! process_alive "$UNSHARE_PID"; then
      die "systemd namespace process exited before starting its child"
    fi
    sleep 1
    attempt=$((attempt + 1))
  done
  if [[ ! "$SYSTEMD_HOST_PID" =~ ^[0-9]+$ ]]; then
    die "could not determine the host PID of nested systemd within 30s"
  fi
  log "nested systemd host pid $SYSTEMD_HOST_PID"

  SYSTEMD_NSENTER_ARGS=(--target "$SYSTEMD_HOST_PID" --mount --pid --uts --ipc)

  attempt=0
  while ((attempt < 120)); do
    if ! process_alive "$SYSTEMD_HOST_PID"; then
      local status=0
      wait "$UNSHARE_PID" 2>/dev/null || status=$?
      die "nested systemd exited before becoming ready (status $status)"
    fi
    state="$(nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
      systemctl is-system-running 2>/dev/null || true)"
    case "$state" in
      running|degraded)
        if nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
           systemctl is-active --quiet multi-user.target; then
          if [[ "$state" == "degraded" ]]; then
            local failed
            failed="$(nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
              systemctl --failed --no-legend --no-pager 2>/dev/null || true)"
            if [[ -n "$failed" ]]; then
              warn "systemd reached multi-user.target in degraded state; failed units: $failed"
            else
              warn "systemd reached multi-user.target in degraded state"
            fi
          fi
          log "systemd is $state and multi-user.target is active"
          stop_nested_admin_getty
          kill_nested_console_readers
          reconcile_admin_shell
          return 0
        fi
        ;;
      maintenance)
        die "systemd entered maintenance mode"
        ;;
    esac
    sleep 1
    attempt=$((attempt + 1))
  done
  die "systemd did not become ready within 120s"
}

kill_nested_console_readers() {
  local holders outer_ns pid nested_ns comm dev all=0
  local -a pids=() devs=()
  [[ -n "$SYSTEMD_HOST_PID" ]] || return 0
  if [[ "$SHELL_STARTED" -ne 1 && "$ADMIN_CONSOLE_EXISTING" -ne 1 &&
        "$ACTIVE_CONSOLE_EXISTING" -ne 1 && -z "$ADMIN_CONSOLE_DEV" ]]; then
    return 0
  fi
  getty_mask_all && all=1
  [[ -n "$ADMIN_CONSOLE_DEV" ]] && devs+=("$ADMIN_CONSOLE_DEV")
  if [[ "$all" -eq 1 ]]; then
    for dev in "${ACTIVE_CONSOLE_DEVS[@]}"; do
      local have=0 existing
      for existing in "${devs[@]}"; do
        [[ "$existing" == "$dev" ]] && have=1
      done
      [[ "$have" -eq 1 ]] || devs+=("$dev")
    done
  fi
  [[ ${#devs[@]} -gt 0 ]] || return 0
  outer_ns="$(readlink "/proc/$$/ns/pid" 2>/dev/null || true)"
  for dev in "${devs[@]}"; do
    holders="$(console_holders "$dev")" || continue
    read -r -a pids <<<"$holders"
    for pid in "${pids[@]}"; do
      [[ "$pid" == "$ADMIN_SHELL_PID" || "$pid" == "$SYSTEMD_HOST_PID" ]] && continue
      nested_ns="$(readlink "/proc/$pid/ns/pid" 2>/dev/null || true)"
      [[ -n "$nested_ns" && "$nested_ns" != "$outer_ns" ]] || continue
      comm="$(cat "/proc/$pid/comm" 2>/dev/null || true)"
      case "$comm" in
        systemd*) continue ;;
      esac
      warn "terminating nested console reader pid $pid ($comm) on $dev"
      kill -TERM "$pid" 2>/dev/null || true
    done
  done
  sleep 0.5
  for dev in "${devs[@]}"; do
    holders="$(console_holders "$dev")" || continue
    read -r -a pids <<<"$holders"
    for pid in "${pids[@]}"; do
      [[ "$pid" == "$ADMIN_SHELL_PID" || "$pid" == "$SYSTEMD_HOST_PID" ]] && continue
      nested_ns="$(readlink "/proc/$pid/ns/pid" 2>/dev/null || true)"
      [[ -n "$nested_ns" && "$nested_ns" != "$outer_ns" ]] || continue
      comm="$(cat "/proc/$pid/comm" 2>/dev/null || true)"
      case "$comm" in
        systemd*) continue ;;
      esac
      kill -KILL "$pid" 2>/dev/null || true
    done
  done
}

reconcile_admin_shell() {
  local holders pid other=0
  local -a pids=()
  [[ -n "$ADMIN_SHELL_PID" && -n "$ADMIN_CONSOLE_DEV" ]] || return 0
  holders="$(console_holders "$ADMIN_CONSOLE_DEV")" || return 0
  read -r -a pids <<<"$holders"
  local outer_ns nested_ns
  outer_ns="$(readlink "/proc/$$/ns/pid" 2>/dev/null || true)"
  for pid in "${pids[@]}"; do
    [[ "$pid" == "$ADMIN_SHELL_PID" ]] && continue
    nested_ns="$(readlink "/proc/$pid/ns/pid" 2>/dev/null || true)"
    if [[ -n "$nested_ns" && "$nested_ns" == "$outer_ns" ]]; then
      other=1
    fi
  done
  if [[ "$other" -eq 1 ]]; then
    warn "another session is using $ADMIN_CONSOLE_DEV; closing the extra raw admin shell"
    kill "$ADMIN_SHELL_PID" 2>/dev/null || true
    SHELL_STARTED=0
    ADMIN_CONSOLE_EXISTING=1
    ADMIN_SHELL_PID=""
  fi
}

stop_nested_admin_getty() {
  local name unit active all=0
  local -a names=()
  getty_mask_all && all=1
  if [[ "$all" -eq 1 ]]; then
    [[ -n "$ADMIN_CONSOLE_NAME" ]] && names+=("$ADMIN_CONSOLE_NAME")
    for name in "${ACTIVE_CONSOLE_NAMES[@]}"; do
      local have=0 existing
      for existing in "${names[@]}"; do
        [[ "$existing" == "$name" ]] && have=1
      done
      [[ "$have" -eq 1 ]] || names+=("$name")
    done
  else
    names=("$ADMIN_CONSOLE_NAME")
  fi
  [[ ${#names[@]} -gt 0 ]] || return 0
  if [[ "$SHELL_STARTED" -ne 1 && "$ADMIN_CONSOLE_EXISTING" -ne 1 &&
        "$ACTIVE_CONSOLE_EXISTING" -ne 1 && -z "$ADMIN_CONSOLE_DEV" ]]; then
    return 0
  fi

  active="$(nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
    systemctl list-units --type=service --state=active --no-legend \
    'getty*' 'serial-getty*' 'console-getty*' 2>/dev/null || true)"
  if [[ -n "$active" ]]; then
    if [[ "$all" -eq 1 ]]; then
      warn "active nested getty units before stop: $active"
    else
      log "leaving active getty units for the systemd login console: $active"
    fi
  fi

  if [[ "$all" -eq 1 ]]; then
    nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
      systemctl stop getty.target console-getty.service 2>/dev/null || true
    nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
      systemctl mask --runtime getty.target console-getty.service getty@.service \
      serial-getty@.service autovt@.service 2>/dev/null || true
  fi
  for name in "${names[@]}"; do
    for unit in "getty@$name.service" "serial-getty@$name.service" "autovt@$name.service"; do
      nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
        systemctl stop "$unit" 2>/dev/null || true
      nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
        systemctl mask --runtime "$unit" 2>/dev/null || true
    done
  done

  active="$(nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
    systemctl list-units --type=service --state=active --no-legend \
    'getty*' 'serial-getty*' 'console-getty*' 2>/dev/null || true)"
  if [[ -n "$active" ]]; then
    if [[ "$all" -eq 1 ]]; then
      warn "nested getty units still active after stop: $active"
    else
      log "login getty remains active on the systemd console as intended"
    fi
  fi
  if [[ "$all" -eq 1 ]]; then
    log "stopped and runtime-masked all nested getty units for ${names[*]}"
  else
    log "masked only the separate admin console getty units for ${names[*]}"
  fi
}

resolve_installer() {
  local requested="$INSTALLER_FILE" name
  local -a matches=()

  if [[ -n "$requested" ]]; then
    [[ "$requested" != */* ]] ||
      die "INSTALLER_FILE must be a filename next to debian-init.sh, not a path: $requested"
    [[ -f "$SCRIPT_DIR/$requested" ]] ||
      die "installer not found: $SCRIPT_DIR/$requested"
    INSTALLER_NAME="$requested"
    return 0
  fi

  for name in debian-install.sh install.sh; do
    if [[ -f "$SCRIPT_DIR/$name" ]]; then
      INSTALLER_NAME="$name"
      return 0
    fi
  done

  mapfile -t matches < <(compgen -G "$SCRIPT_DIR/*install*.sh" || true)
  case ${#matches[@]} in
    0)
      die "no installer file next to debian-init.sh; set INSTALLER_FILE"
      ;;
    1)
      INSTALLER_NAME="${matches[0]##*/}"
      ;;
    *)
      die "multiple installer files found (${matches[*]}); set INSTALLER_FILE to one filename"
      ;;
  esac
}


wait_for_network() {
  if nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
       systemd-networkd-wait-online --any --timeout=60 >/dev/null 2>&1; then
    log "network-online confirmed inside nested systemd"
  else
    warn "network-online was not confirmed within 60s; the installer may fail to reach apt"
  fi
}

mount_installer_view() {
  install -d -m 0700 "$STAGE_DIR"
  if mountpoint -q "$STAGE_DIR" 2>/dev/null; then
    umount "$STAGE_DIR" 2>/dev/null || die "could not clear old installer view: $STAGE_DIR"
  fi
  if ! mount --bind "$SCRIPT_DIR" "$STAGE_DIR"; then
    die "could not bind installer directory into $STAGE_DIR"
  fi
  INSTALLER_VIEW_MOUNTED=1
  log "bound installer directory $SCRIPT_DIR at $STAGE_DIR"
}

cleanup_installer_view() {
  if [[ "$INSTALLER_NESTED_MOUNT" -eq 1 ]]; then
    nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
      umount "$SCRIPT_DIR" 2>/dev/null || warn "could not unmount $SCRIPT_DIR inside systemd"
    INSTALLER_NESTED_MOUNT=0
  fi
  if [[ "$INSTALLER_VIEW_MOUNTED" -eq 1 ]]; then
    nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
      umount "$STAGE_DIR" 2>/dev/null || true
    if umount "$STAGE_DIR" 2>/dev/null; then
      INSTALLER_VIEW_MOUNTED=0
    else
      warn "could not unmount installer view $STAGE_DIR"
    fi
  fi
  rmdir "$STAGE_DIR" 2>/dev/null || true
}

delete_installer_dir() {
  cleanup_installer_view
  if [[ "${KOUJA_KEEP_INSTALLER_DIR:-0}" == "1" ]]; then
    log "KOUJA_KEEP_INSTALLER_DIR=1: keeping $SCRIPT_DIR"
    return 0
  fi
  case "$SCRIPT_DIR" in
    /run/?*) ;;
    *)
      warn "not deleting installer directory outside /run: $SCRIPT_DIR"
      return 0
      ;;
  esac
  if rm -rf -- "$SCRIPT_DIR"; then
    log "removed installer directory $SCRIPT_DIR"
  else
    warn "could not remove installer directory $SCRIPT_DIR"
  fi
}

run_installer() {
  local installer status=0
  if [[ "${KOUJA_INIT_SKIP_INSTALL:-0}" == "1" ]]; then
    warn "KOUJA_INIT_SKIP_INSTALL=1: not running the kouja installer"
    return 0
  fi

  resolve_installer
  installer="$SCRIPT_DIR/$INSTALLER_NAME"
  [[ -f "$installer" ]] || die "installer is missing: $installer"
  chmod 0755 "$installer" 2>/dev/null || true

  # If systemd sees /run/rookery directly, use it. Otherwise bind the
  # pre-created /opt view onto the same path inside the systemd mount
  # namespace so relative sibling files remain available at the original path.
  if ! nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
       test -f "$installer"; then
    case "$SCRIPT_DIR" in
      /run/?*)
        nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
          mkdir -p "$SCRIPT_DIR" || die "could not create $SCRIPT_DIR inside systemd"
        nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
          mount --bind "$STAGE_DIR" "$SCRIPT_DIR" ||
          die "could not bind $STAGE_DIR onto $SCRIPT_DIR inside systemd"
        INSTALLER_NESTED_MOUNT=1
        ;;
      *)
        die "installer is not visible inside systemd: $installer"
        ;;
    esac
  fi

  log "running installer inside nested systemd: $installer"
  log "installer log: /var/log/kouja-install.log"
  wait_for_network

  if ! nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials \
       --wd="$SCRIPT_DIR" -- "$installer" 2>&1 |
       tee -a /var/log/kouja-install.log; then
    status=1
  fi

  if [[ -f /opt/kouja/.installed ]]; then
    log "installation marker present: /opt/kouja/.installed"
  else
    warn "installation marker is missing: /opt/kouja/.installed (next boot will retry)"
  fi

  delete_installer_dir

  if [[ "$status" -eq 0 ]]; then
    log "installer completed successfully: $INSTALLER_NAME"
    return 0
  fi
  err "installer failed: $INSTALLER_NAME"
  hold_pid1
  return 1
}


find_systemd_bin() {
  local candidate
  if [[ -n "$SYSTEMD_BIN" ]]; then
    [[ -x "$SYSTEMD_BIN" ]]
    return
  fi
  for candidate in /lib/systemd/systemd /usr/lib/systemd/systemd; do
    if [[ -x "$candidate" ]]; then
      SYSTEMD_BIN="$candidate"
      return 0
    fi
  done
  return 1
}

preflight_full() {
  local cmd
  for cmd in unshare nsenter systemctl stat mountpoint; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
      preflight_warn "later phase requires missing command: $cmd"
    fi
  done

  if ! command -v openssl >/dev/null 2>&1; then
    preflight_warn "later phase needs openssl for TLS generation and password hashing"
  fi

  local dir
  for dir in /opt /etc /var /root; do
    if [[ ! -d "$dir" || ! -w "$dir" ]]; then
      preflight_warn "later phase needs a writable directory: $dir"
    fi
  done

  if find_systemd_bin; then
    log "systemd binary: $SYSTEMD_BIN"
  else
    preflight_warn "systemd binary not found (looked in /lib/systemd and /usr/lib/systemd)"
  fi

  local unit_bin
  for unit_bin in systemd-networkd systemd-resolved systemd-networkd-wait-online; do
    if [[ ! -x "/lib/systemd/$unit_bin" && ! -x "/usr/lib/systemd/$unit_bin" ]]; then
      if [[ "$unit_bin" == "systemd-resolved" ]]; then
        preflight_warn "systemd-resolved is missing; DHCP DNS will not be written to /etc/resolv.conf"
      else
        preflight_warn "networkd prerequisite missing: $unit_bin"
      fi
    fi
  done

  if is_mounted /sys/fs/cgroup; then
    local fstype
    fstype="$(stat -fc %T /sys/fs/cgroup 2>/dev/null || true)"
    if [[ "$fstype" != "cgroup2fs" ]]; then
      preflight_warn "/sys/fs/cgroup is not cgroup2 (found ${fstype:-unknown})"
    fi
  else
    preflight_warn "/sys/fs/cgroup is not mounted"
  fi

  if command -v unshare >/dev/null 2>&1; then
    if ! unshare --help 2>&1 | grep -F -- '--mount-proc' >/dev/null; then
      preflight_warn "unshare does not support --mount-proc"
    fi
    if ! unshare --help 2>&1 | grep -F -- '--kill-child' >/dev/null; then
      preflight_warn "unshare does not support --kill-child"
    fi
  fi
  if command -v nsenter >/dev/null 2>&1; then
    if ! nsenter --help 2>&1 | grep -F -- '--preserve-credentials' >/dev/null; then
      preflight_warn "nsenter does not support --preserve-credentials"
    fi
  fi

  if [[ "$PREFLIGHT_WARNINGS" -eq 0 ]]; then
    log "preflight complete; no later-phase issues detected"
  else
    warn "preflight complete with $PREFLIGHT_WARNINGS later-phase warning(s)"
  fi
}

systemd_shutdown_active() {
  local comm=""
  [[ -n "$SYSTEMD_HOST_PID" ]] || return 1
  comm="$(cat "/proc/$SYSTEMD_HOST_PID/comm" 2>/dev/null || true)"
  case "$comm" in
    systemd-shutdow*) return 0 ;;
  esac
  return 1
}

perform_shutdown() {
  local mode="$1"
  case "$mode" in
    reboot)
      log "systemd requested reboot; rebooting from outer PID 1"
      _kmsg 6 "rebooting from outer PID 1"
      sync 2>/dev/null || true
      if command -v reboot >/dev/null 2>&1; then
        if command -v timeout >/dev/null 2>&1; then
          timeout 5 reboot -f 2>/dev/null || true
        else
          reboot -f 2>/dev/null || true
        fi
      fi
      ;;
    poweroff)
      log "systemd requested poweroff; powering off from outer PID 1"
      _kmsg 6 "powering off from outer PID 1"
      sync 2>/dev/null || true
      if command -v poweroff >/dev/null 2>&1; then
        if command -v timeout >/dev/null 2>&1; then
          timeout 5 poweroff -f 2>/dev/null || true
        else
          poweroff -f 2>/dev/null || true
        fi
      fi
      ;;
    halt)
      log "systemd requested halt; halting from outer PID 1"
      _kmsg 6 "halting from outer PID 1"
      sync 2>/dev/null || true
      if command -v halt >/dev/null 2>&1; then
        if command -v timeout >/dev/null 2>&1; then
          timeout 5 halt -f 2>/dev/null || true
        else
          halt -f 2>/dev/null || true
        fi
      fi
      ;;
  esac
  log "shutdown command did not complete; exiting PID 1 for kernel policy"
  _kmsg 6 "exiting PID 1 for kernel reboot policy"
  sync 2>/dev/null || true
  exit 0
}

supervise_systemd_shutdown() {
  local status=0 mode="" deadline=0 watcher=""
  if [[ -z "$SYSTEMD_HOST_PID" ]] || ! process_alive "$SYSTEMD_HOST_PID"; then
    log "nested systemd is not running; nothing to supervise"
    return 1
  fi

  rm -f /run/kouja-shutdown-mode
  (
    while process_alive "$SYSTEMD_HOST_PID"; do
      local target
      for target in reboot poweroff halt; do
        if nsenter "${SYSTEMD_NSENTER_ARGS[@]}" --preserve-credentials -- \
             systemctl is-active --quiet "$target.target" 2>/dev/null; then
          printf '%s\n' "$target" >/run/kouja-shutdown-mode
          exit 0
        fi
      done
      sleep 1
    done
  ) &
  watcher=$!

  log "supervising nested systemd"
  while process_alive "$UNSHARE_PID" || process_alive "$SYSTEMD_HOST_PID"; do
    if [[ -z "$mode" && -s /run/kouja-shutdown-mode ]]; then
      mode="$(cat /run/kouja-shutdown-mode)"
      log "nested systemd entered $mode.target"
      _kmsg 6 "shutdown target: $mode"
      deadline=$((SECONDS + 5))
    fi
    if [[ -z "$mode" ]] && systemd_shutdown_active; then
      mode="$(cat /run/kouja-shutdown-mode 2>/dev/null || true)"
      [[ -n "$mode" ]] || mode="reboot"
      log "nested systemd-shutdown is active; using shutdown mode: $mode"
      _kmsg 6 "systemd-shutdown active; mode: $mode"
      deadline=$((SECONDS + 5))
    fi
    if [[ -n "$mode" && "$SECONDS" -ge "$deadline" ]]; then
      kill "$watcher" 2>/dev/null || true
      perform_shutdown "$mode"
    fi
    sleep 1
  done

  kill "$watcher" 2>/dev/null || true
  wait "$UNSHARE_PID" 2>/dev/null || status=$?
  [[ -n "$mode" ]] || mode="$(cat /run/kouja-shutdown-mode 2>/dev/null || true)"
  if [[ -n "$mode" ]]; then
    perform_shutdown "$mode"
  fi

  log "nested systemd exited; exiting PID 1 to let kernel reboot policy run"
  exit "$status"
}

stop_phase5() {
  log "phase 5 complete: admin console, ROOT_PWD, network, nested systemd, and kouja installer"
  log "admin_console=${ADMIN_CONSOLE_DEV:-none} existing_session=$ADMIN_CONSOLE_EXISTING shell_started=$SHELL_STARTED pid=${ADMIN_SHELL_PID:-none} root_password=$ROOT_PASSWORD_STATUS systemd_host_pid=$SYSTEMD_HOST_PID"
  if [[ "$PREFLIGHT_WARNINGS" -gt 0 ]]; then
    warn "$PREFLIGHT_WARNINGS later-phase issue(s) were reported"
  fi

  if [[ "${KOUJA_INIT_TEST_EXIT:-0}" == "1" ]]; then
    log "KOUJA_INIT_TEST_EXIT=1; returning without holding PID 1"
    return 0
  fi
  if [[ "$PID1" -ne 1 ]]; then
    log "not PID 1; leaving nested systemd running and returning"
    return 0
  fi

  supervise_systemd_shutdown
}


main() {
  mkdir -p "$(dirname -- "$LOGFILE")" 2>/dev/null || true
  preflight_basic
  log "starting; pid=$$ PID1=$PID1 log=$LOGFILE"
  parse_admin_console || true
  detect_active_consoles
  start_admin_console || true
  configure_root_password
  preflight_full
  configure_network
  start_systemd
  wait_for_systemd
  run_installer
  stop_phase5
}

main "$@"
