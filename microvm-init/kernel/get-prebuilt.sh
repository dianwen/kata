#!/usr/bin/env bash
# get-prebuilt.sh — fetch the Firecracker CI guest kernel and gate it for Docker.
# Exit codes: 0 ok, 3 must-have config missing (caller may fall back to source build).
set -euo pipefail
: "${ARCH:?}" "${KERNEL_VERSION:=6.1}" "${CI_VERSION:=auto}"
BUCKET="http://spec.ccfc.min.s3.amazonaws.com"

if [ "$CI_VERSION" = auto ]; then
  CI_VERSION=$(curl -fsS "$BUCKET/?prefix=firecracker-ci/&delimiter=/&list-type=2" \
    | grep -oE 'firecracker-ci/v[0-9]+\.[0-9]+/' \
    | grep -oE 'v[0-9]+\.[0-9]+' | sort -V | tail -1)
fi
echo "using firecracker-ci/$CI_VERSION"

KEY=$(curl -fsS "$BUCKET/?prefix=firecracker-ci/$CI_VERSION/$ARCH/vmlinux-$KERNEL_VERSION&list-type=2" \
  | grep -oE "firecracker-ci/$CI_VERSION/$ARCH/vmlinux-[0-9.]+[0-9]" | sort -V | tail -1)
[ -n "$KEY" ] || { echo "no vmlinux-$KERNEL_VERSION key for $ARCH" >&2; exit 1; }
echo "downloading $KEY"
curl -fsSL -o /out/vmlinux "https://s3.amazonaws.com/spec.ccfc.min/$KEY"

# ---- gate the published config through moby's check-config.sh -----------------
CFG="microvm-kernel-ci-$ARCH-$KERNEL_VERSION.config"
curl -fsSL -o "/tmp/$CFG" \
  "https://raw.githubusercontent.com/firecracker-microvm/firecracker/main/resources/guest_configs/$CFG"
curl -fsSL -o /tmp/check-config.sh \
  "https://raw.githubusercontent.com/moby/moby/master/contrib/check-config.sh"
chmod +x /tmp/check-config.sh
(/tmp/check-config.sh "/tmp/$CFG" || true) | tee /out/check-config.log

# VSOCKETS/VIRTIO_VSOCKETS: kata-agent (kata exec) reaches the guest over vsock.
MUST_HAVE="OVERLAY_FS BRIDGE VETH BRIDGE_NETFILTER NETFILTER NF_NAT IP_NF_IPTABLES
IP_NF_FILTER IP_NF_NAT IP_NF_TARGET_MASQUERADE NF_NAT_MASQUERADE
NETFILTER_XT_MATCH_ADDRTYPE NETFILTER_XT_MATCH_CONNTRACK NAMESPACES NET_NS
PID_NS IPC_NS UTS_NS USER_NS CGROUPS CGROUP_DEVICE MEMCG CGROUP_PIDS BLK_CGROUP
KEYS POSIX_MQUEUE SECCOMP EXT4_FS VSOCKETS VIRTIO_VSOCKETS"
MISSING=""
for OPT in $MUST_HAVE; do
  grep -qE "^CONFIG_${OPT}=(y|m)$" "/tmp/$CFG" || MISSING="$MISSING $OPT"
done
if [ -n "$MISSING" ]; then
  echo "MUST-HAVE configs missing from prebuilt kernel:$MISSING" >&2
  exit 3
fi
echo "prebuilt kernel passes the Docker must-have gate (see check-config.log for warnings)"
