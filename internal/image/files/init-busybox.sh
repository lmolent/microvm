#!/bin/busybox sh
# microvm busybox init: mounts, 9p workspace + bootstrap keys, sshd, VPN, getty.
# Used when init=busybox (kernel cmdline: init=/init).

exec >/dev/console 2>&1
export PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin

mount -t proc     proc /proc     2>/dev/null
mount -t sysfs    sys  /sys      2>/dev/null
mount -t devtmpfs dev  /dev      2>/dev/null
mkdir -p /dev/pts /run /tmp /var /workspace
mount -t devpts devpts /dev/pts  2>/dev/null
mount -t tmpfs  tmpfs /run       2>/dev/null
mount -t tmpfs  tmpfs /tmp       2>/dev/null

echo microvm >/proc/sys/kernel/hostname 2>/dev/null

# --- hostname resolution ---
# /etc/hosts cannot be baked into the image (podman mounts it during build, so
# writes there do not persist) and slim bases ship without one. Ensure
# localhost and the guest hostname resolve (sudo/sshd warn otherwise).
touch /etc/hosts
grep -q "127.0.0.1.*localhost" /etc/hosts 2>/dev/null || \
  echo "127.0.0.1 localhost" >>/etc/hosts
grep -q " microvm" /etc/hosts 2>/dev/null || \
  echo "127.0.0.1 microvm" >>/etc/hosts

# --- network (QEMU user-mode/slirp) ---
# busybox udhcpc applies the lease through the helper script baked into the
# image (/usr/share/udhcpc/default.script). If DHCP fails entirely, fall back
# to the QEMU slirp static defaults (10.0.2.15/24, gw 10.0.2.2, dns 10.0.2.3).
busybox ifconfig eth0 up 2>/dev/null
if [ -x /usr/share/udhcpc/default.script ]; then
  busybox udhcpc -i eth0 -q -t 5 -n -s /usr/share/udhcpc/default.script 2>/dev/null
else
  busybox udhcpc -i eth0 -q -t 5 -n 2>/dev/null
fi
if busybox ip -4 addr show dev eth0 2>/dev/null | busybox grep -q 'inet '; then
  echo "[init] network: DHCP ok"
else
  echo "[init] no DHCP address on eth0, using static 10.0.2.15 (slirp)"
  busybox ifconfig eth0 10.0.2.15 netmask 255.255.255.0 up 2>/dev/null
  busybox route add default gw 10.0.2.2 2>/dev/null
  echo "nameserver 10.0.2.3" >/etc/resolv.conf
fi

[ -f /etc/microvm/user ] && GUEST=$(cat /etc/microvm/user) || GUEST=guest

# --- shared workspace (RW 9p) ---
if busybox mount -t 9p -o trans=virtio,version=9p2000.L,rw hostshare /workspace 2>/dev/null; then
  echo "[init] /workspace mounted RW (9p)"
else
  echo "[init] WARNING: 9p workspace mount failed (no shared dir configured?)"
fi

# --- runtime ssh key bootstrap (RO 9p, optional) ---
mkdir -p /bootstrap
if busybox mount -t 9p -o trans=virtio,version=9p2000.L,ro hostbootstrap /bootstrap 2>/dev/null; then
  if ls /bootstrap/*.pub >/dev/null 2>&1; then
    SSHD="/home/$GUEST/.ssh"
    mkdir -p "$SSHD"
    for k in /bootstrap/*.pub; do
      grep -qxF "$(cat "$k")" "$SSHD/authorized_keys" 2>/dev/null || \
        echo "$(cat "$k")" >>"$SSHD/authorized_keys"
    done
    chmod 700 "$SSHD"; chmod 600 "$SSHD/authorized_keys"
    echo "[init] bootstrap ssh keys installed"
  fi
fi

# --- runtime dirs (the image itself is root-owned; /var/run is tmpfs) ---
mkdir -p /var/empty /var/run/sshd 2>/dev/null

# --- fix guest home/.ssh ownership (sshd StrictModes requires home, .ssh and
# authorized_keys owned by the user or root) ---
if [ -n "$GUEST" ] && [ -d "/home/$GUEST" ]; then
  GUEST_UID=$(id -u "$GUEST" 2>/dev/null)
  GUEST_GID=$(id -g "$GUEST" 2>/dev/null)
  if [ -n "$GUEST_UID" ]; then
    chown -R "$GUEST_UID:$GUEST_GID" "/home/$GUEST" 2>/dev/null
    chmod 755 "/home/$GUEST" 2>/dev/null
    if [ -d "/home/$GUEST/.ssh" ]; then
      chmod 700 "/home/$GUEST/.ssh" 2>/dev/null
      [ -f "/home/$GUEST/.ssh/authorized_keys" ] && \
        chmod 600 "/home/$GUEST/.ssh/authorized_keys" 2>/dev/null
    fi
  fi
fi

# --- XDG_RUNTIME_DIR for the guest user -------------------------------------
# busybox guests have no logind/pam to create /run/user/<uid>. waypipe (GUI
# display forwarding) needs XDG_RUNTIME_DIR for its runtime socket. Create the
# directory; `microvm gui` points waypipe at it via XDG_RUNTIME_DIR.
if [ -n "$GUEST" ]; then
  GUEST_UID=$(id -u "$GUEST" 2>/dev/null)
  if [ -n "$GUEST_UID" ]; then
    mkdir -p "/run/user/$GUEST_UID"
    chown "$GUEST_UID:$GUEST_UID" "/run/user/$GUEST_UID"
    chmod 700 "/run/user/$GUEST_UID"
  fi
fi

# --- sshd ---
if command -v ssh-keygen >/dev/null 2>&1; then
  ssh-keygen -A >/dev/null 2>&1
fi
if [ -x /usr/sbin/sshd ]; then
  if /usr/sbin/sshd 2>/tmp/sshd-err.log; then
    echo "[init] sshd started (user: $GUEST)"
  else
    echo "[init] WARNING: sshd failed to start:"
    sed 's/^/[init] sshd: /' /tmp/sshd-err.log 2>/dev/null
  fi
else
  echo "[init] WARNING: /usr/sbin/sshd not found"
fi

# --- VPN autostart ---
if [ -x /usr/local/sbin/microvm-net-start ]; then
  /usr/local/sbin/microvm-net-start >/dev/console 2>&1 &
fi

# --- ACPI power button handler (clean shutdown on QMP system_powerdown) ---
if [ -x /usr/sbin/acpid ]; then
  if /usr/sbin/acpid 2>/dev/null; then
    echo "[init] acpid started (power button -> clean shutdown)"
  else
    echo "[init] WARNING: acpid failed to start — 'microvm stop' will hard-kill qemu"
  fi
fi

# --- GUI: DRM + sound + vsock device access ---------------------------------
# busybox guests have no udev, so devtmpfs leaves /dev/dri/*, /dev/snd/* and
# /dev/vsock as root:root 600 — Mesa can't reach virtio-gpu (silent llvmpipe
# fallback, no virgl 3D), ALSA can't open the sound card ("cannot find card")
# and waypipe can't open the vsock transport. The guest is an isolated
# single-user microVM, so make these nodes accessible. No-op for headless VMs
# (no virtio-gpu / sound card / vsock → no such devices).
if [ -d /dev/dri ]; then
  chmod 666 /dev/dri/* 2>/dev/null || true
fi
if [ -d /dev/snd ]; then
  chmod 666 /dev/snd/* 2>/dev/null || true
fi
[ -e /dev/vsock ] && chmod 666 /dev/vsock 2>/dev/null || true

# --- GUI: per-VM headerbar tint (window_color) --------------------------------
# microvm passes the resolved CSS color of this VM (window_color config → a
# "microvm.window_color=..." kernel cmdline param). Seed the guest user's GTK
# stylesheet so CSD titlebars (headerbars) render tinted — the Qubes-style cue
# for which VM a window belongs to. Apps launched by the GUI user read this at
# startup. Written each boot from the cmdline value (per-VM, not baked, since
# the rootfs image is shared across instances). No-op without window_color.
_wc_color=$(busybox sed -n 's/.*microvm\.window_color=\([^ ]*\).*/\1/p' /proc/cmdline 2>/dev/null | busybox head -n1)
if [ -n "$_wc_color" ] && [ -n "$GUEST" ] && [ -d "/home/$GUEST" ]; then
  _wc_uid=$(id -u "$GUEST" 2>/dev/null)
  _wc_gid=$(id -g "$GUEST" 2>/dev/null)
  _gtk_dir="/home/$GUEST/.config/gtk-4.0"
  busybox mkdir -p "$_gtk_dir" 2>/dev/null || true
  printf 'headerbar {\n  background-color: %s;\n  background-image: none;\n}\n' "$_wc_color" >"$_gtk_dir/gtk.css"
  [ -n "$_wc_uid" ] && busybox chown -R "$_wc_uid:$_wc_gid" "/home/$GUEST/.config" 2>/dev/null || true
  echo "[init] window_color headerbar tint: $_wc_color"
fi

# --- serial console ---
busybox getty 115200 ttyS0 >/dev/console 2>&1 &

echo "MICROVM_READY init=busybox user=$GUEST"

# keep init alive
while :; do
  busybox sleep 3600
done
