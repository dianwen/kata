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

# ---- 7. network identity --------------------------------------------------------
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
