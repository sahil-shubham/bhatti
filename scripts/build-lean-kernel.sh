#!/usr/bin/env bash
# Build bhatti's lean microVM kernel for the krucible external-kernel boot path
# (krun_set_kernel). A leaner kernel = faster cold-start: measured ~2x vs the
# stock bundled libkrunfw kernel (boot→agent ~312ms vs ~610ms on HVF).
#
# Reproducible via Docker so it runs identically on the macOS dev box and Linux
# CI: kernel.org source (pinned) + our in-repo config (scripts/lean-kernel/) ->
# olddefconfig -> Image (arm64) / vmlinux (x86). No libkrunfw involved.
#
# Usage:
#   scripts/build-lean-kernel.sh [aarch64|x86_64]   # default: host arch
#   KERNEL_VERSION=6.12.91 scripts/build-lean-kernel.sh aarch64
#
# Output: dist/kernel/<vmlinux-lean|Image-lean>-<version>-<arch>
set -euo pipefail
trap 'echo "lean kernel build failed at line $LINENO" >&2' ERR
cd "$(dirname "$0")/.."
REPO="$(pwd)"

host_arch="$(uname -m)"; [ "$host_arch" = "arm64" ] && host_arch="aarch64"
ARCH="${1:-$host_arch}"
# Pinned for reproducibility. Override with KERNEL_VERSION=<x.y.z> (must be a
# linux-stable tag).
KERNEL_VERSION="${KERNEL_VERSION:-6.12.94}"

case "$ARCH" in
  aarch64) PLATFORM="linux/arm64"; MAKETARGET="Image"; KIMG="arch/arm64/boot/Image"; OUTBASE="Image-lean" ;;
  x86_64)  PLATFORM="linux/amd64"; MAKETARGET="vmlinux"; KIMG="vmlinux";             OUTBASE="vmlinux-lean" ;;
  *) echo "unsupported arch: $ARCH (use aarch64 or x86_64)" >&2; exit 1 ;;
esac

CONFIG="scripts/lean-kernel/config-lean_${ARCH}"
[ -f "$CONFIG" ] || { echo "ERROR: missing kernel config $CONFIG" >&2; exit 1; }
command -v docker >/dev/null 2>&1 || { echo "ERROR: docker required" >&2; exit 1; }

OUT="${OUTBASE}-${KERNEL_VERSION}-${ARCH}"
mkdir -p "$REPO/dist/kernel"
echo "==> building lean kernel: linux-$KERNEL_VERSION $ARCH ($PLATFORM) -> dist/kernel/$OUT"
[ "$ARCH" != "$host_arch" ] && echo "    (cross-arch via emulation — slow)"

docker run --rm -i --platform "$PLATFORM" \
  -v "$REPO/dist/kernel:/out" \
  -v "$REPO/$CONFIG:/lean.config:ro" \
  -w /build ubuntu:24.04 bash -s -- "$KERNEL_VERSION" "$MAKETARGET" "$KIMG" "$OUT" <<'BUILD'
set -euo pipefail
trap 'echo "lean kernel container build failed at line $LINENO" >&2' ERR
version="$1" target="$2" image="$3" out="$4"
export DEBIAN_FRONTEND=noninteractive
# Retry: a mirror mid-sync fails apt with exit 100. stderr stays visible so the
# CI log says why (it used to be discarded, leaving a bare 'exit code 100').
ok=0
for i in 1 2 3; do
  if apt-get -o Acquire::Retries=3 update -qq && apt-get -o Acquire::Retries=3 install -y -qq build-essential flex bison libelf-dev libssl-dev bc curl xz-utils >/dev/null; then ok=1; break; fi
  echo "apt attempt $i failed; retrying" >&2; sleep 15
done
[ "$ok" = 1 ] || { echo 'apt failed after 3 attempts' >&2; exit 1; }

fetch_source() {
  local url="$1"
  mkdir src
  # Use a file so curl can rewind on retry. tar checks the compressed archive
  # before we trust the source tree (a mirror may return an HTML error page).
  if curl -fSLs --connect-timeout 10 --speed-limit 1024 --speed-time 30 \
      --retry 3 --retry-all-errors -o linux-source.tar "$url" &&
      tar -xf linux-source.tar -C src && [ -f "src/linux-$version/Makefile" ]; then
    rm linux-source.tar
    return 0
  fi
  rm -rf src linux-source.tar
  return 1
}

if ! fetch_source "https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git/snapshot/linux-$version.tar.gz"; then
  echo "kernel.org snapshot unavailable; trying the official release archive" >&2
  fetch_source "https://cdn.kernel.org/pub/linux/kernel/v${version%%.*}.x/linux-$version.tar.xz"
fi
cd "src/linux-$version"
cp /lean.config .config
make olddefconfig >/dev/null
echo "    config: $(grep -c =y .config) =y"
make -j"$(nproc)" "$target" >/tmp/build.log 2>&1 || { tail -30 /tmp/build.log; exit 1; }
cp "$image" "/out/$out"
BUILD

echo "==> done: dist/kernel/$OUT ($(du -h "$REPO/dist/kernel/$OUT" | cut -f1))"
echo "    point the daemon at it: krucible_kernel_image: $REPO/dist/kernel/$OUT"
