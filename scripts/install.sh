#!/bin/bash
# scripts/install.sh — Unified bhatti installer.
#
# Detects platform and existing installation to do the right thing:
#   Linux / macOS (fresh)  → prompt: CLI or self-hosted server
#   CLI install            → update the CLI binary
#   server install         → update all server components; the release is
#                            downloaded and verified before the daemon is stopped
# Both Linux (KVM) and macOS (Apple Silicon/HVF) can run the full self-hosted
# stack; the only per-OS differences are the hypervisor preflight and the
# service manager (systemd on Linux, launchd on macOS).
#
# Usage:
#   curl -fsSL bhatti.sh/install | bash              # CLI or prompted
#   curl -fsSL bhatti.sh/install | sudo bash          # server (prompted for tier)
#
# Environment variables (for CI / non-interactive use):
#   BHATTI_MODE=cli|server     — skip install type prompt
#   BHATTI_TIER=minimal|browser|docker|computer — default tier for a fresh server
#   BHATTI_TIERS=all|tier1,tier2,...  — install additional tiers (server only)
#   BHATTI_VERSION=v2.x.y      — install/update to this exact tag instead of
#                                latest. Useful for validating an `-rc` prerelease
#                                before promoting it (the `releases/latest` API call
#                                that the script normally uses skips prereleases).
#                                The tag must exist as a public release/prerelease;
#                                draft releases require auth and are not reachable
#                                via the plain HTTPS asset URLs this script uses.
#   BHATTI_ALLOW_MAJOR_CUTOVER=1 — allow installing v2 over a v1 (Firecracker)
#                                server. v2 is a different VMM (krucible), so this
#                                is a fresh install, NOT an in-place upgrade: v1
#                                data/snapshots are not migrated. Refused by default.
#
# Platforms: Linux (KVM) and macOS (Apple Silicon, HVF) both install either the
# CLI or a full self-hosted server from one self-contained bundle (bhatti-vmm +
# bhatti-netd + libkrun + lean kernel). To use v1 (Firecracker), see the pinned
# install line at https://bhatti.sh/v1/docs/quickstart/.

# Skip script-mode hardening (set -e, traps) when sourced by the bats
# test suite — those flags clobber bats' own ERR trap and result
# tracking, causing failed assertions to be reported as "missing" tests
# instead of "not ok". When BHATTI_TEST=1, this file is purely a
# function library; the smoke test runs the script as a real process,
# where these protections DO apply.
if [ "${BHATTI_TEST:-}" != "1" ]; then
    set -euo pipefail
fi

GITHUB_REPO="sahil-shubham/bhatti"
DATA_DIR="/var/lib/bhatti"
CONFIG_DIR="/etc/bhatti"  # tests may point this at a temporary directory after sourcing
SYSTEMD_UNIT="/etc/systemd/system/bhatti.service"  # likewise
# Order matters: drives the order in user-facing hints ("outdated on disk:
# computer, browser" follows ALL_KNOWN_TIERS order, not insertion order).
ALL_KNOWN_TIERS="minimal browser docker computer"

# Network resilience for release/API downloads. A blackholed address family
# (observed: IPv4 to GitHub's asset CDN hangs ~75s on the OS SYN timeout while
# IPv6 is fine) otherwise stalls every fetch. --connect-timeout bounds each
# attempt so curl falls back to the working family fast; --retry rides out blips.
CURL_NET_OPTS=(--connect-timeout 15 --retry 3 --retry-delay 2 --retry-connrefused)

# ── Test overrides ──────────────────────────────────
# Set by scripts/install_smoke.bats to point the installer at a local
# fake-release tree instead of GitHub. Not user-facing; intentionally
# undocumented in --help. The smoke test is the keystone of "if CI
# passes, install actually works" — these are how it does its job.
#   BHATTI_TEST_VERSION       — skip the GitHub API call, use this version
#   BHATTI_TEST_RELEASE_URL   — base URL for asset downloads (file:// or http://)
#   BHATTI_TEST_BIN_DEST      — override /usr/local/bin/bhatti install path

# ── Formatting ────────────────────────────────────────

# ANSI-C quoting ($'\033...') so $RED is a real ESC byte sequence,
# letting us pass it through %s in printf instead of embedding it in
# format strings (which trips SC2059 and is genuinely unsafe if a value
# ever contains a percent sign).
BOLD=$'\033[1m'
DIM=$'\033[2m'
GREEN=$'\033[32m'
RED=$'\033[31m'
RESET=$'\033[0m'

info()    { [ "${QUIET:-}" = "1" ] && return; printf '  %s%s%s\n' "$DIM" "$*" "$RESET"; }
heading() { [ "${QUIET:-}" = "1" ] && return; printf '\n%s==> %s%s\n' "$BOLD" "$*" "$RESET"; }
success() { [ "${QUIET:-}" = "1" ] && return; printf '  %s✓%s %s\n' "$GREEN" "$RESET" "$*"; }

# ── Timing ────────────────────────────────────────────

_step_start=0
_total_start=0
step_start() { _step_start=$SECONDS; }
step_elapsed() {
    local dt=$(( SECONDS - _step_start ))
    if [ "$dt" -eq 0 ]; then echo "<1s"; else echo "${dt}s"; fi
}

# ── Spinner ───────────────────────────────────────────
# Animate a spinner + elapsed time while a command runs, so long silent steps
# (decompress, download) show progress. Falls back to a plain run with no
# animation when stderr isn't a TTY (CI, piped logs) or QUIET=1. Returns the
# command's own exit status so callers' error handling is unchanged.
spin()      { local l="$1"; shift; [ "${1:-}" = "--" ] && shift; _spin_run "$l" "" "$@"; }
spin_file() { local l="$1" f="$2"; shift 2; [ "${1:-}" = "--" ] && shift; _spin_run "$l" "$f" "$@"; }
_spin_run() {
    local label="$1" file="$2"; shift 2
    # Pick where to draw the spinner. /dev/tty *existing* isn't enough — it can
    # exist but be unopenable (no controlling terminal: CI, cron, some pipes),
    # where writing spews "Device not configured". Probe by actually opening it.
    local tty=""
    if [ "${QUIET:-}" != "1" ]; then
        if { true > /dev/tty; } 2>/dev/null; then tty=/dev/tty
        elif [ -t 2 ]; then tty=/dev/stderr; fi
    fi
    if [ -z "$tty" ]; then "$@"; return $?; fi
    local start=$SECONDS frames=$'|/-\\' n=0 rc=0 sz
    "$@" &
    local pid=$!
    while kill -0 "$pid" 2>/dev/null; do
        if [ -n "$file" ] && [ -f "$file" ]; then
            sz=" ($(du -h "$file" 2>/dev/null | cut -f1), $(( SECONDS - start ))s)"
        else
            sz=" ($(( SECONDS - start ))s)"
        fi
        printf '\r  %s%s%s %s%s ' "$BOLD" "${frames:$((n % 4)):1}" "$RESET" "$label" "$sz" > "$tty"
        n=$((n + 1)); sleep 0.2
    done
    wait "$pid" || rc=$?
    printf '\r\033[K' > "$tty"
    return "$rc"
}

die() {
    printf '\n%serror: %s%s\n' "$RED" "$1" "$RESET" >&2
    shift
    for line in "$@"; do
        printf '  %s\n' "$line" >&2
    done
    exit 1
}

# ── Error trap ────────────────────────────────────────
# Safety net: if any command fails unexpectedly (set -e), we
# print exactly what failed instead of exiting silently.
# Every KNOWN failure path uses die() with a descriptive message.
# This trap catches everything else — the "should never happen" cases.

_err_trap() {
    local exit_code=$?
    printf '\n%sinstall failed unexpectedly%s\n' "$RED" "$RESET" >&2
    printf '  line %d: %s\n' "$1" "$BASH_COMMAND" >&2
    printf '  exit code: %d\n' "$exit_code" >&2
    printf '\n  Please report this at:\n' >&2
    printf '  https://github.com/%s/issues\n\n' "$GITHUB_REPO" >&2
}
# Clean up temp files on any exit (including staged downloads)
_cleanup() {
    rm -f /tmp/bhatti.tmp
    rm -f "${BHATTI_STAGE_FILE:-}" 2>/dev/null || true
    rm -f "$DATA_DIR"/images/*.zst.tmp 2>/dev/null || true
    rm -f "$DATA_DIR"/images/bases/.*.tmp* "$DATA_DIR"/images/.rootfs-*.link.tmp.* 2>/dev/null || true
    discard_staged_update 2>/dev/null || true
    if [ -n "${SUDO_KEEPALIVE_PID:-}" ]; then
        kill "$SUDO_KEEPALIVE_PID" 2>/dev/null || true
    fi
}

# Same reasoning as set -euo pipefail above: don't install ERR/EXIT
# traps when sourced by tests — they fight with bats' bats_error_trap
# and obscure real test failures.
if [ "${BHATTI_TEST:-}" != "1" ]; then
    trap '_err_trap $LINENO' ERR
    trap '_cleanup' EXIT
fi

# ── Privilege escalation ──────────────────────────────
#
# Earlier versions tried `sudo touch "$tmp"` followed by an unprivileged
# `curl -o "$tmp"`, which fails with EACCES because curl runs as the
# invoking user but the file is now owned by root. The fix: always stage
# downloads into a user-writable tmp dir, then `sudo install` the
# finished file into place.
#
# need_sudo MSG — ensure we have a usable sudo session.
#
# Sets SUDO="sudo" so callers can do `$SUDO mv ...`. When already root,
# sets SUDO="" so the same callsites become no-ops.
#
# Prompts for the password ONCE and starts a keepalive so we don't
# re-prompt mid-install. Reads the password from /dev/tty so it works
# under `curl ... | bash` (where stdin is the script).

SUDO=""
SUDO_PRIMED=0
need_sudo() {
    local why="${1:-perform a privileged operation}"
    if [ "$(id -u)" -eq 0 ]; then
        SUDO=""
        return 0
    fi
    command -v sudo >/dev/null 2>&1 \
        || die "sudo is required to ${why}" \
               "Either install sudo, or re-run this script as root."
    SUDO="sudo"
    [ "$SUDO_PRIMED" -eq 1 ] && return 0

    if sudo -n true 2>/dev/null; then
        SUDO_PRIMED=1
        return 0
    fi

    info "Administrator password required to ${why}."
    # Read from /dev/tty so this works under `curl … | bash`, where
    # stdin is the piped script and not a terminal.
    if [ -r /dev/tty ]; then
        # shellcheck disable=SC2024
        # SC2024: sudo doesn't read stdin for the password (it goes
        # through tcsetattr on /dev/tty directly). Keeping the redirect
        # is intentional: it forces stdin to be the controlling terminal
        # in this scope, which matters under `curl ... | bash` where
        # stdin would otherwise be the piped script.
        sudo -v < /dev/tty || die "could not obtain sudo privileges"
    else
        sudo -v || die "could not obtain sudo privileges" \
                       "Re-run with: curl -fsSL bhatti.sh/install | sudo bash"
    fi
    SUDO_PRIMED=1
    # Keepalive: refresh the sudo timestamp every 50s while the script
    # runs. Cleanup trap kills this PID on exit.
    ( while true; do sudo -n true 2>/dev/null || exit; sleep 50; done ) &
    SUDO_KEEPALIVE_PID=$!
}

# ── Platform detection ────────────────────────────────

detect_platform() {
    OS=$(uname -s | tr '[:upper:]' '[:lower:]')
    HOST_ARCH=$(uname -m)
    map_arch "$HOST_ARCH"
}

# Map a host arch (uname -m output) to (ARCH, FC_ARCH) globals.
# Extracted from detect_platform so tests can drive every case without
# spawning a process — detect_platform itself is just "call uname,
# then map_arch", which doesn't need its own test.
map_arch() {
    case "$1" in
        x86_64)        ARCH="amd64" ;;
        aarch64|arm64) ARCH="arm64" ;;
        *) die "unsupported architecture: $1" ;;
    esac
}

# ── Download helpers ──────────────────────────────────

# download URL DEST — download a file and validate it's non-empty.
# On failure, prints what went wrong with actionable context.
download() {
    local url="$1" dest="$2"
    local http_code

    # Don't use -f (fail fast) — it causes curl to exit before writing
    # the -w output, so $http_code would be empty in the error path.
    # Silence rm errors: if $dest was created by a different user
    # (legacy bug), we don't want a confusing "Permission denied"
    # piling on top of the actual download failure.
    http_code=$(curl "${CURL_NET_OPTS[@]}" -sSL -w '%{http_code}' -o "$dest" "$url") || {
        rm -f "$dest" 2>/dev/null || true
        die "download failed: $url" \
            "curl error (network issue or invalid URL)" \
            "Check your network connection and try again."
    }

    if [ "$http_code" -ge 400 ] 2>/dev/null; then
        rm -f "$dest" 2>/dev/null || true
        die "download failed: $url" \
            "HTTP status: $http_code" \
            "Check your network connection and try again."
    fi

    if [ ! -s "$dest" ]; then
        rm -f "$dest" 2>/dev/null || true
        die "download produced an empty file: $url" \
            "This usually means the release asset is missing." \
            "Check: $url"
    fi
}

# curl_to URL DEST HC_FILE — download URL to DEST, writing the HTTP status code
# to HC_FILE. Split out so the spinner can background it as a named command.
curl_to() { curl "${CURL_NET_OPTS[@]}" -sSL -w '%{http_code}' -o "$2" "$1" > "$3"; }

# download_large URL DEST — download a large file behind a spinner that reports
# elapsed time + the growing on-disk size. Reads cleaner than curl's '#' bar.
download_large() {
    local url="$1" dest="$2"
    local http_code hc_file
    hc_file=$(mktemp "${TMPDIR:-/tmp}/bhatti-hc.XXXXXX") || hc_file="${dest}.hc"

    spin_file "Downloading $(basename "$dest" .tmp)" "$dest" -- curl_to "$url" "$dest" "$hc_file" || {
        rm -f "$dest" "$hc_file" 2>/dev/null || true
        die "download failed: $url" \
            "curl error (network issue or invalid URL)" \
            "Check your network connection and try again."
    }

    http_code=$(cat "$hc_file" 2>/dev/null || echo "")
    rm -f "$hc_file" 2>/dev/null || true

    if [ -n "$http_code" ] && [ "$http_code" -ge 400 ] 2>/dev/null; then
        rm -f "$dest" 2>/dev/null || true
        die "download failed: $url" \
            "HTTP status: $http_code" \
            "Check your network connection and try again."
    fi

    if [ ! -s "$dest" ]; then
        rm -f "$dest" 2>/dev/null || true
        die "download produced an empty file: $url" \
            "This usually means the release asset is missing." \
            "Check: $url"
    fi
}

# ── Checksum verification ─────────────────────────────

CHECKSUMS=""

fetch_checksums() {
    CHECKSUMS=$(curl "${CURL_NET_OPTS[@]}" -fsSL "${RELEASE_URL}/checksums-sha256.txt" 2>/dev/null || true)
}

# Compute sha256 of a local file (empty string if file missing or no tool)
local_sha256() {
    local file="$1"
    [ -f "$file" ] || { echo ""; return 0; }
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$file" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$file" | awk '{print $1}'
    else
        echo ""
    fi
}

# Get the expected checksum for a release asset name
remote_sha256() {
    local name="$1"
    [ -n "$CHECKSUMS" ] || { echo ""; return 0; }
    echo "$CHECKSUMS" | grep "$name" | awk '{print $1}'
}

# Check if a local file matches the release checksum. Returns 0 if up to date.
is_up_to_date() {
    local file="$1" asset_name="$2"
    [ -f "$file" ] || return 1
    local expected
    expected=$(remote_sha256 "$asset_name")
    [ -n "$expected" ] || return 1  # no checksum available, assume stale
    local actual
    actual=$(local_sha256 "$file")
    [ -n "$actual" ] || return 1
    [ "$actual" = "$expected" ]
}

# Returns 0 if every listed tier's rootfs is on disk AND its stored sidecar
# checksum matches the current release. Returns 1 if any tier is missing
# or stale (or if CHECKSUMS is empty — assume stale rather than wrongly skip).
#
# Why this exists separately from is_up_to_date():
# Rootfs is the one component where the local file (.ext4) is NOT what the
# release ships (.ext4.zst). flip_staged_rootfs() stores the *compressed*
# checksum in a .sha256 sidecar once a tier is installed, and stage_rootfs()
# uses that sidecar for its own skip-if-fresh check. The do_server_update()
# outer gate must use the same predicate, otherwise it can short-circuit before
# stage_rootfs() ever gets a chance to look — which is exactly the bug
# that hid stale tier images behind `bhatti update --tiers <X>`.
all_rootfs_up_to_date() {
    local tier rootfs cks_file expected stored
    for tier in "$@"; do
        rootfs="$DATA_DIR/images/rootfs-${tier}-${ARCH}.ext4"
        cks_file="$DATA_DIR/images/.rootfs-${tier}-${ARCH}.sha256"
        [ -f "$rootfs" ] || return 1
        expected=$(remote_sha256 "rootfs-${tier}-${ARCH}.ext4.zst")
        [ -n "$expected" ] || return 1
        [ -f "$cks_file" ] || return 1
        stored=$(cat "$cks_file" 2>/dev/null || true)
        [ "$stored" = "$expected" ] || return 1
    done
    return 0
}

# Echo space-separated list of tiers whose rootfs is on disk but stale,
# excluding any tier in the args (caller passes the just-updated set).
# Used by the post-update hint so a user with a leftover stale tier
# image gets a visible nudge — the same UX gap that hid the original
# `bhatti update --tiers <X>` bug.
stale_rootfs_tiers() {
    local skip=" $* " result="" tier
    for tier in $ALL_KNOWN_TIERS; do
        case "$skip" in *" $tier "*) continue ;; esac
        [ -f "$DATA_DIR/images/rootfs-${tier}-${ARCH}.ext4" ] || continue
        all_rootfs_up_to_date "$tier" && continue
        result="${result:+$result }$tier"
    done
    echo "$result"
}

# Echo space-separated list of tiers whose rootfs is NOT on disk,
# excluding any tier in the args. Symmetric counterpart to
# stale_rootfs_tiers — together they classify every "other" tier into
# {fresh (skipped), stale-on-disk, not-installed}.
missing_rootfs_tiers() {
    local skip=" $* " result="" tier
    for tier in $ALL_KNOWN_TIERS; do
        case "$skip" in *" $tier "*) continue ;; esac
        [ -f "$DATA_DIR/images/rootfs-${tier}-${ARCH}.ext4" ] && continue
        result="${result:+$result }$tier"
    done
    echo "$result"
}

# Verify a downloaded file matches the expected checksum. Dies on mismatch.
verify_checksum() {
    local file="$1" expected_name="$2"
    local expected
    expected=$(remote_sha256 "$expected_name")
    [ -n "$expected" ] || return 0  # no checksum available, skip
    local actual
    actual=$(local_sha256 "$file")
    [ -n "$actual" ] || return 0
    [ "$actual" = "$expected" ] || die "checksum mismatch for $expected_name" \
        "expected: $expected" \
        "got:      $actual" \
        "The download may be corrupt. Try again."
}

# ── Disk space check ─────────────────────────────────

check_disk_space() {
    local required_mb="$1" path="$2"
    local available_mb
    # df -BM is Linux-only; use awk to parse portable df output
    available_mb=$(df -Pm "$path" 2>/dev/null | tail -1 | awk '{print $4}')
    if [ -n "$available_mb" ] && [ "$available_mb" -lt "$required_mb" ] 2>/dev/null; then
        die "insufficient disk space" \
            "Required: ${required_mb}MB" \
            "Available: ${available_mb}MB on $(df -P "$path" | tail -1 | awk '{print $6}')" \
            "Free up space and try again."
    fi
}

# ── Version helpers ───────────────────────────────────

resolve_latest_version() {
    # Test override: skip the GitHub API call, use whatever URL/version
    # the smoke test set up. See the BHATTI_TEST_* block at the top.
    if [ -n "${BHATTI_TEST_VERSION:-}" ]; then
        VERSION="$BHATTI_TEST_VERSION"
        RELEASE_URL="${BHATTI_TEST_RELEASE_URL:-https://github.com/${GITHUB_REPO}/releases/download/${VERSION}}"
        return 0
    fi

    # Production override: caller pinned a specific tag (e.g.
    #   sudo BHATTI_VERSION=v1.11.4-rc.1 bhatti update
    # to validate a prerelease on a single host before promoting it to
    # latest). Bypasses the `releases/latest` API call which only sees
    # non-prerelease tags. The asset URL pattern is the standard GitHub
    # release download URL; if the tag exists and is non-draft the
    # downloads will work, otherwise install_* helpers fail loudly with
    # the URL they tried.
    if [ -n "${BHATTI_VERSION:-}" ]; then
        VERSION="$BHATTI_VERSION"
        RELEASE_URL="https://github.com/${GITHUB_REPO}/releases/download/${VERSION}"
        return 0
    fi

    local response
    response=$(curl "${CURL_NET_OPTS[@]}" -fsSL "https://api.github.com/repos/${GITHUB_REPO}/releases/latest") \
        || die "could not reach GitHub API" \
               "Check your network connection." \
               "You can also download directly from:" \
               "  https://github.com/${GITHUB_REPO}/releases"

    VERSION=$(echo "$response" | grep '"tag_name"' | sed 's/.*"tag_name": "\(.*\)".*/\1/') || true
    [ -n "$VERSION" ] || die "could not determine latest release version" \
                              "GitHub API returned unexpected response." \
                              "Try again, or download manually from:" \
                              "  https://github.com/${GITHUB_REPO}/releases"

    RELEASE_URL="https://github.com/${GITHUB_REPO}/releases/download/${VERSION}"
}

# version_gt returns 0 (true) if $1 > $2 (semver, optional v prefix)
version_gt() {
    local a="${1#v}" b="${2#v}"
    local a1 a2 a3 b1 b2 b3
    IFS=. read -r a1 a2 a3 <<< "$a"
    IFS=. read -r b1 b2 b3 <<< "$b"
    a1=${a1:-0}; a2=${a2:-0}; a3=${a3:-0}
    b1=${b1:-0}; b2=${b2:-0}; b3=${b3:-0}

    # Use != guard then direct comparison to avoid set -e issues
    # with arithmetic expressions that evaluate to 0 (false).
    if (( a1 != b1 )); then (( a1 > b1 )); return; fi
    if (( a2 != b2 )); then (( a2 > b2 )); return; fi
    if (( a3 != b3 )); then (( a3 > b3 )); return; fi
    return 1
}

# major_version extracts the major version number from a semver string
major_version() {
    local v="${1#v}"
    echo "${v%%.*}"
}

# crosses_major returns 0 (true) if upgrading from $1 to $2 crosses a major version
crosses_major() {
    local from_major to_major
    from_major=$(major_version "$1")
    to_major=$(major_version "$2")
    [ "$from_major" != "$to_major" ]
}

# ── Installation detection ────────────────────────────

# Returns: none | cli | server
detect_install_type() {
    if [ -f "$CONFIG_DIR/config.yaml" ]; then
        echo "server"
    elif [ -d "$DATA_DIR" ] && [ -f "$DATA_DIR/config.yaml" ]; then
        # Pre-v1.6 installs kept config in the data dir
        echo "server"
    elif command -v bhatti >/dev/null 2>&1; then
        echo "cli"
    else
        echo "none"
    fi
}

# Detect existing rootfs tier from config.yaml, falling back to filename glob.
# Reading config.yaml is authoritative — it's what the server actually uses.
# The glob fallback handles edge cases (missing config, manual installs).
#
# Optional arg $1: explicit config path. When unset, tries the canonical
# location and the pre-v1.6 fallback in $DATA_DIR. Tests pass an explicit
# path to drive the parser without touching real system files.
# shellcheck disable=SC2120
# SC2120: "function references arguments, but none are ever passed".
# Production callers (do_server_install, do_server_update) intentionally
# call this without args to use the canonical config path; the optional
# arg is for the bats unit tests in install_test.bats. Same reason for
# the SC2119 disable on the production callers below.
detect_tier() {
    # Primary: parse firecracker_rootfs from config.yaml
    local config_file="${1:-}"
    if [ -z "$config_file" ]; then
        config_file="$CONFIG_DIR/config.yaml"
        [ -f "$config_file" ] || config_file="$DATA_DIR/config.yaml"  # pre-v1.6 fallback
    fi
    if [ -f "$config_file" ]; then
        local rootfs_path
        # v2 uses krucible_base_image; keep firecracker_rootfs for migration.
        rootfs_path=$(grep -E '^(krucible_base_image|firecracker_rootfs):' "$config_file" | head -1 | awk '{print $2}' | tr -d '"' | tr -d "'") || true
        if [ -n "$rootfs_path" ]; then
            local tier
            tier=$(basename "$rootfs_path" | sed "s/rootfs-//;s/-${ARCH}\.ext4//")
            if [ -n "$tier" ]; then
                echo "$tier"
                return 0
            fi
        fi
    fi
    # Fallback: glob (for fresh installs where config doesn't exist yet)
    # Prefer "minimal" as the safest default if multiple tiers exist.
    local found_tier=""
    for f in "$DATA_DIR/images/rootfs-"*"-${ARCH}.ext4"; do
        [ -f "$f" ] || continue
        local t
        t=$(basename "$f" | sed "s/rootfs-//;s/-${ARCH}\.ext4//")
        [ "$t" = "minimal" ] && { echo "minimal"; return 0; }
        found_tier="$t"
    done
    # No minimal found — return first available, or default
    echo "${found_tier:-minimal}"
}

# ── Version queries ───────────────────────────────────
# These functions return empty string (not error) when the
# tool isn't installed. They must always exit 0 — a missing
# binary is expected state, not an error.

# Get installed bhatti version (empty if not installed or dev build)
installed_bhatti_version() {
    command -v bhatti >/dev/null 2>&1 || { echo ""; return 0; }
    local ver
    ver=$(bhatti version 2>/dev/null | awk '/^bhatti/{print $2}') || true
    [ "$ver" = "dev" ] && { echo ""; return 0; }
    echo "$ver"
}

# is_firecracker_install returns 0 (true) if this host carries a v1 (Firecracker)
# server — the firecracker binary, or a config that predates the krucible engine.
# Used to hard-block an in-place v1→v2 crossing (a different VMM; not upgradeable).
is_firecracker_install() {
    command -v firecracker >/dev/null 2>&1 && return 0
    local cfg="$CONFIG_DIR/config.yaml"
    [ -f "$cfg" ] || cfg="$DATA_DIR/config.yaml"
    [ -f "$cfg" ] || return 1
    grep -q '^engine:[[:space:]]*krucible' "$cfg" && return 1
    grep -q '^firecracker_rootfs:' "$cfg"
}

# ── Install functions ─────────────────────────────────

# ensure_zstd installs zstd if missing (needed for the .tar.zst runtime bundle).
ensure_zstd() {
    command -v zstd >/dev/null 2>&1 && return 0
    info "Installing zstd..."
    if command -v apt-get >/dev/null 2>&1; then
        { apt-get update -qq && apt-get install -y -qq zstd >/dev/null; } || true
    elif command -v dnf >/dev/null 2>&1; then
        dnf install -y -q zstd >/dev/null || true
    elif command -v yum >/dev/null 2>&1; then
        yum install -y -q zstd >/dev/null || true
    elif command -v brew >/dev/null 2>&1; then
        brew install zstd >/dev/null 2>&1 || true
    fi
    command -v zstd >/dev/null 2>&1 \
        || die "failed to install zstd" "Install it manually and re-run."
}

# ── Staged installs ───────────────────────────────────
# An install is two halves. stage_* fetches, verifies and unpacks a release into
# hidden files beside the paths they will replace (same filesystem, so nothing is
# copied later); commit_bundle and flip_staged_rootfs then put them in place with
# rename(2). A server update runs every stage_* while the daemon is still serving:
# a failed download, checksum or unpack aborts with the daemon untouched, and it
# is stopped only for the checks and renames that follow.
#
# Renaming over a path instead of writing into it also keeps running guests
# intact: their bhatti-vmm, bhatti-netd, libkrun and base image stay mapped from
# the old inodes, which an in-place overwrite would change under them.
STAGE_DIR=""       # scratch dir holding the unpacked bundle and the staged runtime
STAGED_RUNTIME=""  # new runtime tree, inside STAGE_DIR
STAGED_CLI=""      # new CLI, hidden beside STAGED_CLI_DEST
STAGED_CLI_DEST=""
STAGED_ROOTFS=""   # newline-separated "tier<TAB>staged file<TAB>base name<TAB>release sha256"

# discard_staged_update removes whatever stage_* left behind and forgets it.
# Idempotent, and the EXIT trap runs it, so an aborted update leaves no
# multi-gigabyte temp files behind.
discard_staged_update() {
    local file
    if [ -n "${STAGED_ROOTFS:-}" ]; then
        while IFS=$'\t' read -r _ file _; do
            [ -z "$file" ] || rm -f "$file"
        done <<< "$STAGED_ROOTFS"
    fi
    [ -z "${STAGED_CLI:-}" ] || $SUDO rm -f "$STAGED_CLI" 2>/dev/null || true
    [ -z "${STAGE_DIR:-}" ] || rm -rf "$STAGE_DIR"
    STAGE_DIR="" STAGED_RUNTIME="" STAGED_CLI="" STAGED_CLI_DEST="" STAGED_ROOTFS=""
}

# stage_bundle downloads and verifies the per-platform v2 runtime bundle
# (bhatti-<ver>-<os>-<arch>.tar.zst = CLI + bhatti-vmm + bhatti-netd + libkrun +
# lean kernel), stages the CLI beside its destination and — when the first arg
# is 1 — the krucible runtime that generate_config consumes, ready to be renamed
# into $DATA_DIR/runtime. One self-contained bundle IS the v2 install; there are
# no separate vmm/libkrun/kernel assets to chase.
stage_bundle() {
    local want_runtime="${1:-0}"
    local asset="bhatti-${VERSION}-${OS}-${ARCH}.tar.zst"
    ensure_zstd

    local tmp unpack root dest_dir
    tmp=$(mktemp "${TMPDIR:-/tmp}/bhatti-bundle.XXXXXX") || die "could not create temp file"
    BHATTI_STAGE_FILE="$tmp"
    if [ "$want_runtime" = "1" ]; then
        # The runtime is renamed into $DATA_DIR/runtime, so it is unpacked there.
        mkdir -p "$DATA_DIR" || die "could not create ${DATA_DIR}"
        # An update killed outright (SIGKILL, power loss) can't clean up after
        # itself; day-old stage dirs are surely not a live update's.
        find "$DATA_DIR/" -maxdepth 1 -name '.install-stage.*' -mmin +1440 -exec rm -rf {} + 2>/dev/null || true
        STAGE_DIR=$(mktemp -d "$DATA_DIR/.install-stage.XXXXXX") \
            || die "could not create a staging directory in ${DATA_DIR}"
    else
        STAGE_DIR=$(mktemp -d "${TMPDIR:-/tmp}/bhatti-stage.XXXXXX") || die "could not create temp dir"
    fi
    unpack="$STAGE_DIR/unpack"
    mkdir "$unpack" || die "could not create ${unpack}"

    download "${RELEASE_URL}/${asset}" "$tmp"
    verify_checksum "$tmp" "$asset"
    # --no-same-owner: the tarball records the CI user's uid, and the root
    # daemon executes what is unpacked here.
    zstd -dc "$tmp" | tar --no-same-owner -xf - -C "$unpack" || die "failed to extract ${asset}"
    rm -f "$tmp"

    root=$(find "$unpack" -mindepth 1 -maxdepth 1 -type d -name 'bhatti-*' | head -1)
    if [ -z "$root" ] || [ ! -x "$root/bin/bhatti" ]; then
        die "unexpected bundle layout (no bin/bhatti in ${asset})"
    fi

    if [ "$OS" = "darwin" ]; then
        xattr -dr com.apple.quarantine "$root" 2>/dev/null || true
    fi
    "$root/bin/bhatti" version >/dev/null 2>&1 \
        || die "downloaded bhatti failed to execute (wrong platform or corrupt download)"

    # Stage the CLI in its destination directory: replacing it is then one
    # rename. BHATTI_TEST_BIN_DEST lets the smoke test redirect the install away
    # from /usr/local/bin so it doesn't clobber a developer's real bhatti.
    STAGED_CLI_DEST="${BHATTI_TEST_BIN_DEST:-/usr/local/bin/bhatti}"
    dest_dir=$(dirname "$STAGED_CLI_DEST")
    if [ ! -d "$dest_dir" ] || [ ! -w "$dest_dir" ] || { [ -e "$STAGED_CLI_DEST" ] && [ ! -w "$STAGED_CLI_DEST" ]; }; then
        need_sudo "install bhatti to ${STAGED_CLI_DEST}"
    else
        SUDO=""
    fi
    [ -d "$dest_dir" ] || $SUDO mkdir -p "$dest_dir"
    # Likewise a staged CLI that a killed update left behind.
    $SUDO find "$dest_dir/" -maxdepth 1 -name '.bhatti.new.*' -mmin +1440 -exec rm -f {} + 2>/dev/null || true
    STAGED_CLI="$dest_dir/.bhatti.new.$$"
    $SUDO install -m 0755 "$root/bin/bhatti" "$STAGED_CLI" \
        || die "failed to stage bhatti in ${dest_dir}"

    if [ "$want_runtime" = "1" ]; then
        STAGED_RUNTIME="$STAGE_DIR/runtime"
        mkdir "$STAGED_RUNTIME" || die "could not create ${STAGED_RUNTIME}"
        chmod 0755 "$STAGED_RUNTIME"
        mv "$root/bin" "$root/lib" "$root/kernel" "$STAGED_RUNTIME/" \
            || die "unexpected bundle layout (need bin/, lib/ and kernel/ in ${asset})"
        chmod +x "$STAGED_RUNTIME/bin/"* 2>/dev/null || true
        chmod -R go-w "$STAGED_RUNTIME"
    else
        rm -rf "$STAGE_DIR"
        STAGE_DIR=""
    fi
}

# replace_dir NEW DEST puts the directory NEW where DEST is, with two renames.
# The tree it displaces is parked in STAGE_DIR; discard_staged_update removes it.
replace_dir() {
    local new="$1" dest="$2" old
    old="$STAGE_DIR/replaced.$(basename "$dest")"
    if [ -e "$dest" ] || [ -L "$dest" ]; then
        mv "$dest" "$old" || die "could not move ${dest} aside"
    fi
    mv "$new" "$dest" || {
        [ ! -e "$old" ] || mv "$old" "$dest" || true
        die "could not move ${new} into place at ${dest}"
    }
}

# commit_bundle puts what stage_bundle staged in place: the runtime tree, then
# the CLI, keeping the previous CLI as ${dest}.old for manual rollback. The CLI
# goes last because it is what installed_bhatti_version reads: an interrupted
# swap still looks outdated, and the next update redoes it instead of calling
# itself done.
commit_bundle() {
    if [ -n "${STAGED_RUNTIME:-}" ]; then
        RUNTIME_DIR="$DATA_DIR/runtime"
        replace_dir "$STAGED_RUNTIME" "$RUNTIME_DIR"
        STAGED_RUNTIME=""
    fi
    if [ -n "${STAGED_CLI:-}" ]; then
        { [ -f "$STAGED_CLI_DEST" ] && $SUDO cp "$STAGED_CLI_DEST" "${STAGED_CLI_DEST}.old" 2>/dev/null; } || true
        $SUDO mv -f "$STAGED_CLI" "$STAGED_CLI_DEST" \
            || die "failed to install bhatti to ${STAGED_CLI_DEST}"
        STAGED_CLI=""
    fi
}

# install_bundle is stage + commit, for installs with no daemon to protect
# (fresh server installs, CLI-only installs).
install_bundle() {
    stage_bundle "$@"
    commit_bundle
    discard_staged_update
}

# A refused flip is safe to abort, but an update has stopped a running daemon
# by now. Refusals come before any swap, so what restarts is the old install,
# unchanged: bring it back before reporting the failed migration.
_rootfs_refuse_flip() {
    local reason="$1"
    if [ "${ROOTFS_RESTART_ON_REFUSAL:-false}" = true ]; then
        if start_service; then
            die "$reason" "The previously running bhatti service was restarted; the tier was not flipped."
        fi
        die "$reason" "The tier was not flipped. The service restart failed; check its logs and restart it manually."
    fi
    die "$reason" "The tier was not flipped."
}

# stage_rootfs TIER downloads, verifies and decompresses the tier's image into a
# hidden file under images/bases/ and queues it for flip_staged_rootfs. Nothing a
# running daemon or sandbox looks at changes: GC and base lookup skip dotfiles.
stage_rootfs() {
    local tier="$1"
    local asset="rootfs-${tier}-${ARCH}.ext4.zst"
    local images_dir="$DATA_DIR/images"
    local rootfs_path="$images_dir/rootfs-${tier}-${ARCH}.ext4"
    local checksum_file="$images_dir/.rootfs-${tier}-${ARCH}.sha256"

    # Skip if local rootfs matches the release checksum.
    # We store the compressed (.zst) checksum after install because the
    # release checksum is for the compressed file, not the decompressed one.
    local expected
    expected=$(remote_sha256 "$asset")
    if [ -n "$expected" ] && [ -f "$rootfs_path" ] && [ -f "$checksum_file" ]; then
        local stored
        stored=$(cat "$checksum_file" 2>/dev/null || true)
        if [ "$stored" = "$expected" ]; then
            success "rootfs ${tier} (up to date)"
            return 0
        fi
    fi

    step_start
    heading "Downloading ${tier} rootfs"

    # Disk space check: need room for compressed + decompressed
    case "$tier" in
        minimal)  check_disk_space 400 "$DATA_DIR" ;;
        browser)  check_disk_space 1000 "$DATA_DIR" ;;
        docker)   check_disk_space 900 "$DATA_DIR" ;;
        computer) check_disk_space 2500 "$DATA_DIR" ;;
    esac

    # Install zstd if needed. Each branch is a best-effort install — if
    # any step fails, we tolerate it and re-check `command -v zstd` below
    # to die with a clear message. The `{ ...; } || true` brace grouping
    # is the unambiguous form of "the whole compound was best-effort";
    # `A && B || true` would silently let A's failure look like a
    # success-path skip of B (SC2015).
    if ! command -v zstd >/dev/null 2>&1; then
        info "Installing zstd..."
        if command -v apt-get >/dev/null 2>&1; then
            { apt-get update -qq && apt-get install -y -qq zstd >/dev/null; } || true
        elif command -v dnf >/dev/null 2>&1; then
            dnf install -y -q zstd >/dev/null || true
        elif command -v yum >/dev/null 2>&1; then
            yum install -y -q zstd >/dev/null || true
        fi
        command -v zstd >/dev/null 2>&1 \
            || die "failed to install zstd" \
                   "Try installing it manually and re-run:" \
                   "  sudo apt-get install zstd   # Debian/Ubuntu" \
                   "  sudo dnf install zstd       # Fedora/RHEL" \
                   "  sudo yum install zstd       # CentOS"
    fi

    # Never decompress through a tier symlink: it could target a backing file
    # still in use by an older sandbox. The dotfile stays invisible to GC.
    local bases_dir="$images_dir/bases" zst_tmp="${rootfs_path}.zst.tmp"
    local base_tmp base_sha base_name base_path
    mkdir -p "$bases_dir"
    download_large "${RELEASE_URL}/${asset}" "$zst_tmp"
    verify_checksum "$zst_tmp" "$asset"

    base_tmp=$(mktemp "$bases_dir/.rootfs-${tier}-${ARCH}.ext4.tmp.XXXXXX") \
        || die "could not create rootfs staging file in ${bases_dir}"
    spin "Decompressing ${tier} rootfs" -- zstd -d -q -f -o "$base_tmp" "$zst_tmp"
    rm -f "$zst_tmp"

    [ -s "$base_tmp" ] \
        || die "rootfs decompression produced an empty file" \
               "This may indicate insufficient disk space." \
               "Available space: $(df -h "$DATA_DIR" 2>/dev/null | tail -1 | awk '{print $4}')"
    # mktemp creates 0600; the sandbox VMM must be able to open the base.
    chmod 0644 "$base_tmp"
    base_sha=$(local_sha256 "$base_tmp")
    [[ "$base_sha" =~ ^[0-9a-f]{64}$ ]] || die "could not hash decompressed rootfs"
    base_name="rootfs-${tier}-${ARCH}-${base_sha:0:16}.ext4"
    base_path="$bases_dir/$base_name"
    # An identical base already there is reused as is when flipping; anything
    # else under that name is not ours to replace.
    if [ ! -f "$base_path" ] && { [ -e "$base_path" ] || [ -L "$base_path" ]; }; then
        die "refusing non-regular base image at ${base_path}"
    fi

    if [ -n "$STAGED_ROOTFS" ]; then
        STAGED_ROOTFS="${STAGED_ROOTFS}"$'\n'
    fi
    STAGED_ROOTFS="${STAGED_ROOTFS}${tier}"$'\t'"${base_tmp}"$'\t'"${base_name}"$'\t'"${expected}"
    success "rootfs ${tier} ($(du -h "$base_tmp" | cut -f1), $(step_elapsed))"
}

# preflight_rootfs_flip [BHATTI] decides whether the staged tiers may go live.
# It is where an update can still refuse, so it runs before anything is
# replaced. BHATTI is the CLI that migrates: an update passes the new one it has
# staged (the installed one may predate `admin migrate-images`); the default is
# the installed CLI.
preflight_rootfs_flip() {
    [ -n "${STAGED_ROOTFS:-}" ] || return 0
    local bhatti_bin="${1:-${BHATTI_TEST_BIN_DEST:-/usr/local/bin/bhatti}}"
    local tier rootfs_path

    # The CLI must rewrite any overlays that still name the tier path before
    # that path is unlinked. A failed migration must never flip it.
    "$bhatti_bin" admin migrate-images --data-dir "$DATA_DIR" \
        || _rootfs_refuse_flip "cannot migrate existing rootfs images; inspect the errors above"
    while IFS=$'\t' read -r tier _; do
        rootfs_path="$DATA_DIR/images/rootfs-${tier}-${ARCH}.ext4"
        if [ -e "$rootfs_path" ] && [ ! -L "$rootfs_path" ]; then
            _rootfs_refuse_flip "refusing to replace non-symlink tier image at ${rootfs_path}"
        fi
    done <<< "$STAGED_ROOTFS"
}

# flip_staged_rootfs publishes each staged image as a content-named base and
# re-points the tier name at it with one rename: the moment new sandboxes start
# getting the new image. Run it after preflight_rootfs_flip.
flip_staged_rootfs() {
    [ -n "${STAGED_ROOTFS:-}" ] || return 0
    local images_dir="$DATA_DIR/images"
    local tier file base_name expected rootfs_path base_path link_tmp
    while IFS=$'\t' read -r tier file base_name expected; do
        rootfs_path="$images_dir/rootfs-${tier}-${ARCH}.ext4"
        base_path="$images_dir/bases/$base_name"
        if [ ! -f "$base_path" ]; then
            # -n also protects an existing base if another installer wins the race.
            mv -n "$file" "$base_path" || die "could not publish rootfs base ${base_path}"
        fi
        rm -f "$file"

        link_tmp="$images_dir/.rootfs-${tier}-${ARCH}.link.tmp.$$"
        ln -s "bases/$base_name" "$link_tmp" || die "could not stage rootfs tier symlink"
        # GNU -T prevents following a symlink-to-directory; BSD -h does the same.
        if [ "$(uname -s)" = Darwin ]; then
            mv -fh "$link_tmp" "$rootfs_path" || die "could not flip rootfs tier symlink"
        else
            mv -fT "$link_tmp" "$rootfs_path" || die "could not flip rootfs tier symlink"
        fi

        # Keep the compressed release checksum for the existing skip predicate.
        if [ -n "$expected" ]; then
            echo "$expected" > "$images_dir/.rootfs-${tier}-${ARCH}.sha256"
        fi
    done <<< "$STAGED_ROOTFS"
    STAGED_ROOTFS=""
}

# install_rootfs is stage + preflight + flip for one tier, for installs with no
# daemon to protect.
install_rootfs() {
    stage_rootfs "$1"
    preflight_rootfs_flip
    flip_staged_rootfs
}

# Keep the control socket group separate from the Unix accounts created by
# `bhatti user create`. Membership permits connecting to the socket; every API
# request still needs its own bearer token.
linux_api_group_gid() {
    if command -v getent >/dev/null 2>&1; then
        getent group bhatti 2>/dev/null | cut -d: -f3 || true
    elif [ -r /etc/group ]; then
        awk -F: '$1 == "bhatti" {print $3; exit}' /etc/group
    fi
}

ensure_api_group() {
    case "$OS" in
        linux)
            API_GROUP_GID=$(linux_api_group_gid)
            if [ -z "$API_GROUP_GID" ]; then
                groupadd --system bhatti || die "could not create bhatti API group"
                API_GROUP_GID=$(linux_api_group_gid)
            fi
            ;;
        darwin)
            if ! dscl . -read /Groups/bhatti PrimaryGroupID >/dev/null 2>&1; then
                dseditgroup -o create bhatti || die "could not create bhatti API group"
            fi
            API_GROUP_GID=$(dscl . -read /Groups/bhatti PrimaryGroupID | awk '{print $NF}')
            ;;
        *) die "unsupported OS for API group: $OS" ;;
    esac
    case "$API_GROUP_GID" in
        ''|*[!0-9]*) die "could not resolve numeric gid of bhatti API group" ;;
    esac
    [ "$API_GROUP_GID" -gt 0 ] || die "bhatti API group cannot use root gid"

    API_GROUP_USER_ADDED=false
    if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != "root" ]; then
        if ! id -nG "$SUDO_USER" | tr ' ' '\n' | grep -qx bhatti; then
            if [ "$OS" = "darwin" ]; then
                dseditgroup -o edit -a "$SUDO_USER" -t user bhatti \
                    || die "could not add $SUDO_USER to bhatti API group"
            else
                usermod -aG bhatti "$SUDO_USER" \
                    || die "could not add $SUDO_USER to bhatti API group"
            fi
            API_GROUP_USER_ADDED=true
            if [ "$OS" = "darwin" ]; then
                info "$SUDO_USER added to bhatti group; new processes can use the socket without sudo immediately."
            else
                info "$SUDO_USER added to bhatti group; log out and back in (or use newgrp bhatti) before using the socket without sudo."
            fi
        fi
    fi
}

# server_listen prints the server config's TCP listen address, normalised;
# empty when the API is socket-only.
server_listen() {
    local cfg="$CONFIG_DIR/config.yaml" listen
    [ -f "$cfg" ] || cfg="$DATA_DIR/config.yaml" # pre-v1.6 location
    [ -f "$cfg" ] || return 0
    listen=$(sed -nE 's/^[[:space:]]*listen[[:space:]]*:[[:space:]]*([^#]*).*/\1/p' "$cfg" \
        | head -1 | tr -d "\"'[:space:]" | tr '[:upper:]' '[:lower:]') || true
    case "$listen" in '~'|null) listen="" ;; esac
    printf '%s' "$listen"
}

# Updates preserve all operator settings, including a legacy TCP listener.
# Add only the missing group gid; never silently disable an existing listen.
update_api_security() {
    local cfg="$CONFIG_DIR/config.yaml"
    [ -f "$cfg" ] || cfg="$DATA_DIR/config.yaml" # pre-v1.6 location
    [ -f "$cfg" ] || return 0

    if ! grep -qE '^[[:space:]]*api_socket_gid[[:space:]]*:' "$cfg"; then
        if [ -s "$cfg" ] && [ -n "$(tail -c 1 "$cfg")" ]; then
            printf '\n' >> "$cfg"
        fi
        printf 'api_socket_gid: %s\n' "$API_GROUP_GID" >> "$cfg"
    fi

    local listen
    listen=$(server_listen)
    if [ -n "$listen" ]; then
        case "$listen" in
            localhost:*|'[::1]:'*|::1:*) return 0 ;;
        esac
        if [[ "$listen" =~ ^127\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}:[0-9]+$ ]]; then
            return 0
        fi
        printf '  %s⚠  Existing listen: %s exposes a plaintext API; configuration left unchanged.%s\n' \
            "$RED" "$listen" "$RESET" >&2
        printf '     Remove listen for socket-only access, or configure a TLS domain for remote access.\n' >&2
        printf '     Remove api_url: http://localhost:8080 from ~/.bhatti/config.yaml on other local accounts to use the socket.\n' >&2
    fi
}

# Prior installers pinned CLI credentials to localhost:8080. Drop only that
# legacy endpoint so the CLI selects the server's socket; leave remote URLs,
# the bearer token, and all other settings untouched.
remove_legacy_cli_url() {
    local cfg="$1" tmp
    [ -f "$cfg" ] && [ ! -L "$cfg" ] || return 0
    grep -qxF 'api_url: http://localhost:8080' "$cfg" || return 0
    tmp=$(mktemp "${cfg}.tmp.XXXXXX") || die "could not stage CLI config migration"
    if ! awk '$0 != "api_url: http://localhost:8080"' "$cfg" > "$tmp"; then
        rm -f "$tmp"
        die "could not read CLI config for socket migration: $cfg"
    fi
    if ! cat "$tmp" > "$cfg"; then
        rm -f "$tmp"
        die "could not update CLI config for socket migration: $cfg"
    fi
    rm -f "$tmp"
    info "Removed stale localhost API URL from $cfg"
}

migrate_local_cli_configs() {
    local root_home user_home
    root_home=$(eval echo ~root 2>/dev/null) || root_home=""
    if [ -n "$root_home" ]; then
        remove_legacy_cli_url "$root_home/.bhatti/config.yaml"
    fi
    # On Linux the invoking user only reaches the socket after logging in again
    # with the new group. Keep a working localhost URL while TCP is enabled;
    # without a listener it was already unusable.
    if [ -n "$(server_listen)" ]; then
        return 0
    fi
    if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != "root" ]; then
        user_home=$(getent passwd "$SUDO_USER" 2>/dev/null | cut -d: -f6) || true
        if [ -z "$user_home" ]; then
            user_home=$(eval echo "~$SUDO_USER" 2>/dev/null) || true
        fi
        if [ -n "$user_home" ]; then
            remove_legacy_cli_url "$user_home/.bhatti/config.yaml"
        fi
    fi
}

# An existing data directory may be deliberately private (0700). Never relax
# it on an update: it also contains the database, age.key, and sandbox data.
warn_if_socket_dir_private() {
    local mode owner_gid group_digit other_digit
    if [ "$OS" = "darwin" ]; then
        read -r mode owner_gid < <(stat -f '%Lp %g' "$DATA_DIR")
    else
        read -r mode owner_gid < <(stat -c '%a %g' "$DATA_DIR")
    fi
    group_digit="${mode: -2:1}"
    other_digit="${mode: -1}"
    if (( (other_digit & 1) == 0 && (owner_gid != API_GROUP_GID || (group_digit & 1) == 0) )); then
        printf '  %s⚠  %s is not traversable by the bhatti group; socket access may require sudo.%s\n' \
            "$RED" "$DATA_DIR" "$RESET" >&2
        printf '     Review directory/file permissions before granting group traversal (secrets live here).\n' >&2
    fi
}

generate_config() {
    local tier="$1"
    local rt="${RUNTIME_DIR:-$DATA_DIR/runtime}"
    # The lean kernel shipped in the bundle (Image-lean-* on arm64, vmlinux-lean-*
    # on x86_64). block-root + external lean kernel is the v2 boot path.
    local kernel
    kernel=$(find "$rt/kernel" -maxdepth 1 -type f \( -name 'Image-lean-*' -o -name 'vmlinux-lean-*' \) 2>/dev/null | head -1)
    mkdir -p "$CONFIG_DIR"
    cat > "$CONFIG_DIR/config.yaml" << EOF
engine: krucible
data_dir: ${DATA_DIR}
api_socket: ${DATA_DIR}/api.sock
api_socket_gid: ${API_GROUP_GID}
# Live --mount is disabled unless mount_roots names absolute, existing directories.
# Roots and selected sources cannot be / or overlap data_dir (including age.key)
# or the directory containing this config. Symlinks are resolved before checking.
# mount_roots: [/srv/bhatti-shared]
# Guests use a per-owner bhatti-netd gateway. Same-owner sibling traffic is
# denied by default and requires an explicit network-policy opt-in.
krucible_vmm: ${rt}/bin/bhatti-vmm
krucible_netd: ${rt}/bin/bhatti-netd
krucible_libdir: ${rt}/lib
krucible_kernel_image: ${kernel}
krucible_base_image: ${DATA_DIR}/images/rootfs-${tier}-${ARCH}.ext4
EOF

    # Clean up pre-v1.6 config location
    if [ -f "$DATA_DIR/config.yaml" ]; then
        rm -f "$DATA_DIR/config.yaml"
        info "Migrated config to $CONFIG_DIR/config.yaml"
    fi
}

create_admin_user() {
    heading "Creating admin user"
    step_start
    ADMIN_KEY=$(bhatti user create --name admin --max-sandboxes 50 2>&1 \
        | grep "API key:" | awk '{print $NF}') || true

    if [ -n "${ADMIN_KEY:-}" ]; then
        # Write CLI config for the user who ran sudo
        if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != "root" ]; then
            local user_home user_group
            user_home=$(getent passwd "$SUDO_USER" 2>/dev/null | cut -d: -f6) || true
            user_group=$(id -gn "$SUDO_USER" 2>/dev/null) || user_group="$SUDO_USER"
            # Fallback for systems without getent (some minimal images).
            # `if`-form, not `&& ... || true`, to keep the failure semantics
            # explicit (SC2015): we want "set user_home from eval, ignore
            # eval errors", not "if test passes and assignment fails, run true".
            if [ -z "$user_home" ]; then
                user_home=$(eval echo "~$SUDO_USER" 2>/dev/null) || true
            fi

            if [ -n "$user_home" ] && [ -d "$user_home" ]; then
                mkdir -p "$user_home/.bhatti"
                # Set mode before writing the token; chmod afterward would
                # briefly expose a newly created file under a 022 umask.
                install -m 0600 /dev/null "$user_home/.bhatti/config.yaml"
                cat > "$user_home/.bhatti/config.yaml" << EOF
auth_token: ${ADMIN_KEY}
EOF
                chown -R "$SUDO_USER:$user_group" "$user_home/.bhatti"
            fi
        fi

        # Root's own CLI config so `sudo bhatti` works. Root's home differs by OS
        # (/var/root on macOS, /root on Linux) and macOS has a read-only /, so we
        # never hardcode /root. Best-effort — must not abort an otherwise-good install.
        local root_home
        root_home=$(eval echo ~root 2>/dev/null) || root_home=""
        if [ -n "$root_home" ] && [ -d "$root_home" ] && mkdir -p "$root_home/.bhatti" 2>/dev/null; then
            install -m 0600 /dev/null "$root_home/.bhatti/config.yaml"
            cat > "$root_home/.bhatti/config.yaml" << EOF
auth_token: ${ADMIN_KEY}
EOF
        fi
        success "Admin user created ($(step_elapsed))"
    else
        info "Admin user may already exist, skipping"
    fi
}

write_systemd_unit() {
    cat > "$DATA_DIR/bhatti.service" << 'UNIT'
[Unit]
Description=Bhatti Sandbox Infrastructure
After=network.target

[Service]
Type=simple
ExecStart=/usr/local/bin/bhatti serve
WorkingDirectory=/var/lib/bhatti
Environment=HOME=/root
Restart=always
RestartSec=5
# Stopping or restarting the daemon signals bhatti alone: each sandbox's
# bhatti-vmm and each owner's bhatti-netd outlive it, and the next daemon
# adopts them, so a restart never reboots a guest. Don't change this.
KillMode=process
TimeoutStopSec=120
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
UNIT
}

# write_launchd_daemon — the macOS equivalent of the systemd unit. A LaunchDaemon
# that runs `bhatti serve`. HVF works for the daemon; the notarized bhatti-vmm
# carries the com.apple.security.hypervisor entitlement. Logs to the data dir.
write_launchd_daemon() {
    local plist=/Library/LaunchDaemons/sh.bhatti.plist
    cat > "$plist" << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>sh.bhatti</string>
    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/bhatti</string>
        <string>serve</string>
    </array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>WorkingDirectory</key><string>${DATA_DIR}</string>
    <key>StandardOutPath</key><string>${DATA_DIR}/bhatti.log</string>
    <key>StandardErrorPath</key><string>${DATA_DIR}/bhatti.log</string>
</dict>
</plist>
EOF
    chmod 644 "$plist"
}

# start_service — (re)start the daemon after install/update and confirm health.
# OS-aware: systemd on Linux, launchd on macOS. Best-effort; a failure prints
# where to look rather than aborting a finished install.
start_service() {
    local plist=/Library/LaunchDaemons/sh.bhatti.plist
    if [ "$OS" = "darwin" ]; then
        launchctl bootout system "$plist" 2>/dev/null || true
        launchctl bootstrap system "$plist" 2>/dev/null \
            || launchctl load "$plist" 2>/dev/null || true
    elif command -v systemctl >/dev/null 2>&1; then
        systemctl enable --now bhatti 2>/dev/null || return 1
    else
        return 1
    fi
    local healthy=false
    for _ in 1 2 3 4 5; do
        if curl --unix-socket "$DATA_DIR/api.sock" -sf http://localhost/health >/dev/null 2>&1; then healthy=true; break; fi
        sleep 1
    done
    [ "$healthy" = true ]
}

# service_is_running — the daemon is up under launchd/systemd. OS-aware.
service_is_running() {
    if [ "$OS" = "darwin" ]; then
        launchctl print system/sh.bhatti >/dev/null 2>&1
    else
        command -v systemctl >/dev/null 2>&1 && systemctl is-active bhatti >/dev/null 2>&1
    fi
}

# stop_service — stop the daemon. Sandboxes keep running: their helpers are
# detached from it (see KillMode=process in the unit). OS-aware.
stop_service() {
    if [ "$OS" = "darwin" ]; then
        launchctl bootout system /Library/LaunchDaemons/sh.bhatti.plist 2>/dev/null || true
    else
        systemctl stop bhatti
    fi
}

# Include the default tier even when the requested list omits it.
resolve_install_tiers() {
    local default_tier="$1" requested="${BHATTI_TIERS:-}" tiers="" tier
    if [ "$requested" = "all" ]; then
        echo "$ALL_KNOWN_TIERS"
        return
    fi
    # shellcheck disable=SC2086
    for tier in ${requested//,/ }; do
        case " $tiers " in *" $tier "*) continue ;; esac
        tiers="${tiers:+$tiers }$tier"
    done
    case " $tiers " in
        *" $default_tier "*) echo "$tiers" ;;
        *) echo "$default_tier${tiers:+ $tiers}" ;;
    esac
}

# prompt_and_install_server — shared by the Linux and macOS fresh-install flows:
# prompt for the default tier only if no tier options were supplied.
prompt_and_install_server() {
    local tier="${BHATTI_TIER:-}"
    if [ -n "${BHATTI_TIERS:-}" ]; then
        tier="${tier:-minimal}"
    fi
    if [ -z "$tier" ]; then
        echo ""
        echo "  Rootfs tier:"
        echo "    1) minimal  — bare Ubuntu (~200MB)"
        echo "    2) browser  — + Chromium/Playwright (~600MB)"
        echo "    3) docker   — + Docker Engine (~550MB)"
        echo "    4) computer — + Full desktop with KasmVNC (~1.5GB)"
        echo "    5) all      — install all tiers (~2.8GB)"
        echo ""
        printf "  Choice [1]: "
        read -r tier_choice < /dev/tty 2>/dev/null || tier_choice="1"
        case "${tier_choice:-1}" in
            2) tier="browser" ;;
            3) tier="docker" ;;
            4) tier="computer" ;;
            5) tier="all" ;;
            *) tier="minimal" ;;
        esac
    fi
    if [ "$tier" = "all" ]; then
        BHATTI_TIERS=all do_server_install "minimal"
    else
        do_server_install "$tier"
    fi
}

# ── Top-level flows ────────────────────────────────────

do_cli_install() {
    local current
    current=$(installed_bhatti_version)

    if [ -n "$current" ] && [ "v${current#v}" = "${VERSION}" ]; then
        success "bhatti ${VERSION} is already installed"
        return 0
    fi

    if [ -n "$current" ]; then
        # Guard against major version crossings for CLI updates too
        if crosses_major "$current" "$VERSION"; then
            echo ""
            printf '  %s⚠  Major version upgrade: %s → %s%s\n' "$RED" "$current" "$VERSION" "$RESET"
            echo "  Review release notes: https://github.com/${GITHUB_REPO}/releases/tag/${VERSION}"
            echo ""
            if [ "${BHATTI_FORCE:-}" != "1" ]; then
                printf "  Continue? [y/N]: "
                read -r confirm < /dev/tty 2>/dev/null || confirm="n"
                case "$confirm" in
                    y|Y|yes|YES) ;;
                    *) echo "  Aborted."; exit 0 ;;
                esac
            fi
        fi
        heading "Updating bhatti ${current} → ${VERSION}"
    else
        heading "Installing bhatti ${VERSION} (${OS}/${ARCH})"
    fi

    install_bundle    # v2 self-contained bundle; CLI only for a client install

    echo ""
    success "bhatti ${VERSION} → /usr/local/bin/bhatti"
    if [ -z "$current" ]; then
        echo ""
        echo "  Quick start:"
        echo "    bhatti setup     # configure API endpoint + key"
        # Shell completions hint
        local shell_name
        shell_name=$(basename "${SHELL:-}" 2>/dev/null || true)
        case "$shell_name" in
            zsh)  echo ""
                  echo "  Shell completions:"
                  echo "    echo 'source <(bhatti completion zsh)' >> ~/.zshrc" ;;
            bash) echo ""
                  echo "  Shell completions:"
                  echo "    echo 'source <(bhatti completion bash)' >> ~/.bashrc" ;;
            fish) echo ""
                  echo "  Shell completions:"
                  echo "    bhatti completion fish > ~/.config/fish/completions/bhatti.fish" ;;
        esac
    fi
}

do_server_install() {
    local tier="${1:-minimal}"
    local tiers_to_install t
    tiers_to_install=$(resolve_install_tiers "$tier")

    [ "$(id -u)" -eq 0 ] || die "server installation requires root" \
                                "Re-run with:" \
                                "  sudo bhatti update" \
                                "  curl -fsSL bhatti.sh/install | sudo bash"

    # Preflight — hypervisor per OS. Linux: KVM (/dev/kvm). macOS: HVF on Apple
    # Silicon (no /dev/kvm; the notarized bhatti-vmm carries the hypervisor
    # entitlement, so it runs without any extra device).
    if [ "$OS" = "darwin" ]; then
        [ "$ARCH" = "arm64" ] || die "self-hosting on macOS requires Apple Silicon (arm64)" \
                                     "Intel Macs are not supported for the v2 runtime."
    else
        if [ ! -e /dev/kvm ]; then
            modprobe kvm 2>/dev/null || true
        fi
        [ -e /dev/kvm ] || die "/dev/kvm not available — KVM is required" \
                               "Enable virtualization in your BIOS/hypervisor settings," \
                               "or use a VM with nested virtualization enabled."
    fi
    command -v curl >/dev/null 2>&1 || die "curl is required"

    heading "Installing bhatti ${VERSION} (server, ${tier} tier) on $(hostname) (${HOST_ARCH})"

    # Only establish the standard traversable mode on a newly created data
    # directory. Never loosen an existing directory containing secrets.
    if [ ! -d "$DATA_DIR" ]; then
        mkdir -p "$(dirname "$DATA_DIR")"
        mkdir -m 0755 "$DATA_DIR"
    fi
    mkdir -p "$DATA_DIR"/{images,sandboxes,volumes,snapshots}
    ensure_api_group
    warn_if_socket_dir_private

    # v2 (krucible): one self-contained bundle brings the CLI + the whole runtime
    # (bhatti-vmm, bhatti-netd, libkrun, lean kernel). No Firecracker.
    heading "Installing bhatti ${VERSION} + runtime"
    step_start
    install_bundle 1
    success "bhatti ${VERSION} + krucible runtime ($(step_elapsed))"

    for t in $tiers_to_install; do
        install_rootfs "$t"
    done
    generate_config "$tier"
    create_admin_user

    # Install the service (OS-aware): systemd on Linux, launchd on macOS.
    if [ "$OS" = "darwin" ]; then
        write_launchd_daemon
    else
        write_systemd_unit
        if command -v systemctl >/dev/null 2>&1; then
            cp "$DATA_DIR/bhatti.service" "$SYSTEMD_UNIT"
            systemctl daemon-reload
        fi
    fi

    local elapsed=$(( SECONDS - _total_start ))
    echo ""
    echo "============================================"
    echo "  bhatti ${VERSION} installed (${elapsed}s)"
    echo "  tier: ${tier}"
    if [ "$tiers_to_install" != "$tier" ]; then
        echo "  installed tiers: ${tiers_to_install// /, }"
    fi
    echo "  Local API: $DATA_DIR/api.sock (Unix socket; no TCP listener)"
    echo "  Socket group: bhatti; API requests still require a bearer token."
    if [ "${API_GROUP_USER_ADDED:-false}" = true ] && [ "$OS" = "linux" ]; then
        echo "  Log out and back in (or use newgrp bhatti) to activate your new bhatti group membership."
    fi
    echo "  Remote access: configure a TLS domain, or forward the socket over SSH:"
    echo "    ssh -N -L 127.0.0.1:8080:$DATA_DIR/api.sock user@<server>"
    echo "  Local health: curl --unix-socket $DATA_DIR/api.sock http://localhost/health"
    echo ""
    echo "  Manage users:"
    echo "    sudo bhatti user create --name alice"
    echo "    sudo bhatti user list"
    echo ""
    if [ -f "$DATA_DIR/age.key" ]; then
        echo "  ⚠  BACK UP: $DATA_DIR/age.key"
        echo "     If lost, all encrypted secrets become unrecoverable."
    else
        echo "  ⚠  When you first use 'bhatti secret set', an encryption"
        echo "     key is created at $DATA_DIR/age.key — back it up."
    fi
    echo ""
    local other_tiers
    # shellcheck disable=SC2086
    other_tiers=$(missing_rootfs_tiers $tiers_to_install)
    if [ -n "$other_tiers" ]; then
        echo "  Other tiers available: ${other_tiers// /, }"
        echo "  Install with: sudo bhatti update --tiers all"
    fi
    echo ""
    echo "  Uninstall:"
    echo "    curl -fsSL bhatti.sh/uninstall | sudo bash"
    echo "============================================"

    # Always start the service on fresh install — the user just installed
    # everything. OS-aware (systemd on Linux, launchd on macOS).
    echo ""
    if start_service; then
        success "bhatti service started and healthy"
    else
        printf '  %s⚠  Service not responding on %s/api.sock yet%s\n' "$RED" "$DATA_DIR" "$RESET"
        if [ "$OS" = "darwin" ]; then
            echo "  Check logs:"
            echo "    tail -n 40 ${DATA_DIR}/bhatti.log"
            echo "  Or run it in the foreground:"
            echo "    bhatti serve"
        else
            echo "  Check logs:"
            echo "    sudo journalctl -u bhatti --no-pager -n 20"
            echo ""
            journalctl -u bhatti --no-pager -n 5 2>/dev/null || true
        fi
    fi

    # Print API key last so it's visible and not buried
    if [ -n "${ADMIN_KEY:-}" ]; then
        echo ""
        echo "  ┌────────────────────────────────────────────────┐"
        echo "  │  Admin API key (save this — shown only once):  │"
        echo "  │  ${ADMIN_KEY}  │"
        echo "  └────────────────────────────────────────────────┘"
    fi
}

# do_server_update refreshes an existing server so that the daemon is down as
# briefly as possible, and never because a download failed:
#   1. stage    download, verify and unpack the bundle and every tier image
#               next to their destinations; the daemon keeps serving
#   2. stop     only if it was running
#   3. swap     the refusal checks, then renames into place
#   4. restart  refreshed unit/plist, restarted as before
#   5. clean    remove the staging area
do_server_update() {
    [ "$(id -u)" -eq 0 ] || die "server update requires root" \
                                "Re-run with:" \
                                "  sudo bhatti update" \
                                "  curl -fsSL bhatti.sh/install | sudo bash"

    local tier current
    # shellcheck disable=SC2119
    # SC2119 pairs with the SC2120 disable on detect_tier itself: the
    # function's $1 is an optional test hook, production calls use the
    # canonical config path.
    tier=$(detect_tier)
    current=$(installed_bhatti_version)

    local tiers_to_install
    tiers_to_install=$(resolve_install_tiers "$tier")

    # Check if everything is already up to date.
    # Non-rootfs components only get a -f existence check here; stage_rootfs()
    # does its own checksum-based skip when called.
    # Rootfs files MUST go through a checksum check (all_rootfs_up_to_date)
    # because a stale .ext4 from a previous version can satisfy -f and
    # short-circuit `bhatti update --tiers <X>` for that tier — the gate
    # would skip stage_rootfs() before its own skip-check ran.
    # v2 runtime closure (from `stage_bundle 1`): the CLI, the per-VM vmm helper,
    # the per-owner net gateway, libkrun, and the lean kernel. lohar is baked into
    # the rootfs (/init.krun), not a standalone file. (The old FC checks —
    # firecracker/lohar/vmlinux — never matched on v2, so update never short-circuited.)
    local rt="$DATA_DIR/runtime"
    local bin_dest="${BHATTI_TEST_BIN_DEST:-/usr/local/bin/bhatti}"
    local all_present=true
    [ -f "$bin_dest" ] || all_present=false
    [ -f "$rt/bin/bhatti-vmm" ]                 || all_present=false
    [ -f "$rt/bin/bhatti-netd" ]                || all_present=false
    ls "$rt"/lib/libkrun.* >/dev/null 2>&1      || all_present=false
    ls "$rt"/kernel/*-lean-* >/dev/null 2>&1    || all_present=false

    local rootfs_fresh=true
    # shellcheck disable=SC2086
    # intentional word-splitting: $tiers_to_install is space-separated tokens
    all_rootfs_up_to_date $tiers_to_install || rootfs_fresh=false
    # Hard stop: a v1 (Firecracker) server cannot upgrade in place to v2
    # (krucible) — a different VMM, non-portable snapshots, a different on-disk
    # layout. This is a deliberate cutover, not an update.
    if is_firecracker_install && [ "$(major_version "$VERSION")" -ge 2 ]; then
        echo ""
        printf '  %s✗ Cannot upgrade a Firecracker (v1) server to %s in place.%s\n' "$RED" "$VERSION" "$RESET"
        echo "  v2 replaces Firecracker with krucible — a different VMM. Snapshots and the"
        echo "  on-disk layout do not carry over, so moving to v2 is a fresh install:"
        echo ""
        echo "    1. Drain + back up this server (sandboxes, volumes, secrets)."
        echo "    2. Install v2 fresh (on a clean host, or after removing v1):"
        echo "         curl -fsSL bhatti.sh/install | sudo bash"
        echo ""
        echo "  To keep running Firecracker instead, pin v1:"
        echo "    curl -fsSL https://raw.githubusercontent.com/${GITHUB_REPO}/firecracker/scripts/install.sh | sudo BHATTI_VERSION=v1.11.12 bash"
        echo ""
        if [ "${BHATTI_ALLOW_MAJOR_CUTOVER:-}" = "1" ]; then
            info "BHATTI_ALLOW_MAJOR_CUTOVER=1 set — proceeding with a fresh v2 install over v1 (v1 data is NOT migrated)"
        else
            die "refusing in-place v1→v2 upgrade (different VMM)" \
                "Set BHATTI_ALLOW_MAJOR_CUTOVER=1 to install v2 over this host anyway (v1 data is NOT migrated)."
        fi
    fi

    # Guard against other major version crossings (e.g. a future v2 → v3).
    # Major version bumps may include breaking changes (snapshot format,
    # config schema, etc.) that require manual migration steps.
    if [ -n "$current" ] && crosses_major "$current" "$VERSION"; then
        echo ""
        printf '  %s⚠  Major version upgrade: %s → %s%s\n' "$RED" "$current" "$VERSION" "$RESET"
        echo "  This may include breaking changes. Review the release notes:"
        echo "    https://github.com/${GITHUB_REPO}/releases/tag/${VERSION}"
        echo ""
        if [ "${BHATTI_FORCE:-}" = "1" ]; then
            info "BHATTI_FORCE=1 set, proceeding"
        else
            printf "  Continue? [y/N]: "
            read -r confirm < /dev/tty 2>/dev/null || confirm="n"
            case "$confirm" in
                y|Y|yes|YES) ;;
                *) echo "  Aborted."; exit 0 ;;
            esac
        fi
    fi
    ensure_api_group
    update_api_security
    migrate_local_cli_configs
    warn_if_socket_dir_private

    if [ -n "$current" ] && [ "v${current#v}" = "${VERSION}" ] \
       && [ "$all_present" = true ] && [ "$rootfs_fresh" = true ]; then
        success "bhatti ${VERSION} (server, ${tier} tier) is already up to date"
        return 0
    fi

    heading "Updating bhatti server (${tier} tier)"
    if [ -n "$current" ]; then
        info "${current} → ${VERSION}"
    fi

    # 1. Stage: everything slow or fallible, with the daemon still serving. A
    # failed download, checksum or unpack stops the update here, daemon untouched.
    heading "Downloading bhatti ${VERSION} + runtime"
    stage_bundle 1
    success "bhatti ${VERSION} + krucible runtime (verified)"
    for t in $tiers_to_install; do
        stage_rootfs "$t"
    done

    # 2. Stop the service if running (restart after update). OS-aware. The tier
    # migration waits for this: a daemon from before the immutable bases names
    # the tier path in every overlay it creates, so one created between the
    # migration and the flip would end up reading the new image.
    local was_running=false
    if service_is_running; then
        was_running=true
        heading "Stopping bhatti service"
        stop_service
    fi

    # 3. Swap. The refusal checks come first, before anything is replaced, so a
    # refusal restarts the old install unchanged. The CLI goes in last and the
    # tier flip after it: an interrupted swap then leaves the new daemon on the
    # old images, which every existing sandbox already runs, not the reverse.
    ROOTFS_RESTART_ON_REFUSAL="$was_running"
    preflight_rootfs_flip "$STAGED_CLI"
    ROOTFS_RESTART_ON_REFUSAL=false
    heading "Installing bhatti ${VERSION} + runtime"
    commit_bundle
    flip_staged_rootfs
    success "bhatti ${VERSION} + krucible runtime"
    if [ "$OS" = "darwin" ]; then
        write_launchd_daemon
    else
        write_systemd_unit
    fi

    # Migrate config from old location if needed (pre-v1.6, Linux only)
    if [ "$OS" != "darwin" ] && [ -f "$DATA_DIR/config.yaml" ] && [ ! -f "$CONFIG_DIR/config.yaml" ]; then
        mkdir -p "$CONFIG_DIR"
        mv "$DATA_DIR/config.yaml" "$CONFIG_DIR/config.yaml"
        info "Migrated config to $CONFIG_DIR/config.yaml"
    fi
    # Preserve all other operator settings across updates, including listen.
    # Only the missing socket gid is appended by update_api_security above.
    # admin user is PRESERVED

    # 4. Always refresh the service definition + ensure it's enabled (OS-aware).
    if [ "$OS" = "darwin" ]; then
        if [ "$was_running" = true ]; then
            heading "Restarting bhatti service"
            launchctl bootstrap system /Library/LaunchDaemons/sh.bhatti.plist 2>/dev/null \
                || launchctl load /Library/LaunchDaemons/sh.bhatti.plist 2>/dev/null || true
        fi
    else
        cp "$DATA_DIR/bhatti.service" "$SYSTEMD_UNIT"
        systemctl daemon-reload
        systemctl enable bhatti 2>/dev/null || true
        if [ "$was_running" = true ]; then
            heading "Restarting bhatti service"
            systemctl start bhatti
        fi
    fi

    # 5. Clean up: the staging area, and the old runtime parked in it.
    discard_staged_update

    echo ""
    echo "============================================"
    local elapsed=$(( SECONDS - _total_start ))
    echo "  bhatti updated to ${VERSION} (${elapsed}s)"
    echo "  tiers: $(echo "$tiers_to_install" | tr ' ' ', ')"
    # Status of every "other" tier (not in this update), in two buckets:
    #   stale on disk — user has a tier image from a previous release
    #   not installed — user never pulled this tier
    # One unified `--tiers all` suggestion follows because the gate fix
    # makes --tiers all reliable: it refreshes anything stale and no-ops
    # anything already fresh, so we don't need separate commands.
    local stale missing
    # shellcheck disable=SC2086
    # intentional word-splitting: $tiers_to_install is space-separated tokens
    stale=$(stale_rootfs_tiers $tiers_to_install)
    # shellcheck disable=SC2086
    missing=$(missing_rootfs_tiers $tiers_to_install)
    if [ -n "$stale" ] || [ -n "$missing" ]; then
        echo ""
        [ -n "$stale" ]   && echo "  outdated on disk: ${stale// /, }"
        [ -n "$missing" ] && echo "  not installed:    ${missing// /, }"
        echo "  update with:      sudo bhatti update --tiers all"
    fi
    if [ "$was_running" = true ]; then
        echo "  systemd service: restarted"
    else
        # Detect non-systemd bhatti serve process
        local serve_pid
        serve_pid=$(pgrep -x bhatti 2>/dev/null | head -1 || true)
        if [ -n "$serve_pid" ]; then
            echo ""
            echo "  ⚠  bhatti serve is running (PID ${serve_pid})"
            echo "     Restart it to use ${VERSION}"
        else
            echo ""
            echo "  Service enabled. Start with: sudo systemctl start bhatti"
        fi
    fi
    if [ -f "${bin_dest}.old" ]; then
        echo ""
        echo "  Rollback: sudo mv ${bin_dest}.old ${bin_dest}"
    fi
    echo "============================================"
}

# ── Main ──────────────────────────────────────────────

main() {
    _total_start=$SECONDS
    detect_platform
    resolve_latest_version
    fetch_checksums

    local install_type
    install_type=$(detect_install_type)

    # Both Linux (KVM) and macOS (Apple Silicon/HVF) can run the full stack —
    # CLI-only or a self-host server. The only per-OS differences (hypervisor
    # preflight, systemd vs launchd) live in do_server_install / do_server_update.
    case "$OS" in
        linux|darwin)
            case "$install_type" in
                server)
                    do_server_update
                    ;;
                cli)
                    do_cli_install
                    ;;
                none)
                    local mode="${BHATTI_MODE:-}"

                    if [ -z "$mode" ]; then
                        if [ "$OS" = "linux" ] && [ "$(id -u)" -eq 0 ] && [ -e /dev/kvm ]; then
                            # Root + KVM: they ran `curl | sudo bash` on a capable
                            # box — default to self-host.
                            echo ""
                            echo "  Install bhatti as:"
                            echo "    1) Self-host — run bhatti on this machine"
                            echo "    2) CLI only — connect to a remote bhatti server"
                            echo ""
                            printf "  Choice [1]: "
                            read -r mode_choice < /dev/tty 2>/dev/null || mode_choice="1"
                            case "${mode_choice:-1}" in
                                2) mode="cli" ;;
                                *) mode="server" ;;
                            esac
                        else
                            echo ""
                            echo "  Install bhatti as:"
                            echo "    1) CLI — connect to a remote bhatti server"
                            if [ "$OS" = "darwin" ]; then
                                echo "    2) Self-host — run sandboxes locally on this Mac (Apple Silicon)"
                            else
                                echo "    2) Self-host — run bhatti on this machine (requires root + KVM)"
                            fi
                            echo ""
                            printf "  Choice [1]: "
                            read -r mode_choice < /dev/tty 2>/dev/null || mode_choice="1"
                            case "${mode_choice:-1}" in
                                2) mode="server" ;;
                                *) mode="cli" ;;
                            esac
                        fi
                    fi

                    case "$mode" in
                        server)
                            # Self-host writes /etc/bhatti, /usr/local/bin, and the
                            # data dir — root on both OSes (macOS HVF itself needs no
                            # root, but these paths do).
                            [ "$(id -u)" -eq 0 ] || die "self-host installation requires root" \
                                                        "Re-run with:" \
                                                        "  curl -fsSL bhatti.sh/install | sudo bash"
                            prompt_and_install_server
                            ;;
                        *)
                            do_cli_install
                            ;;
                    esac
                    ;;
            esac
            ;;
        *)
            die "unsupported OS: $OS"
            ;;
    esac
}

# ── Flag parsing ──────────────────────────────────────
# Flags override env vars. Parsed before main() so they work
# both when run directly and via curl|bash -s -- --flags.

usage() {
    cat <<EOF
Usage: install.sh [flags]

Flags:
  --tier <name>       Default tier for fresh server install (minimal, browser, docker, computer)
  --tiers <list|all>  Additional tiers to install (comma-separated or "all", server only)
  --mode <cli|server> Skip install type prompt
  --force             Skip major version upgrade confirmation
  --quiet             Suppress output (exit code only, for CI)
  --verbose           Enable debug output (set -x)
  -h, --help          Show this help

Environment variables (equivalent, for piped installs):
  BHATTI_TIER, BHATTI_TIERS, BHATTI_MODE, BHATTI_FORCE=1

Examples:
  curl -fsSL bhatti.sh/install | bash                             # CLI (auto-detected)
  curl -fsSL bhatti.sh/install | sudo bash                        # server (prompted)
  curl -fsSL bhatti.sh/install | sudo bash -s -- --tiers all      # flags via pipe
  sudo ./scripts/install.sh --tier computer                       # server, computer tier
  sudo ./scripts/install.sh --tiers all                           # update + pull all tiers
EOF
}

parse_flags() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --tier)    BHATTI_TIER="$2"; shift 2 ;;
            --tier=*)  BHATTI_TIER="${1#--tier=}"; shift ;;
            --tiers)   BHATTI_TIERS="$2"; shift 2 ;;
            --tiers=*) BHATTI_TIERS="${1#--tiers=}"; shift ;;
            --mode)    BHATTI_MODE="$2"; shift 2 ;;
            --mode=*)  BHATTI_MODE="${1#--mode=}"; shift ;;
            --force)   BHATTI_FORCE=1; shift ;;
            --quiet)   QUIET=1; shift ;;
            --verbose) set -x; shift ;;
            --help|-h) usage; exit 0 ;;
            *) die "unknown flag: $1" ;;
        esac
    done
}

# Allow sourcing for tests without executing main
if [ "${BHATTI_TEST:-}" != "1" ]; then
    parse_flags "$@"
    main
fi
