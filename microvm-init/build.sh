#!/usr/bin/env bash
# build.sh — build Firecracker guest kernel + Alpine rootfs (docker/git/ssh/claude).
set -euo pipefail
cd "$(dirname "$0")"
REPO_ROOT=$(cd .. && pwd)   # the Go module root — the guest agent builds from it

# --- fixed defaults (edit here if ever needed) --------------------------------
ROOTFS_SIZE=800M            # ~180 MB headroom over current content; grow per-VM (docs §4.5)
GUEST_HOSTNAME=environment
ROOT_PASSWORD=""            # empty => passwordless root on serial console
KERNEL=auto                 # auto | prebuilt | build
KERNEL_VERSION=6.1
CI_VERSION=auto
ALPINE_VERSION=3.21
CLAUDE_VERSION=latest
GO_VERSION=1.25              # builder for the kata guest agent (must cover go.mod's go directive)

# --- flags ---------------------------------------------------------------------
ARCH=both OUT=./out SSH_PUBKEY="$HOME/.ssh/id_ed25519.pub" EXTRA_PKGS=""

while [ $# -gt 0 ]; do
  case "$1" in
    --arch)            ARCH=$2; shift 2 ;;
    --out)             OUT=$2; shift 2 ;;
    --ssh-pubkey)      SSH_PUBKEY=$2; shift 2 ;;
    --extra-pkgs)      EXTRA_PKGS=$2; shift 2 ;;
    *) echo "unknown flag: $1" >&2; exit 2 ;;
  esac
done

[ -r "$SSH_PUBKEY" ] || { echo "ssh pubkey not found: $SSH_PUBKEY" >&2; exit 1; }
command -v docker >/dev/null || { echo "docker CLI is required" >&2; exit 1; }
command -v colima >/dev/null || { echo "colima is required" >&2; exit 1; }
colima status >/dev/null 2>&1 || { echo "colima is not running (run: colima start)" >&2; exit 1; }
# Pin every docker call to the Colima daemon — never Docker Desktop — without
# touching the user's default docker context.
export DOCKER_HOST="unix://$HOME/.colima/default/docker.sock"

case "$ARCH" in
  both)    ARCHES="x86_64 aarch64" ;;
  x86_64|aarch64) ARCHES=$ARCH ;;
  *) echo "bad --arch: $ARCH" >&2; exit 2 ;;
esac

# Register QEMU handlers for cross-arch containers (idempotent; persistent until reboot).
docker run --privileged --rm tonistiigi/binfmt --install all >/dev/null

docker_platform() { [ "$1" = x86_64 ] && echo linux/amd64 || echo linux/arm64; }

for A in $ARCHES; do
  PLAT=$(docker_platform "$A")
  mkdir -p "$OUT/$A"
  OUTDIR=$(cd "$OUT/$A" && pwd)   # absolute, for docker -v and vm-config paths

  echo "==> [$A] building builder image"
  docker build --platform "$PLAT" \
    --build-arg ALPINE_VERSION="$ALPINE_VERSION" \
    -t "microvm-builder:$A" builder/

  # The guest agent is Go from this repo (microvm-init/agent), cross-compiled
  # for the guest arch; make-rootfs.sh installs it from /out.
  echo "==> [$A] building kata guest agent"
  GO_ARCH=$([ "$A" = x86_64 ] && echo amd64 || echo arm64)
  docker run --rm \
    -v "$REPO_ROOT:/src:ro" -v "$OUTDIR:/out" -w /src \
    -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH="$GO_ARCH" \
    -e GOCACHE=/tmp/go-cache -e GOMODCACHE=/tmp/go-mod \
    "golang:${GO_VERSION}-alpine" \
    go build -trimpath -o /out/kata-agent ./microvm-init/agent

  echo "==> [$A] building rootfs"
  docker run --rm --platform "$PLAT" \
    -v "$PWD/rootfs:/work:ro" \
    -v "$OUTDIR:/out" \
    -v "$SSH_PUBKEY:/ssh_key.pub:ro" \
    -e ARCH="$A" \
    -e ROOTFS_SIZE="$ROOTFS_SIZE" \
    -e ROOT_PASSWORD="$ROOT_PASSWORD" \
    -e GUEST_HOSTNAME="$GUEST_HOSTNAME" \
    -e ALPINE_VERSION="$ALPINE_VERSION" \
    -e CLAUDE_VERSION="$CLAUDE_VERSION" \
    -e EXTRA_PKGS="$EXTRA_PKGS" \
    "microvm-builder:$A" bash /work/make-rootfs.sh

  echo "==> [$A] obtaining kernel ($KERNEL)"
  case "$KERNEL" in
    prebuilt|auto)
      # Gate fails (exit 3) only when a must-have Docker config is missing.
      if ! docker run --rm --platform "$PLAT" \
            -v "$PWD/kernel:/work:ro" -v "$OUTDIR:/out" \
            -e ARCH="$A" -e KERNEL_VERSION="$KERNEL_VERSION" -e CI_VERSION="$CI_VERSION" \
            "microvm-builder:$A" bash /work/get-prebuilt.sh; then
        if [ "$KERNEL" = auto ]; then
          echo "==> [$A] prebuilt kernel failed must-have gate; building from source"
          bash kernel/build-kernel.sh "$A" "$KERNEL_VERSION" "$OUTDIR"
        else exit 1; fi
      fi ;;
    build) bash kernel/build-kernel.sh "$A" "$KERNEL_VERSION" "$OUTDIR" ;;
    *) echo "bad KERNEL: $KERNEL" >&2; exit 2 ;;
  esac

  echo "==> [$A] rendering vm-config.json"
  if [ "$A" = x86_64 ]; then
    BOOT_ARGS="console=ttyS0 reboot=k panic=1 pci=off i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd"
  else
    BOOT_ARGS="keep_bootcon console=ttyAMA0 reboot=k panic=1"
  fi
  BOOT_ARGS="$BOOT_ARGS root=/dev/vda rw ip=172.16.0.2::172.16.0.1:255.255.255.0::eth0:off"
  sed -e "s|@KERNEL@|$OUTDIR/vmlinux|" \
      -e "s|@ROOTFS@|$OUTDIR/rootfs.ext4|" \
      -e "s|@BOOT_ARGS@|$BOOT_ARGS|" \
      firecracker/vm-config.template.json > "$OUTDIR/vm-config.json"

  echo "==> [$A] done: $OUTDIR/{vmlinux,rootfs.ext4,vm-config.json}"
done
