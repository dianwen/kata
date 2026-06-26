# microvm-init

Builds **Firecracker-ready microVM artifacts**: an uncompressed guest kernel and
an ext4 rootfs (Alpine + OpenRC) with **Docker, git, an OpenSSH server,
Claude Code, and the kata guest agent** (`kata-agent`, the exec-over-vsock
endpoint behind `kata exec`) preinstalled.

Full design rationale: [`docs/microvm_init.md`](../docs/microvm_init.md).

> **Build via Colima's docker daemon. Boot only on Linux + KVM.**
> The build is fully containerized; the resulting VM needs `/dev/kvm` on a
> Linux host — Firecracker has no macOS backend.

## Prerequisites

- Colima running (`colima start`) plus the `docker` CLI. The script pins
  `DOCKER_HOST` to Colima's socket (`~/.colima/default/docker.sock`), so it
  never touches Docker Desktop and leaves your default docker context alone.
  It registers QEMU binfmt handlers via a one-shot privileged container to
  build the non-native arch.
- `--out` must stay under `$HOME` (the default `./out` is fine) — Colima only
  bind-mounts `$HOME` into its VM, so volume mounts elsewhere appear empty.
- An SSH public key (default: `~/.ssh/id_ed25519.pub`)
- Network access (Alpine packages, npm, Firecracker CI kernel from S3)

## Quick start

```sh
./build.sh                      # both arches
./build.sh --arch aarch64      # just one
```

Outputs land in `out/<arch>/`:

| File | What it is |
|---|---|
| `vmlinux` | uncompressed guest kernel (x86_64: ELF; aarch64: Image) |
| `rootfs.ext4` | 800 MB root filesystem, ~180 MB free |
| `vm-config.json` | ready-made `firecracker --config-file` (absolute paths from this machine) |
| `check-config.log` | Docker kernel-requirements report for the prebuilt kernel |

## Flags

```
--arch <x86_64|aarch64|both>   default: both
--out <dir>                    default: ./out
--ssh-pubkey <path>            default: ~/.ssh/id_ed25519.pub  (becomes root's authorized_keys)
--extra-pkgs "<list>"          extra apk packages baked into the rootfs
```

Everything else (hostname `environment`, passwordless serial root, kernel
selection `auto`/6.1, Alpine 3.21, Claude Code `latest`, image size `800M`) is
a constant at the top of `build.sh` — edit there if needed. `KERNEL=build`
forces a from-source kernel (adds Docker Swarm/VXLAN support; takes much
longer). See the doc for the full table.

## Booting (on a Linux + KVM host)

Copy `vmlinux` and `rootfs.ext4` over, then:

```sh
# 1. Give the VM room to work — the shipped image only has ~180 MB free.
#    Sparse: costs no disk until written. First boot auto-runs resize2fs.
truncate -s 8G rootfs.ext4

# 2. Host network: tap device + NAT (once per boot)
sudo ip tuntap add dev tap0 mode tap
sudo ip addr add 172.16.0.1/24 dev tap0
sudo ip link set tap0 up
sudo sysctl -w net.ipv4.ip_forward=1
HOST_IF=$(ip route show default | awk '{print $5; exit}')
sudo iptables -t nat -A POSTROUTING -o "$HOST_IF" -j MASQUERADE
sudo iptables -A FORWARD -i tap0 -o "$HOST_IF" -j ACCEPT
sudo iptables -A FORWARD -i "$HOST_IF" -o tap0 -m state --state RELATED,ESTABLISHED -j ACCEPT

# 3. Launch (fix the two paths in vm-config.json if you moved the artifacts)
firecracker --api-sock /tmp/fc.sock --config-file vm-config.json
```

You get a serial console with passwordless root login. From the host:

```sh
ssh root@172.16.0.2            # key-only; the key you built with
```

In the guest everything is ready:

```sh
docker run hello-world
git --version
claude --version
export ANTHROPIC_API_KEY=sk-ant-...   # auth is never baked into the image
claude
```

## Using with the kata server

[`server/`](../server/README.md) boots whatever image an environment names —
there is no server-side default — so integration is pointing an environment
config's required `kernel`/`rootfs` keys at this build's artifacts. No
server-side setup needed.

### 1. Build for the server's architecture

The artifacts must match the Linux/KVM host the server runs on:

```sh
./build.sh --arch x86_64       # or aarch64 for an ARM host
```

### 2. Point an environment config at the artifacts

`kernel`/`rootfs` take local paths (relative ones resolve against the config
file's directory) — the CLI content-addresses and uploads them to the
server's blob store on first use, skipping the transfer once the server has
the bytes (see [`cli/claude-dev-environment.example.json`](../cli/claude-dev-environment.example.json)):

```json
{
  "name": "dev",
  "kernel": "../microvm-init/out/aarch64/vmlinux",
  "rootfs": "../microvm-init/out/aarch64/rootfs.ext4"
}
```

Per-instance rootfs clones are made from the base at create time, so
rebuilding and re-creating picks up a new image without affecting existing
instances.

Instances created from this image also accept **`kata exec`** — the baked-in
`kata-agent` service listens on vsock port 1024, which is how the CLI runs
commands (and injects credentials like `ANTHROPIC_API_KEY` as process-only
env vars) without SSH. See the [CLI README](../cli/README.md).

### What the server does per instance — all compatible with this image

| Server behavior | Effect on this image |
|---|---|
| `Clone` + `Resize` (truncate + `e2fsck` + `resize2fs`) | grows each instance's clone before boot; the 800 MB base is the floor for `disk_mib` (`BaseSizeMiB`) |
| `InjectConfig` (loop-mounts the clone) | **overwrites** `/root/.ssh/authorized_keys` and `/etc/hostname` — the build-time `--ssh-pubkey` and `environment` hostname are superseded per instance |
| `ip=` kernel boot args + tap/bridge from `network/` | exactly what this image expects — it has no distro network scripts; the manual tap/NAT section above doesn't apply under the server |
| Boot args `console=ttyS0 ... pci=off` (`vm/driver.go`) | fine on x86_64. On **aarch64** the serial console is `ttyAMA0`, so the server's hardcoded `ttyS0` means no serial console output/login — SSH still works, since that's how the server reaches instances anyway |

Two sizing notes for instances that will actually use what's baked in here:
give them `memory_mib` ≥ 1024 (dockerd + containerd are memory-hungry) and
`disk_mib` comfortably above the 800 floor (the image only has ~180 MB free —
`docker pull` needs the resized room).

## Layout

```
build.sh                        orchestrator — runs everything below in containers
builder/Dockerfile              builder image (mke2fs, node/npm, …)
agent/                          kata-agent (Go): exec endpoint on vsock port 1024,
                                cross-compiled by build.sh in a golang container
rootfs/make-rootfs.sh           assembles the Alpine rootfs, packs ext4 (no loop devices)
rootfs/packages.txt             apk package list
rootfs/overlay/                 files copied verbatim into the image (sshd config,
                                first-boot, kata-agent OpenRC service)
kernel/get-prebuilt.sh          downloads the Firecracker CI kernel + config gate
                                (Docker must-haves + vsock for kata-agent)
kernel/build-kernel.sh          from-source fallback (cross-compiled, Debian container)
kernel/docker-extra.config      kernel config fragment for the source build
firecracker/vm-config.template.json
out/<arch>/                     artifacts
```

## Troubleshooting

See the failure-mode checklist in
[`docs/microvm_init.md` §8.3](../docs/microvm_init.md), which covers cgroup
errors from dockerd, missing serial login, SSH failures, ripgrep/`ENOSPC`
issues with Claude Code, and when a from-source kernel is required.
