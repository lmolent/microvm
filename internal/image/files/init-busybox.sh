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

# --- network (QEMU user-mode/slirp) ---
# busybox udhcpc needs a helper script to configure the interface; Debian's
# busybox-static ships without one, so udhcpc may obtain a lease but leave
# eth0 unconfigured. Verify an address actually landed and fall back to the
# QEMU slirp static defaults (10.0.2.15/24, gw 10.0.2.2, dns 10.0.2.3).
busybox ifconfig eth0 up 2>/dev/null
busybox udhcpc -i eth0 -q -t 5 -n 2>/dev/null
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

# --- fix ownership stripped by rootless mkfs (everything became the build
# user's uid). sshd StrictModes + general sanity need these root-owned. ---
chown root:root /home /etc/ssh /var/empty /var/run/sshd /usr/sbin/sshd 2>/dev/null
chmod 755 /home /etc/ssh 2>/dev/null
mkdir -p /var/empty /var/run/sshd
chown root:root /var/empty /var/run/sshd 2>/dev/null
chmod 755 /var/empty /var/run/sshd 2>/dev/null
# keep boot-critical + account files root-owned (guest user is uid-matched to
# the host user, so without this it would own them via the rootless mkfs)
chown root:root /init /etc/passwd /etc/shadow /etc/group \
  /usr/local/sbin/microvm-provision /usr/local/sbin/microvm-net-start 2>/dev/null
chmod 644 /etc/passwd /etc/group 2>/dev/null
chmod 640 /etc/shadow 2>/dev/null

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

# --- serial console ---
busybox getty 115200 ttyS0 >/dev/console 2>&1 &

echo "MICROVM_READY init=busybox user=$GUEST"

# keep init alive
while :; do
  busybox sleep 3600
done
