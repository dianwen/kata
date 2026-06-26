# Firecracker microVM build system — kernel + rootfs with Docker, git, SSH, and Claude Code

This document is the design for a build system that produces **Firecracker-ready
artifacts**: an uncompressed guest kernel and an ext4 root filesystem with
**Docker, git, an OpenSSH server, and Claude Code** (plus all of their
dependencies) preinstalled, configured, and ready to boot.

All build scripts are embedded in this document as code blocks; extract them
into the repo layout shown in [§2](#2-repository-layout) when implementing.

---

## 1. Overview and hard constraints

```
┌────────────────────────────┐         ┌──────────────────────────────┐
│  macOS workstation (arm64) │         │  Linux host with /dev/kvm    │
│  Colima dockerd + binfmt   │         │                              │
│                            │  copy   │  tap0 ◄──────────┐           │
│  build.sh ──► out/<arch>/  │ ──────► │  firecracker     │           │
│     ├─ vmlinux             │         │    ├─ vmlinux    │ ssh/NAT   │
│     ├─ rootfs.ext4         │         │    ├─ rootfs.ext4│           │
│     └─ vm-config.json      │         │    └─ guest eth0 ┘           │
└────────────────────────────┘         └──────────────────────────────┘
```

- **The build runs against Colima's docker daemon.** All Linux-specific
  work (apk installs, ext4 creation, optional kernel compile) happens inside
  containers in the Colima VM — `build.sh` pins `DOCKER_HOST` to Colima's
  socket, so Docker Desktop is never involved. The non-native architecture is
  built under QEMU `binfmt_misc` emulation.
- **The microVM can only boot on a Linux host with KVM.** Firecracker requires
  `/dev/kvm`; there is no macOS backend. The Mac produces artifacts; a Linux
  machine (cloud VM with nested virt, or bare metal) boots them.
- **Both `x86_64` and `aarch64` are supported**, parameterized by `--arch`.
- **Rootfs base is Alpine Linux with OpenRC** — small, fast-booting, and Docker
  / OpenSSH / git / Node.js are all first-class apk packages.
- **Kernel strategy: prebuilt-first.** Firecracker publishes CI guest kernels.
  The 6.1 line already enables everything Docker *requires* for single-host use
  (overlayfs, bridge/veth, netfilter NAT, all cgroup controllers, namespaces).
  A compiled `vmlinux` cannot be modified after the fact, so the build gates the
  prebuilt kernel's published config through Docker's `check-config.sh`; if a
  must-have option is missing — or the user passes `--kernel build` — it falls
  back to compiling from source with the missing options appended. See
  [§5](#5-kernel).

---

## 2. Repository layout

Everything except the documentation lives under `microvm-init/`:

```
kata/
├── docs/
│   └── microvm_init.md                 # this document
└── microvm-init/
    ├── build.sh                        # top-level orchestrator (runs on the host, drives Docker)
    ├── builder/
    │   └── Dockerfile                  # builder image: alpine + e2fsprogs, node, curl, …
    ├── rootfs/
    │   ├── make-rootfs.sh              # runs INSIDE the builder: assemble rootfs + mke2fs -d
    │   ├── packages.txt                # apk package list
    │   └── overlay/                    # files copied verbatim into the rootfs
    │       └── etc/
    │           ├── ssh/sshd_config.d/10-microvm.conf
    │           ├── profile.d/claude.sh
    │           └── local.d/10-firstboot.start
    ├── kernel/
    │   ├── get-prebuilt.sh             # download CI vmlinux + check-config gate
    │   ├── build-kernel.sh             # fallback: cross-compile from kernel.org
    │   └── docker-extra.config         # CONFIG_ fragment appended to the Firecracker config
    ├── firecracker/
    │   └── vm-config.template.json     # rendered to out/<arch>/vm-config.json
    └── out/
        ├── x86_64/   { vmlinux, rootfs.ext4, vm-config.json }
        └── aarch64/  { vmlinux, rootfs.ext4, vm-config.json }
```

Paths in the sections below are relative to `microvm-init/`. `build.sh` does a
`cd "$(dirname "$0")"` on startup, so it can be invoked from anywhere (e.g.
`./microvm-init/build.sh` from the repo root) and all relative paths — including
the default `--out ./out` — resolve inside `microvm-init/`.

---

## 3. `build.sh` — host-side orchestrator

### 3.1 Interface

```
build.sh [options]
  --arch <x86_64|aarch64|both>    default: both
  --out <dir>                     default: ./out
  --ssh-pubkey <path>             default: ~/.ssh/id_ed25519.pub
  --extra-pkgs "<list>"           appended to packages.txt
```

Everything else is a **fixed default**, defined as constants at the top of the
script (edit there if ever needed):

| Constant | Value | Meaning |
|---|---|---|
| `ROOTFS_SIZE` | `800M` | ext4 image size — ~180 MB headroom over the ~600 MB content (see §4.2); grow per-VM via [§4.5](#45-resizing-the-rootfs-after-build) |
| `GUEST_HOSTNAME` | `environment` | guest hostname |
| `ROOT_PASSWORD` | *(empty)* | passwordless root on the serial console; SSH stays key-only |
| `KERNEL` | `auto` | prebuilt CI kernel + check-config gate; source build only on gate failure (set `build` to force a source build) |
| `KERNEL_VERSION` | `6.1` | Firecracker CI kernel line |
| `CI_VERSION` | `auto` | newest `firecracker-ci/vX.Y` discovered in S3 |
| `ALPINE_VERSION` | `3.21` | rootfs base |
| `CLAUDE_VERSION` | `latest` | `@anthropic-ai/claude-code` npm version |

QEMU binfmt handlers are always registered (idempotent, required for the
non-native arch).

Responsibilities:

1. Validate Docker is available; register QEMU binfmt handlers so the
   non-native arch can run under emulation.
2. Build the builder image once per target arch via `docker build --platform`.
3. For each requested arch, run `rootfs/make-rootfs.sh` inside a
   **target-platform** container with `out/<arch>` bind-mounted.
4. Obtain the kernel (prebuilt download + gate, or source build).
5. Render `firecracker/vm-config.template.json` → `out/<arch>/vm-config.json`
   with arch-specific boot args and paths.

### 3.2 Script

```bash
#!/usr/bin/env bash
# build.sh — build Firecracker guest kernel + Alpine rootfs (docker/git/ssh/claude).
set -euo pipefail
cd "$(dirname "$0")"

# --- fixed defaults (edit here if ever needed) --------------------------------
ROOTFS_SIZE=800M            # ~180 MB headroom over current content; grow per-VM (§4.5)
GUEST_HOSTNAME=environment
ROOT_PASSWORD=""            # empty => passwordless root on serial console
KERNEL=auto                 # auto | prebuilt | build
KERNEL_VERSION=6.1
CI_VERSION=auto
ALPINE_VERSION=3.21
CLAUDE_VERSION=latest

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
```

### 3.3 Builder image — `builder/Dockerfile`

One small image, built per target platform via `--platform`. It uses plain
`docker run` with bind mounts rather than buildx, because the job is to *emit
files* (a multi-GB ext4) onto the host, which BuildKit is awkward for.

```dockerfile
ARG ALPINE_VERSION=3.21
FROM alpine:${ALPINE_VERSION}
# e2fsprogs       -> mke2fs -d (populate ext4 from a directory, no loop device)
# nodejs/npm      -> install Claude Code into the rootfs (builder == target platform)
# openssl         -> password hashing
RUN apk add --no-cache \
    bash curl wget xz tar coreutils \
    e2fsprogs e2fsprogs-extra util-linux \
    nodejs npm openssl
```

---

## 4. Rootfs build — `rootfs/make-rootfs.sh`

Runs **inside the target-platform builder container**. Because the container
platform matches the target arch (natively or under QEMU emulation), `apk`
resolves the correct architecture automatically and any platform-specific npm
artifacts fetched for Claude Code are correct for the guest.

### 4.1 Package list — `rootfs/packages.txt`

```
# --- init / base ---
alpine-base
openrc
busybox-openrc
util-linux            # agetty, blkid, mount
e2fsprogs             # fsck / resize2fs inside the guest
# --- networking ---
iproute2
iptables              # dockerd needs the userspace binaries even with built-in kernel netfilter
ip6tables
ca-certificates
curl
# --- requested tooling ---
git
openssh
openssh-openrc        # /etc/init.d/sshd
bash
tzdata
# --- docker ---
docker                # meta pkg -> docker-engine + docker-cli + containerd + runc (community repo)
docker-cli
docker-openrc         # /etc/init.d/docker
containerd
# --- Claude Code runtime deps ---
nodejs                # Claude Code is a Node CLI
npm
ripgrep               # musl-native rg; Claude Code's bundled rg is glibc-linked
libstdc++             # native-addon / native-installer support on musl
libgcc
gcompat               # glibc shim, in case the native installer is used instead of npm
```

Notes:
- Docker lives in Alpine's **community** repository — the repositories file
  written below enables it.
- `iptables` userspace is required: dockerd shells out to it to program NAT
  rules even though the kernel side is compiled in.

### 4.2 Script

```bash
#!/usr/bin/env bash
# make-rootfs.sh — assemble an Alpine rootfs and pack it into rootfs.ext4.
# Runs inside the target-platform builder container. No --privileged needed.
set -euo pipefail

: "${ARCH:?}" "${ROOTFS_SIZE:=800M}" "${GUEST_HOSTNAME:=environment}"
: "${ALPINE_VERSION:=3.21}" "${CLAUDE_VERSION:=latest}"
ROOT=/tmp/rootfs
mkdir -p "$ROOT"

# ---- 1. apk config inside the rootfs (apk --root reads these; guest keeps them) ----
mkdir -p "$ROOT/etc/apk/keys"
cp /etc/apk/keys/* "$ROOT/etc/apk/keys/"
printf 'https://dl-cdn.alpinelinux.org/alpine/v%s/main\nhttps://dl-cdn.alpinelinux.org/alpine/v%s/community\n' \
  "$ALPINE_VERSION" "$ALPINE_VERSION" > "$ROOT/etc/apk/repositories"

# ---- 2. install all packages into the rootfs directory -----------------------
PKGS=$(grep -vE '^[[:space:]]*(#|$)' /work/packages.txt | sed 's/#.*//')
# shellcheck disable=SC2086
apk add --root "$ROOT" --initdb --no-cache $PKGS ${EXTRA_PKGS:-}

# ---- 3. enable OpenRC services (symlinks; no booted system required) ---------
add_svc() { mkdir -p "$ROOT/etc/runlevels/$2"; ln -sf "/etc/init.d/$1" "$ROOT/etc/runlevels/$2/$1"; }
add_svc devfs      sysinit
add_svc procfs     sysinit
add_svc sysfs      sysinit
add_svc cgroups    sysinit     # mount /sys/fs/cgroup before docker starts
add_svc bootmisc   boot
add_svc hostname   boot
add_svc modules    boot
add_svc sshd       default
add_svc docker     default
add_svc kata-agent default     # exec endpoint for kata-server (vsock)
add_svc local      default     # runs /etc/local.d/*.start (first-boot tasks)

# cgroup v2 (unified) — what modern docker/runc expect. Delete-then-append: idempotent.
sed -i '/rc_cgroup_mode=/d' "$ROOT/etc/rc.conf"
echo 'rc_cgroup_mode="unified"' >> "$ROOT/etc/rc.conf"

# ---- 4. serial console login --------------------------------------------------
if [ "$ARCH" = x86_64 ]; then CONSOLE=ttyS0; else CONSOLE=ttyAMA0; fi
cat > "$ROOT/etc/inittab" <<EOF
::sysinit:/sbin/openrc sysinit
::sysinit:/sbin/openrc boot
::wait:/sbin/openrc default
${CONSOLE}::respawn:/sbin/getty -L 115200 ${CONSOLE} vt100
::ctrlaltdel:/sbin/reboot
::shutdown:/sbin/openrc shutdown
EOF
grep -qx "$CONSOLE" "$ROOT/etc/securetty" 2>/dev/null || echo "$CONSOLE" >> "$ROOT/etc/securetty"

# ---- 5. root account ----------------------------------------------------------
if [ -n "${ROOT_PASSWORD:-}" ]; then
  HASH=$(openssl passwd -6 "$ROOT_PASSWORD")
  sed -i "s|^root:[^:]*:|root:${HASH}:|" "$ROOT/etc/shadow"
else
  sed -i 's|^root:[^:]*:|root::|' "$ROOT/etc/shadow"   # passwordless serial login
fi

# ---- 6. ssh -------------------------------------------------------------------
mkdir -p "$ROOT/root/.ssh"; chmod 700 "$ROOT/root/.ssh"
cp /ssh_key.pub "$ROOT/root/.ssh/authorized_keys"; chmod 600 "$ROOT/root/.ssh/authorized_keys"
# overlay provides etc/ssh/sshd_config.d/10-microvm.conf (key-only auth); make sure
# the stock sshd_config actually includes the drop-in dir (first match wins in sshd).
grep -q 'sshd_config\.d' "$ROOT/etc/ssh/sshd_config" \
  || sed -i '1i Include /etc/ssh/sshd_config.d/*.conf' "$ROOT/etc/ssh/sshd_config"
# Host keys are generated on first boot (local.d) so they are unique per VM.

# ---- 7. network identity -------------------------------------------------------
echo "$GUEST_HOSTNAME" > "$ROOT/etc/hostname"
printf 'nameserver 8.8.8.8\nnameserver 1.1.1.1\n' > "$ROOT/etc/resolv.conf"
# eth0 itself is configured by the kernel ip= boot argument — no distro scripts.

# ---- 8. Claude Code -------------------------------------------------------------
# Builder platform == target platform, so npm fetches correct platform artifacts.
# --prefix installs directly into the image; avoids chroot (no extra capabilities).
npm install -g --prefix "$ROOT/usr/local" "@anthropic-ai/claude-code@${CLAUDE_VERSION}"
# (alternative: chroot "$ROOT" npm install -g ... — works under binfmt, needs CAP_SYS_CHROOT)

# ---- 8b. kata guest agent (exec over vsock; cross-compiled by build.sh) ----------
install -m 755 /out/kata-agent "$ROOT/usr/local/bin/kata-agent"

# ---- 9. overlay + fstab ----------------------------------------------------------
cp -a /work/overlay/. "$ROOT/"
chmod +x "$ROOT/etc/local.d/"*.start "$ROOT/etc/init.d/kata-agent"
cat > "$ROOT/etc/fstab" <<'EOF'
/dev/vda  /     ext4   rw,relatime  0 1
proc      /proc proc   defaults     0 0
EOF

# ---- 10. pack into ext4 — no loop device, no root, mke2fs populates from dir ----
# -m 0: no reserved blocks (the guest runs as root; reserve would hide headroom).
mke2fs -F -L rootfs -t ext4 -m 0 -d "$ROOT" /out/rootfs.ext4 "$ROOTFS_SIZE"
echo "rootfs.ext4 written ($ROOTFS_SIZE)"
```

**Measured footprint** (Alpine 3.21, aarch64, 2026-06): the full package set
installs to **~370 MB**, and the Claude Code npm package adds **~227 MB**
(`/usr/local/lib/node_modules`) — **~597 MB of content**. The fixed `800M`
image therefore leaves **~180 MB of free space** after ext4 metadata. x86_64 is
within a few percent. Content drifts with package versions; if a build ever
overflows 800 MB, `mke2fs -d` fails loudly — bump `ROOTFS_SIZE` in `build.sh`.

> **⚠️ ~180 MB headroom is bootstrap headroom, not a working disk.** It absorbs
> first-boot writes (SSH host keys, logs) and a couple of small `docker pull`s,
> but real workloads — larger images, `apk add`, npm installs, Claude Code
> session data — will exhaust it quickly. The intended workflow is to **grow
> the image per-VM before boot** (`truncate -s 8G rootfs.ext4`; sparse, costs
> nothing until written) and let the first-boot `resize2fs /dev/vda` expand
> into it — see [§4.5](#45-resizing-the-rootfs-after-build). The shipped
> artifact stays minimal; each VM decides its own disk budget.

### 4.3 Overlay files — `rootfs/overlay/`

**`etc/ssh/sshd_config.d/10-microvm.conf`** — key-only root SSH:

```
PermitRootLogin prohibit-password
PubkeyAuthentication yes
PasswordAuthentication no
UsePAM no
```

**`etc/profile.d/claude.sh`** — musl wiring for Claude Code:

```sh
# Claude Code on Alpine: the bundled ripgrep is glibc-linked; use the apk one.
export USE_BUILTIN_RIPGREP=0
# Authentication is NOT baked into the image. Provide a key at runtime:
#   export ANTHROPIC_API_KEY=sk-ant-...      (or run `claude login`)
```

**`etc/local.d/10-firstboot.start`** — one-time setup on first boot:

```sh
#!/bin/sh
# Generate unique SSH host keys on first boot (not baked into the image).
ssh-keygen -A
# Grow the filesystem if the backing image was resized after build.
resize2fs /dev/vda 2>/dev/null || true
```

(Mark executable in the overlay: `chmod +x`.)

**`etc/init.d/kata-agent`** — OpenRC service for the kata guest agent
(`microvm-init/agent/`, a Go binary cross-compiled by `build.sh` and
installed at `/usr/local/bin/kata-agent`). It listens on **AF_VSOCK port
1024** and is how `kata exec` runs commands in the guest — buffered
one-shots, or live streamed sessions with an optional PTY (`kata exec -it
… -- claude`) — no SSH, no guest networking; `supervise-daemon` restarts
it if it dies. The wire contract lives in
[environments.md §5](environments.md). The kernel side
(`CONFIG_VSOCKETS`/`CONFIG_VIRTIO_VSOCKETS`) is in the Firecracker CI base
config and gated as a must-have by `get-prebuilt.sh`.

### 4.4 Why this approach

| Decision | Rationale |
|---|---|
| `apk add --root --initdb` | One-shot, reproducible, fully controlled rootfs; no leftover container layers (vs. `docker export` of a configured container, the documented alternative). |
| Runlevel symlinks instead of `rc-update add` | `rc-update` may warn/fail outside a booted OpenRC system; the symlinks are all it creates anyway. |
| `rc_cgroup_mode="unified"` + `cgroups` at sysinit | Docker/runc on current Alpine expect cgroup v2 mounted before dockerd starts. |
| `npm install -g --prefix "$ROOT/usr/local"` | Installs Claude Code straight into the image without chroot (no extra container capabilities). The guest's `/usr/bin/node` (apk) runs it. |
| `mke2fs -d` | e2fsprogs ≥1.43 populates a new ext4 from a directory — **no loop devices, no `--privileged`**, which macOS container runtimes can't reliably provide. The privileged alternative (`truncate` + `mount -o loop` + `cp -a`) is documented but not used. |
| Host keys at first boot | Baking `ssh-keygen -A` output into the image would give every VM identical host keys. |
| No credentials in the image | `ANTHROPIC_API_KEY` / `claude login` is runtime configuration on the booted guest — interactively via SSH, or injected per-command by `kata exec --env` (process-tree-only, never on disk). |

### 4.5 Resizing the rootfs after build

The image is attached as the **whole block device** (`/dev/vda`, no partition
table), so resizing is just the file + the filesystem — no partition surgery.

**Grow (safe, common case).** With the VM powered off:

```bash
truncate -s 8G out/x86_64/rootfs.ext4    # grow the backing file (sparse — no real disk used yet)
```

Then either let the guest do the rest — the first-boot script
(`/etc/local.d/10-firstboot.start`) runs `resize2fs /dev/vda` on every boot, a
no-op unless the device grew — or expand it offline in the builder container:

```bash
docker run --rm -v "$PWD/out/x86_64:/out" microvm-builder:x86_64 \
  sh -c 'e2fsck -fy /out/rootfs.ext4 && resize2fs /out/rootfs.ext4'
```

**Shrink (possible, but offline-only and riskier).** `resize2fs` can shrink an
unmounted ext4 (`e2fsck -fy` first, then `resize2fs rootfs.ext4 700M`, then
`truncate` the file down to match). Never shrink below used space; prefer
rebuilding with a smaller `ROOTFS_SIZE` instead.

Never resize while the VM is running — the guest has the filesystem mounted rw.

---

## 5. Kernel

### 5.1 Default path: prebuilt CI kernel — `kernel/get-prebuilt.sh`

Firecracker publishes guest kernels in the public S3 bucket `spec.ccfc.min`
under `firecracker-ci/<vX.Y>/<arch>/vmlinux-<version>`. Both arches are served
as uncompressed images (x86_64: ELF `vmlinux`; aarch64: raw `Image`) — exactly
what Firecracker requires (no `bzImage`, no `Image.gz`).

The script then validates the kernel's **published config**
(`resources/guest_configs/microvm-kernel-ci-<arch>-<ver>.config` in the
firecracker repo — the config the CI binary was built from) against Docker's
requirements using moby's `check-config.sh`, with a two-tier gate:

- **Must-have (fatal, exit 3 → triggers source build under `KERNEL=auto`):**
  `OVERLAY_FS BRIDGE VETH BRIDGE_NETFILTER NETFILTER NF_NAT IP_NF_IPTABLES
  IP_NF_FILTER IP_NF_NAT IP_NF_TARGET_MASQUERADE NF_NAT_MASQUERADE
  NETFILTER_XT_MATCH_ADDRTYPE NETFILTER_XT_MATCH_CONNTRACK NAMESPACES NET_NS
  PID_NS IPC_NS UTS_NS USER_NS CGROUPS CGROUP_DEVICE MEMCG CGROUP_PIDS
  BLK_CGROUP KEYS POSIX_MQUEUE SECCOMP EXT4_FS`
- **Warn-only (logged, not fatal):** `VXLAN NET_CLS_CGROUP DUMMY` (both arches)
  plus `NETFILTER_XT_MARK IP_NF_RAW` (aarch64 6.1). These matter only for
  Docker Swarm / overlay networking and traffic classification.

As of the 6.1 config line, **the must-have set passes** — the default build
downloads the prebuilt kernel and never compiles anything.

```bash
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

MUST_HAVE="OVERLAY_FS BRIDGE VETH BRIDGE_NETFILTER NETFILTER NF_NAT IP_NF_IPTABLES
IP_NF_FILTER IP_NF_NAT IP_NF_TARGET_MASQUERADE NF_NAT_MASQUERADE
NETFILTER_XT_MATCH_ADDRTYPE NETFILTER_XT_MATCH_CONNTRACK NAMESPACES NET_NS
PID_NS IPC_NS UTS_NS USER_NS CGROUPS CGROUP_DEVICE MEMCG CGROUP_PIDS BLK_CGROUP
KEYS POSIX_MQUEUE SECCOMP EXT4_FS"
MISSING=""
for OPT in $MUST_HAVE; do
  grep -qE "^CONFIG_${OPT}=(y|m)$" "/tmp/$CFG" || MISSING="$MISSING $OPT"
done
if [ -n "$MISSING" ]; then
  echo "MUST-HAVE configs missing from prebuilt kernel:$MISSING" >&2
  exit 3
fi
echo "prebuilt kernel passes the Docker must-have gate (see check-config.log for warnings)"
```

### 5.2 Fallback: source build — `kernel/build-kernel.sh`

Triggered by setting `KERNEL=build` at the top of `build.sh`, or automatically
when the gate fails. Uses **true
cross-compilation** in a *native-arch* Debian container (`ARCH=` +
`CROSS_COMPILE=`) rather than emulating the target — a kernel compile under
QEMU emulation is 5–15× slower.

```bash
#!/usr/bin/env bash
# build-kernel.sh <arch> <kernel-line> <outdir> — cross-compile an uncompressed guest kernel.
set -euo pipefail
A=${1:?} KLINE=${2:-6.1} OUTDIR=${3:?}
cd "$(dirname "$0")/.."                                  # microvm-init/
case "$OUTDIR" in /*) ;; *) OUTDIR=$PWD/$OUTDIR ;; esac  # docker -v needs absolute paths
mkdir -p "$OUTDIR"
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
```

### 5.3 Config fragment — `kernel/docker-extra.config`

Appended before `make olddefconfig`. Covers everything `check-config.sh` flags
on the Firecracker configs (belt-and-suspenders: most are already `=y` on 6.1,
but this also repairs the thinner 5.10 line):

```
# Docker overlay-network driver (Swarm / multi-host)
CONFIG_VXLAN=y
CONFIG_BRIDGE_VLAN_FILTERING=y
CONFIG_NET_CLS_CGROUP=y
CONFIG_CGROUP_NET_PRIO=y
CONFIG_DUMMY=y
CONFIG_MACVLAN=y
CONFIG_IPVLAN=y
# netfilter extras flagged on aarch64 6.1
CONFIG_NETFILTER_XT_MARK=y
CONFIG_IP_NF_RAW=y
CONFIG_IP_NF_MANGLE=y
CONFIG_IP6_NF_FILTER=y
CONFIG_IP6_NF_MANGLE=y
CONFIG_IP6_NF_TARGET_MASQUERADE=y
CONFIG_IP6_NF_RAW=y
CONFIG_IP6_NF_NAT=y
# encrypted overlay networks (optional)
CONFIG_XFRM=y
CONFIG_XFRM_USER=y
CONFIG_INET_ESP=y
CONFIG_CRYPTO_GCM=y
CONFIG_CRYPTO_SEQIV=y
CONFIG_CRYPTO_GHASH=y
# storage (explicit even though already on)
CONFIG_OVERLAY_FS=y
CONFIG_EXT4_FS=y
CONFIG_BLK_DEV_THROTTLING=y
# embed the config in the binary so future gates can read it via extract-ikconfig
CONFIG_IKCONFIG=y
CONFIG_IKCONFIG_PROC=y
```

### 5.4 The tradeoff, explicitly

- On the prebuilt 6.1 kernel: `docker run hello-world`, port publishing
  (`-p`), bridge networking, and docker compose **all work**. What does *not*
  work is `docker network create -d overlay` (Swarm) — no `VXLAN`.
- `KERNEL_VERSION=5.10` has thinner coverage and is more likely to trip the
  must-have gate → automatic source build under `KERNEL=auto`.
- Recommendation: keep the defaults (`auto` + `6.1`). Set `KERNEL=build` only
  if you need overlay networking or a warning-free `check-config.sh`.

---

## 6. Networking

### 6.1 Guest side (baked into boot args — part of the build)

The kernel's built-in IP autoconfiguration brings up `eth0` before userspace,
with no distro network scripts:

```
ip=172.16.0.2::172.16.0.1:255.255.255.0::eth0:off
   └─guest IP   └─gateway   └─netmask        └─static (no DHCP)
```

DNS comes from the static `/etc/resolv.conf` baked into the image. (The
alternative — OpenRC `networking` + `/etc/network/interfaces` — is unnecessary
for a single interface and adds a boot-time dependency.)

### 6.2 Host side (runtime on the Linux host — NOT part of the build)

Before launching Firecracker, on the Linux+KVM host:

```bash
TAP=tap0
sudo ip tuntap add dev $TAP mode tap
sudo ip addr add 172.16.0.1/24 dev $TAP
sudo ip link set $TAP up

# Internet for the guest (docker pull, apk, Claude API):
sudo sysctl -w net.ipv4.ip_forward=1
HOST_IF=$(ip route show default | awk '{print $5; exit}')
sudo iptables -t nat -A POSTROUTING -o "$HOST_IF" -j MASQUERADE
sudo iptables -A FORWARD -i $TAP -o "$HOST_IF" -j ACCEPT
sudo iptables -A FORWARD -i "$HOST_IF" -o $TAP -m state --state RELATED,ESTABLISHED -j ACCEPT
```

Then: `ssh -i <privkey> root@172.16.0.2`.

---

## 7. Firecracker VM config — `firecracker/vm-config.template.json`

`build.sh` substitutes `@KERNEL@`, `@ROOTFS@`, and `@BOOT_ARGS@` per arch:

```json
{
  "boot-source": {
    "kernel_image_path": "@KERNEL@",
    "boot_args": "@BOOT_ARGS@"
  },
  "drives": [
    {
      "drive_id": "rootfs",
      "path_on_host": "@ROOTFS@",
      "is_root_device": true,
      "is_read_only": false
    }
  ],
  "network-interfaces": [
    {
      "iface_id": "eth0",
      "guest_mac": "06:00:AC:10:00:02",
      "host_dev_name": "tap0"
    }
  ],
  "machine-config": {
    "vcpu_count": 2,
    "mem_size_mib": 2048,
    "smt": false
  }
}
```

Rendered boot args:

- **x86_64:** `console=ttyS0 reboot=k panic=1 pci=off i8042.noaux i8042.nomux
  i8042.nopnp i8042.dumbkbd root=/dev/vda rw
  ip=172.16.0.2::172.16.0.1:255.255.255.0::eth0:off`
- **aarch64:** `keep_bootcon console=ttyAMA0 reboot=k panic=1 root=/dev/vda rw
  ip=172.16.0.2::172.16.0.1:255.255.255.0::eth0:off`

`mem_size_mib` is deliberately generous (2048): dockerd + containerd + a
container + Claude Code is too much for a 128 MiB demo microVM.

Launch:

```bash
firecracker --api-sock /tmp/fc.sock --config-file out/x86_64/vm-config.json
```

---

## 8. Verification

### 8.1 On the build machine (macOS — no boot possible)

```bash
cd microvm-init
file out/x86_64/vmlinux        # ELF 64-bit LSB executable, x86-64 (uncompressed)
file out/aarch64/vmlinux       # Linux kernel ARM64 boot executable Image (uncompressed)
file out/x86_64/rootfs.ext4    # Linux rev 1.0 ext4 filesystem data
dumpe2fs -h out/x86_64/rootfs.ext4            # sane size / inode counts
grep -E 'missing|enabled' out/x86_64/check-config.log   # must-haves all enabled

# Inspect the image without mounting it:
debugfs -R "ls /usr/bin"       out/x86_64/rootfs.ext4 | grep -E 'docker|git|node|rg'
debugfs -R "ls /usr/sbin"      out/x86_64/rootfs.ext4 | grep sshd
debugfs -R "ls /usr/local/bin" out/x86_64/rootfs.ext4 | grep claude
debugfs -R "ls /etc/runlevels/default" out/x86_64/rootfs.ext4   # docker, sshd, local
```

### 8.2 On a Linux + KVM host (the real boot test)

1. `ls -l /dev/kvm` — confirm KVM access.
2. Grow the 800 MB image so the Docker tests have disk to work with
   (`truncate -s 8G rootfs.ext4` — first boot auto-expands, see
   [§4.5](#45-resizing-the-rootfs-after-build)).
3. Set up the tap device + NAT ([§6.2](#62-host-side-runtime-on-the-linux-host--not-part-of-the-build)).
4. `firecracker --api-sock /tmp/fc.sock --config-file vm-config.json` — watch
   the serial console; expect OpenRC service startup and a login prompt.
5. **Serial login** as `root` — validates getty/`securetty`/inittab.
6. In the guest:
   ```sh
   git --version
   rc-service docker status
   docker run hello-world          # overlay2 + bridge + NAT + cgroups
   docker run -d -p 8080:80 nginx && wget -qO- localhost:8080   # iptables DNAT
   claude --version                # Node + musl ripgrep wiring
   export ANTHROPIC_API_KEY=sk-ant-...   # runtime credential — never baked in
   claude -p 'say hi'              # end-to-end API reachability
   ```
7. From the host:
   ```sh
   ssh -i <privkey> root@172.16.0.2 'docker info && git --version && claude --version'
   ```
8. Guest internet: `docker pull alpine` and `apk update` — validates MASQUERADE
   + DNS.

### 8.3 Failure-mode checklist

| Symptom | Likely cause |
|---|---|
| `docker run` fails with cgroup errors | `rc_cgroup_mode` not `unified`, or `cgroups` service not in `sysinit` |
| dockerd can't program iptables | `iptables` apk package missing, or kernel netfilter target missing → rebuild with `KERNEL=build` |
| No login prompt on serial console | getty line for the wrong console (`ttyS0` vs `ttyAMA0`), or console missing from `/etc/securetty` |
| SSH connection refused | host keys absent (first-boot `ssh-keygen -A` didn't run — check `local` service), or sshd not in `default` runlevel |
| SSH unreachable | tap/NAT not set up on host, or `ip=` boot-arg mismatch |
| `claude` exits with ripgrep/ENOENT errors | `USE_BUILTIN_RIPGREP=0` not exported (check `/etc/profile.d/claude.sh`) or `ripgrep` apk package missing |
| `claude` can't authenticate | expected: set `ANTHROPIC_API_KEY` or run `claude login` — credentials are never in the image |
| `docker network create -d overlay` fails | prebuilt kernel lacks `VXLAN` — rebuild with `KERNEL=build` |

---

## 9. References

- [Firecracker: rootfs and kernel setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/rootfs-and-kernel-setup.md)
- [Firecracker: getting started](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md)
- [Firecracker guest kernel configs](https://github.com/firecracker-microvm/firecracker/tree/main/resources/guest_configs)
- [moby `check-config.sh`](https://raw.githubusercontent.com/moby/moby/master/contrib/check-config.sh)
- [Alpine wiki: Docker](https://wiki.alpinelinux.org/wiki/Docker)
- [Alpine wiki: OpenRC](https://wiki.alpinelinux.org/wiki/OpenRC)
- [alpine-make-rootfs](https://github.com/alpinelinux/alpine-make-rootfs) (prior art for `apk --root` rootfs assembly)
