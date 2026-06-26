#!/bin/sh
# Build kata-server and (re)deploy it into the Colima VM as a systemd
# service. The first run installs everything the server needs (host tools,
# pinned firecracker/jailer); later runs just rebuild the binary and
# restart. See README.md.
set -eu

# v1.12.0+: jailer tolerates missing cpu cache attrs in
# /sys/devices/system/cpu/cpu*/cache/index* (Apple vz VMs expose the index
# dirs without `size` etc., and older jailers abort on the gap).
FC_VERSION=v1.12.0

cd "$(dirname "$0")/.." # repo root — the Go module lives here

if ! colima status >/dev/null 2>&1; then
    echo "colima is not running. Start it with:" >&2
    echo "  colima start --vm-type vz --nested-virtualization --network-address --cpus 4 --memory 8" >&2
    exit 1
fi
if ! colima ssh -- test -e /dev/kvm; then
    echo "the colima VM has no /dev/kvm — recreate it with nested virtualization:" >&2
    echo "  colima delete && colima start --vm-type vz --nested-virtualization --network-address --cpus 4 --memory 8" >&2
    exit 1
fi

# Instance IPs are real, routable addresses: SSH and exposed ports are both
# reached at <instance-ip>:<port>. That needs the VM to have a Mac-reachable
# address and the Mac to route the guest subnet through it.
VMADDR=$(colima ls -j | sed -n 's/.*"address":"\([0-9.]*\)".*/\1/p')
if [ -z "$VMADDR" ]; then
    echo "the colima VM has no host-reachable address (needed to route to instance IPs)." >&2
    echo "restart it with:" >&2
    echo "  colima stop && colima start --network-address" >&2
    exit 1
fi
if ! route -n get 10.121.0.1 2>/dev/null | grep -q "gateway: $VMADDR"; then
    echo "routing 10.121.0.0/16 via the colima VM at $VMADDR (sudo may prompt)..."
    sudo route -n delete -net 10.121.0.0/16 >/dev/null 2>&1 || true
    sudo route -n add -net 10.121.0.0/16 "$VMADDR" >/dev/null
fi

ARCH=$(colima ssh -- uname -m)
case "$ARCH" in
aarch64) GOARCH=arm64 ;;
x86_64) GOARCH=amd64 ;;
*)
    echo "unsupported VM architecture: $ARCH" >&2
    exit 1
    ;;
esac

echo "building kata-server (linux/$GOARCH)..."
GOOS=linux GOARCH=$GOARCH go build -o server/kata-server.bin ./server

# $HOME is mounted into the VM, so the freshly built binary and this repo
# are visible there at the same paths.
echo "installing into the colima VM..."
colima ssh -- sudo env FC_VERSION="$FC_VERSION" ARCH="$ARCH" BIN="$PWD/server/kata-server.bin" sh -s <<'SETUP'
set -eu

# Host tools the server shells out to: nft (NAT), unsquashfs/mkfs.ext4
# (image conversion), mount (config injection), curl (this script).
if ! command -v nft >/dev/null || ! command -v unsquashfs >/dev/null || ! command -v curl >/dev/null; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -q
    apt-get install -qy --no-install-recommends ca-certificates curl nftables squashfs-tools e2fsprogs mount
fi

# Pinned firecracker + jailer release binaries.
if ! /usr/local/bin/firecracker --version 2>/dev/null | grep -q "$FC_VERSION"; then
    tmp=$(mktemp -d)
    curl -fsSL -o "$tmp/fc.tgz" \
        "https://github.com/firecracker-microvm/firecracker/releases/download/${FC_VERSION}/firecracker-${FC_VERSION}-${ARCH}.tgz"
    tar -xzf "$tmp/fc.tgz" -C "$tmp"
    install "$tmp/release-${FC_VERSION}-${ARCH}/firecracker-${FC_VERSION}-${ARCH}" /usr/local/bin/firecracker
    install "$tmp/release-${FC_VERSION}-${ARCH}/jailer-${FC_VERSION}-${ARCH}" /usr/local/bin/jailer
    rm -rf "$tmp"
fi

install "$BIN" /usr/local/bin/kata-server

# After docker.service: the server installs its DOCKER-USER forward accepts
# at startup, and the chain only exists once Docker's firewall is up.
cat >/etc/systemd/system/kata-server.service <<'UNIT'
[Unit]
Description=kata-server (Firecracker microVM orchestrator)
After=network-online.target docker.service
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/kata-server
Restart=on-failure
RestartSec=2

[Install]
WantedBy=multi-user.target
UNIT

systemctl daemon-reload
systemctl enable -q kata-server
systemctl restart kata-server
SETUP

rm server/kata-server.bin

# Make `ssh root@10.121.x.x` work from the Mac: the guest subnet only exists
# inside the Colima VM, so hop through it transparently. Host keys collide
# because instance IPs are reused across creates — don't record them.
if ! grep -q "kata instances (Colima)" "$HOME/.ssh/config" 2>/dev/null; then
    echo "adding kata host block to ~/.ssh/config..."
    mkdir -p "$HOME/.ssh"
    cat >>"$HOME/.ssh/config" <<'SSHCONF'

# kata instances (Colima) — added by server/build-and-start-server.sh
Host 10.121.*
  ProxyCommand ssh -F ~/.colima/ssh_config -W %h:%p colima
  User root
  IdentityFile ~/.ssh/kata_ed25519
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
SSHCONF
fi

echo "waiting for the server..."
i=0
until curl -fs -o /dev/null "http://localhost:7373/v1/instances"; do
    i=$((i + 1))
    if [ "$i" -ge 30 ]; then
        echo "server did not come up; check: colima ssh -- sudo journalctl -u kata-server" >&2
        exit 1
    fi
    sleep 1
done
echo "kata-server is up at http://localhost:7373"
