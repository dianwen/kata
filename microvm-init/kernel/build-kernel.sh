#!/usr/bin/env bash
# build-kernel.sh <arch> <kernel-line> <outdir> — cross-compile an uncompressed guest kernel.
set -euo pipefail
A=${1:?} KLINE=${2:-6.1} OUTDIR=${3:?}
cd "$(dirname "$0")/.."                                  # microvm-init/
case "$OUTDIR" in /*) ;; *) OUTDIR=$PWD/$OUTDIR ;; esac  # docker -v needs absolute paths
mkdir -p "$OUTDIR"
# Colima daemon (never Docker Desktop); build.sh exports this, default for standalone runs.
export DOCKER_HOST=${DOCKER_HOST:-unix://$HOME/.colima/default/docker.sock}
KVER_FULL=6.1.128   # pin a stable point release in the chosen line

docker run --rm \
  -v "$PWD/kernel:/work:ro" -v "$OUTDIR:/out" \
  debian:bookworm bash -exc "
    apt-get update -qq
    apt-get install -y -qq build-essential bc bison flex libssl-dev libelf-dev \
        curl xz-utils gcc-x86-64-linux-gnu gcc-aarch64-linux-gnu
    curl -fsSL https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-${KVER_FULL}.tar.xz | tar xJ -C /tmp
    cd /tmp/linux-${KVER_FULL}
    curl -fsSL -o .config \
      https://raw.githubusercontent.com/firecracker-microvm/firecracker/main/resources/guest_configs/microvm-kernel-ci-${A}-${KLINE}.config
    cat /work/docker-extra.config >> .config
    if [ '$A' = x86_64 ]; then
      make ARCH=x86_64 CROSS_COMPILE=x86_64-linux-gnu- olddefconfig
      make ARCH=x86_64 CROSS_COMPILE=x86_64-linux-gnu- -j\$(nproc) vmlinux
      cp vmlinux /out/vmlinux                       # uncompressed ELF — NOT bzImage
    else
      make ARCH=arm64 CROSS_COMPILE=aarch64-linux-gnu- olddefconfig
      make ARCH=arm64 CROSS_COMPILE=aarch64-linux-gnu- -j\$(nproc) Image
      cp arch/arm64/boot/Image /out/vmlinux         # uncompressed Image — NOT Image.gz
    fi
  "
