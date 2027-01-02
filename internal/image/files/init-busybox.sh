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

# Guest hostname follows the VM name (engine passes microvm.name= on the
# cmdline); fall back to "microvm" when absent or not a plain hostname.
HOSTNAME=microvm
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in
    microvm.name=*)
      _hn=${_a#microvm.name=}
      case "$_hn" in
        *[!A-Za-z0-9_-]*|"") ;;
        *) HOSTNAME=$_hn ;;
      esac
      ;;
  esac
done
echo "$HOSTNAME" >/proc/sys/kernel/hostname 2>/dev/null

# --- hostname resolution ---
# /etc/hosts cannot be baked into the image (podman mounts it during build, so
# writes there do not persist) and slim bases ship without one. Ensure
# localhost and the guest hostname resolve (sudo/sshd warn otherwise).
touch /etc/hosts
grep -q "127.0.0.1.*localhost" /etc/hosts 2>/dev/null || \
  echo "127.0.0.1 localhost" >>/etc/hosts
grep -q " $HOSTNAME" /etc/hosts 2>/dev/null || \
  echo "127.0.0.1 $HOSTNAME" >>/etc/hosts

# --- network (QEMU user-mode/slirp) ---
# busybox udhcpc applies the lease through the helper script baked into the
# image (/usr/share/udhcpc/default.script). If DHCP fails entirely, fall back
# to the QEMU slirp static defaults (10.0.2.15/24, gw 10.0.2.2, dns 10.0.2.3).
# loopback: nothing else brings it up under busybox init, and local servers
# (opencode's standalone server, etc.) fail to bind 127.0.0.1 without it.
busybox ifconfig lo up 2>/dev/null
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

# --- UID/GID remap to the host user ------------------------------------------
# The image bakes the guest user at a fixed uid (1000); the engine passes the
# real host uid/gid via the microvm.uid= kernel cmdline param so the guest user
# owns the RW 9p share (owner-match). passwd/group are only rewritten when the
# uid actually differs, so the common case (host uid 1000) is a cheap no-op and
# never triggers a recursive chown / qcow2 COW storm.
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in microvm.uid=*) _MU=${_a#microvm.uid=} ;; esac
done
if [ -n "${_MU:-}" ] && [ -n "$GUEST" ]; then
  TUID=${_MU%%:*}; TGID=${_MU##*:}
  [ "$TUID" = "$_MU" ] && TGID="$TUID"   # "microvm.uid=1001" with no gid
  CUID=$(id -u "$GUEST" 2>/dev/null || true)
  CGID=$(id -g "$GUEST" 2>/dev/null || true)
  if [ -n "$CUID" ] && { [ "$CUID" != "$TUID" ] || [ "$CGID" != "$TGID" ]; }; then
    busybox sed -i "s|^$GUEST:.*|$GUEST:x:$TUID:$TGID:$GUEST:/home/$GUEST:/bin/sh|" /etc/passwd 2>/dev/null
    busybox sed -i "s|^$GUEST:.*|$GUEST:x:$TGID:|" /etc/group 2>/dev/null
    echo "[init] remapped $GUEST uid $CUID->$TUID gid $CGID->$TGID"
  fi
fi

# --- guest sudo (guest_sudo: false drops the baked-in NOPASSWD drop-in) ---
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in microvm.guest_sudo=0) rm -f /etc/sudoers.d/90-microvm ;; esac
done

# --- online filesystem resize (per-VM disk: config grows the qcow2 overlay) ---
if command -v resize2fs >/dev/null 2>&1 && [ -b /dev/vda ]; then
  busybox resize2fs /dev/vda >/dev/null 2>&1 && echo "[init] resized rootfs to fill /dev/vda" || true
fi

# --- shared workspace (virtiofs preferred, 9p fallback; mode from cmdline) ---
SHARE_MODE=rw
SHARE_DRIVER=auto
# WS_DEST is the guest mount point: /workspace by default, or the host's
# absolute path when the engine passes microvm.workspace=<path> (same path on
# both sides, so absolute paths / git configs inside the repo resolve).
WS_DEST=/workspace
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in microvm.shared_mode=*) SHARE_MODE=${_a#microvm.shared_mode=} ;; esac
  case "$_a" in microvm.sharedriver=*) SHARE_DRIVER=${_a#microvm.sharedriver=} ;; esac
  case "$_a" in microvm.workspace=*) WS_DEST=${_a#microvm.workspace=} ;; esac
done
[ -n "$WS_DEST" ] || WS_DEST=/workspace
mkdir -p "$WS_DEST" 2>/dev/null
# mkdir -p ran as root: hand the parent chain to the guest user (same as for
# extra mounts) so it can create siblings of the mount point.
_d=$(dirname "$WS_DEST")
while [ "$_d" != "/" ] && [ "$_d" != "." ]; do
  [ "$(busybox stat -c %U "$_d" 2>/dev/null)" = "$GUEST" ] && break
  chown "$GUEST" "$_d" 2>/dev/null || break
  _d=$(dirname "$_d")
done

# mounthost <dest> <rw|ro>: mount the hostshare tag — virtiofs when the device
# is present (and the driver allows it), else virtio-9p.
mounthost() {
  if [ "$SHARE_DRIVER" != "9p" ] && busybox mount -t virtiofs -o "$2" hostshare "$1" 2>/dev/null; then
    echo "[init] $1 mounted via virtiofs ($2)"
    return 0
  fi
  if busybox mount -t 9p -o trans=virtio,version=9p2000.L,"$2" hostshare "$1" 2>/dev/null; then
    echo "[init] $1 mounted via 9p ($2)"
    return 0
  fi
  return 1
}

case "$SHARE_MODE" in
  ro)
    mounthost "$WS_DEST" ro || echo "[init] WARNING: workspace mount failed"
    ;;
  clone)
    # Mount the host tree read-only at /mnt/host and clone it into the fast
    # local workspace ext4: the guest edits a private copy, the host tree
    # (and .git/hooks) are never touched. origin stays /mnt/host so `git fetch`
    # sees host changes. The clone runs as the guest user — after the UID
    # remap the guest uid matches the host uid owning the share, so git's
    # dubious-ownership check passes and the clone needs no recursive chown.
    # Restarts keep the existing clone (local commits survive). Falls back to
    # a bind mount when the source is not a git repo or git is missing (add
    # git via a recipe/template for clone mode).
    mkdir -p /mnt/host
    if mounthost /mnt/host ro; then
      if [ -d "$WS_DEST/.git" ]; then
        echo "[init] $WS_DEST already cloned; keeping existing clone"
      elif [ -d /mnt/host/.git ] && command -v git >/dev/null 2>&1; then
        chown "$GUEST" "$WS_DEST" 2>/dev/null
        # `sh` is the $0 placeholder: busybox su shifts `--` into $0,
        # leaving $1 empty; with an explicit $0, $1 is the destination.
        if su "$GUEST" -s /bin/sh -c 'PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin exec git clone /mnt/host "$1"' sh "$WS_DEST" 2>/dev/null; then
          echo "[init] $WS_DEST = private clone of host repo (shared_mode=clone)"
          # Detach the host tree: the clone is self-contained, and
          # /mnt/host/.env must not leak host secrets to the guest.
          busybox umount /mnt/host 2>/dev/null || true
        else
          busybox mount --bind /mnt/host "$WS_DEST" 2>/dev/null
          echo "[init] clone failed; $WS_DEST bound RO from /mnt/host"
        fi
      else
        busybox mount --bind /mnt/host "$WS_DEST" 2>/dev/null
        echo "[init] not a git repo (or git missing); $WS_DEST bound RO"
      fi
    else
      echo "[init] WARNING: workspace mount failed"
    fi
    ;;
  *)
    mounthost "$WS_DEST" rw || echo "[init] WARNING: workspace mount failed (no shared dir configured?)"
    ;;
esac

# --- extra workspaces (--mount): microvm.mount=TAG,TARGET,rw|ro ---
# Each is a 9p share the engine added; mount it at TARGET (best-effort).
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in
    microvm.mount=*)
      _m=${_a#microvm.mount=}
      _tag=${_m%%,*}; _r=${_m#*,}
      _tgt=${_r%%,*}; _mode=${_r##*,}
      mkdir -p "$_tgt" 2>/dev/null
      # Only hand the parent chain to the guest user when the target is
      # under /home/$GUEST/: mkdir -p may have created system dirs
      # (e.g. /etc) for staged paths, and those must stay root:root.
      # Stop at the first directory already owned by the guest user.
      case "$_tgt" in
      "/home/$GUEST/"*)
        _d=$(dirname "$_tgt")
        while [ "$_d" != "/" ] && [ "$_d" != "." ]; do
          [ "$(busybox stat -c %U "$_d" 2>/dev/null)" = "$GUEST" ] && break
          chown "$GUEST" "$_d" 2>/dev/null || break
          _d=$(dirname "$_d")
        done
        ;;
      esac
      if busybox mount -t 9p -o trans=virtio,version=9p2000.L,"$_mode" "$_tag" "$_tgt" 2>/dev/null; then
        echo "[init] $_tgt mounted ($_mode 9p, $_tag)"
      else
        echo "[init] WARNING: extra mount $_tag -> $_tgt failed"
      fi
      ;;
  esac
done

# --- recipe build mode (microvm.build=1) --------------------------------------
BUILD_MODE=0
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in microvm.build=1) BUILD_MODE=1 ;; esac
done

# --- shared package-download cache (9p, optional) ---
# Host ~/.cache/microvm/pkg-cache, shared only with recipe builder VMs so
# `mise install` (MISE_CACHE_DIR) downloads each toolchain once. Runtime
# VMs no longer receive the share at all, and if it ever appears they
# mount it read-only: a guest must never poison the cache other VMs
# (and future recipe layers) read from. Best-effort: a local fallback
# dir is used when the share is absent.
mkdir -p /var/cache/microvm
_pkgmode=ro
[ "$BUILD_MODE" = "1" ] && _pkgmode=rw
if busybox mount -t 9p -o trans=virtio,version=9p2000.L,"$_pkgmode" hostpkgcache /var/cache/microvm 2>/dev/null; then
  echo "[init] /var/cache/microvm mounted $_pkgmode (9p pkg cache)"
fi

# Ephemeral builder VM for `microvm template build`: run the generated build script
# (packages / mise / run) against the parent recipe, then power off. The disk
# overlay IS the new recipe artifact. Skips sshd/getty/VPN/GUI — nothing here is
# for interactive use. The exit code is reported on the serial console for the
# host to pick up.
if [ "$BUILD_MODE" = "1" ]; then
  mkdir -p /recipebuild
  busybox mount -t 9p -o trans=virtio,version=9p2000.L,ro hostrecipebuild /recipebuild 2>/dev/null
  RC=0
  if [ -f /recipebuild/build.sh ]; then
    echo "[build] running recipe build script"
    export MISE_DATA_DIR=/opt/mise MISE_CONFIG_DIR=/etc/mise MISE_CACHE_DIR=/var/cache/microvm/mise
    export PATH="/opt/mise/shims:$PATH"
    sh /recipebuild/build.sh || RC=$?
  else
    echo "[build] ERROR: no /recipebuild/build.sh provided"; RC=1
  fi
  echo "MICROVM_BUILD_EXIT=$RC"
  busybox sync
  busybox fstrim / 2>/dev/null || true
  busybox mount -o remount,ro / 2>/dev/null || true
  busybox poweroff -f
fi

# --- VPN credentials share (hostvpn, RO 9p; engine stages them when --wg-conf
# or --ts-authkey is given). microvm-net-start (below) mounts it and connects.
# Never baked into images/recipes.
mkdir -p /run/microvm-vpn
busybox mount -t 9p -o trans=virtio,version=9p2000.L,ro hostvpn /run/microvm-vpn 2>/dev/null

# SSH agent is forwarded over the SSH session (ForwardAgent), not
# mounted: Unix sockets cannot cross the 9p/virtiofs boundary.

# --- template files (hostfiles, RO 9p; engine stages auth/keyring/inline
# files into stateDir/files with a manifest: staged|guest|mode).
# Every entry is (re)copied at every Start, so host-side edits take
# effect on restart and guests can freely write to their copy.
mkdir -p /run/microvm-files
if busybox mount -t 9p -o trans=virtio,version=9p2000.L,ro hostfiles /run/microvm-files 2>/dev/null && [ -f /run/microvm-files/manifest ]; then
  while IFS='|' read -r _src _dst _mode _flag; do
    [ -n "$_dst" ] || continue
    # mode: mask — bind-mount the staged file over an existing guest
    # path (e.g. /workspace/.env) without ever modifying the host file
    # underneath the RW share.
    if [ "${_flag:-}" = "mask" ]; then
      if [ -e "$_dst" ]; then
        mkdir -p /run/microvm-masks 2>/dev/null
        cp "/run/microvm-files/$_src" "/run/microvm-masks/$_src" 2>/dev/null || continue
        chmod "$_mode" "/run/microvm-masks/$_src" 2>/dev/null || true
        if busybox mount --bind "/run/microvm-masks/$_src" "$_dst" 2>/dev/null; then
          echo "[init] masked $_dst"
        else
          echo "[init] WARNING: mask for $_dst failed; original file still visible"
        fi
      fi
      continue
    fi
    # mode: seed — install only on first boot; keep guest edits.
    if [ "${_flag:-}" = "seed" ] && [ -e "$_dst" ]; then
      echo "[init] seed $_dst exists; keeping"
      continue
    fi
    mkdir -p "$(dirname "$_dst")" 2>/dev/null
    # Always remove first: a previous 0444 copy cannot be overwritten by cp.
    rm -f "$_dst" 2>/dev/null || true
    cp "/run/microvm-files/$_src" "$_dst" 2>/dev/null || continue
    chmod "$_mode" "$_dst" 2>/dev/null || true
    # Only chown the staged file and its parent chain when the target is
    # under /home/$GUEST/: staged files outside the home (e.g.
    # /etc/microvm/egress-ca.crt) must stay root:root with the staged mode.
    case "$_dst" in
    "/home/$GUEST/"*)
      chown "$GUEST" "$_dst" 2>/dev/null || true
      # Hand the parent chain to the guest user so it can create siblings
      # (stop at the first dir already owned by the guest, never chown
      # into a mount).
      _d=$(dirname "$_dst")
      while [ "$_d" != "/" ] && [ "$_d" != "." ]; do
        [ "$(busybox stat -c %U "$_d" 2>/dev/null)" = "$GUEST" ] && break
        chown "$GUEST" "$_d" 2>/dev/null || break
        _d=$(dirname "$_d")
      done
      ;;
    esac
    echo "[init] staged $_dst"
  done < /run/microvm-files/manifest
fi

# --- CA bundle augmentation (staged via hostfiles) ---
# Build one merged bundle: system bundle + per-VM broker CA (egress
# MITM) + customer ca_certs, then bind-mount it over the system path.
_bundle=""
for _b in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt; do
  if [ -f "$_b" ]; then _bundle="$_b"; break; fi
done
if [ -n "$_bundle" ] && { [ -f /etc/microvm/egress-ca.crt ] || [ -d /etc/microvm/ca-certs ]; }; then
  cat "$_bundle" >/run/microvm-ca-bundle.crt 2>/dev/null
  [ -f /etc/microvm/egress-ca.crt ] && cat /etc/microvm/egress-ca.crt >>/run/microvm-ca-bundle.crt 2>/dev/null
  for _c in /etc/microvm/ca-certs/*.crt; do
    [ -f "$_c" ] && cat "$_c" >>/run/microvm-ca-bundle.crt 2>/dev/null
  done
  busybox mount --bind /run/microvm-ca-bundle.crt "$_bundle" 2>/dev/null || true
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
    # Recursive chown only when ownership actually differs: on a qcow2 overlay
    # every chowned inode is a COW write, so skipping the no-op case keeps boot
    # fast and the overlay small. (.ssh is re-owned explicitly below since the
    # key bootstrap writes authorized_keys as root each boot.)
    CUR_OWNER=$(busybox stat -c '%u:%g' "/home/$GUEST" 2>/dev/null || true)
    if [ "$CUR_OWNER" != "$GUEST_UID:$GUEST_GID" ]; then
      chown -R "$GUEST_UID:$GUEST_GID" "/home/$GUEST" 2>/dev/null
    fi
    chmod 755 "/home/$GUEST" 2>/dev/null
    if [ -d "/home/$GUEST/.ssh" ]; then
      chown "$GUEST_UID:$GUEST_GID" "/home/$GUEST/.ssh" 2>/dev/null || true
      if [ -f "/home/$GUEST/.ssh/authorized_keys" ]; then
        chown "$GUEST_UID:$GUEST_GID" "/home/$GUEST/.ssh/authorized_keys" 2>/dev/null || true
        chmod 600 "/home/$GUEST/.ssh/authorized_keys" 2>/dev/null
      fi
      chmod 700 "/home/$GUEST/.ssh" 2>/dev/null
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
    # Protect sshd from the OOM killer: when an agent exhausts the guest's
    # RAM (no swap), the kernel otherwise thrashes reclaim and sshd stops
    # answering even the banner, making the VM undiagnosable. Killing the
    # agent instead of sshd keeps the door open.
    for _p in $(busybox pidof sshd 2>/dev/null); do
      echo -500 >/proc/$_p/oom_score_adj 2>/dev/null || true
    done
  else
    echo "[init] WARNING: sshd failed to start:"
    sed 's/^/[init] sshd: /' /tmp/sshd-err.log 2>/dev/null
  fi
else
  echo "[init] WARNING: /usr/sbin/sshd not found"
fi

# --- QEMU guest agent (host `microvm status`: guest IP/hostname/load via
# QGA over virtio-serial). Started in a background subshell so boot and
# MICROVM_READY never wait on it. devtmpfs does not always create the
# /dev/virtio-ports node (the port registers after the /dev mount), and
# qemu-ga exits when the node is missing, so wait for the sysfs entry
# and create the node ourselves before starting the agent. ---
if command -v qemu-ga >/dev/null 2>&1; then
  (
    _i=0
    _d=""
    while [ "$_i" -lt 20 ]; do
      for _cand in /sys/class/virtio-ports/*; do
        [ -d "$_cand" ] && _d="$_cand" && break
      done
      [ -n "$_d" ] && break
      busybox sleep 0.5
      _i=$((_i + 1))
    done
    if [ -n "$_d" ] && [ ! -e /dev/virtio-ports/org.qemu.guest_agent.0 ]; then
      _dev=$(busybox cat "$_d/dev" 2>/dev/null)
      case "$_dev" in
        *:*)
          mkdir -p /dev/virtio-ports
          mknod /dev/virtio-ports/org.qemu.guest_agent.0 c "${_dev%%:*}" "${_dev##*:}" 2>/dev/null || true
          ;;
      esac
    fi
    qemu-ga -r -m virtio-serial -p /dev/virtio-ports/org.qemu.guest_agent.0 >/dev/console 2>&1 &
  ) &
  echo "[init] qemu-ga start scheduled"
fi

# --- VPN autostart (synchronous: MICROVM_READY waits for the tailscale
# backend to report Running, see microvm-net-start.sh) ---
if [ -x /usr/local/sbin/microvm-net-start ]; then
  /usr/local/sbin/microvm-net-start >/dev/console 2>&1
fi

# --- docker compose autostart (microvm.compose=<file>) -----------------------
# busybox init has no service manager, so the compose preset relies on this
# hook: start dockerd (rootful — the guest is KVM-isolated), wait for the
# daemon, then `docker compose up -d`. Runs in the background: a first
# image pull can take minutes and must never gate MICROVM_READY/SSH.
# The file is resolved against the shared workspace (WS_DEST) unless
# absolute; missing file or missing docker just logs a warning.
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in microvm.compose=*) _COMPOSE=${_a#microvm.compose=} ;; esac
done
if [ -n "${_COMPOSE:-}" ] && command -v docker >/dev/null 2>&1; then
  (
    case "$_COMPOSE" in
      /*) _cf="$_COMPOSE" ;;
      *)  _cf="$WS_DEST/$_COMPOSE" ;;
    esac
    if [ ! -f "$_cf" ]; then
      echo "[init] compose: $_cf not found; skipping autostart"
      exit 0
    fi
    # wait for an eth0 address (udhcpc above is -q, so usually present)
    _i=0
    while [ "$_i" -lt 20 ]; do
      busybox ip -4 addr show dev eth0 2>/dev/null | busybox grep -q 'inet ' && break
      busybox sleep 0.5; _i=$((_i + 1))
    done
    if command -v dockerd >/dev/null 2>&1; then
      mkdir -p /var/log
      # busybox init mounts no cgroup hierarchy, and dockerd refuses to
      # start without the devices cgroup: mount the unified (v2)
      # hierarchy first and use the cgroupfs driver (no systemd here).
      mkdir -p /sys/fs/cgroup
      busybox mount -t cgroup2 cgroup2 /sys/fs/cgroup 2>/dev/null || true
      dockerd >/var/log/dockerd.log 2>&1 &
    fi
    _i=0
    while [ "$_i" -lt 60 ]; do
      docker info >/dev/null 2>&1 && break
      busybox sleep 0.5; _i=$((_i + 1))
    done
    if docker info >/dev/null 2>&1; then
      echo "[init] compose: docker compose up -d ($_cf)"
      docker compose -f "$_cf" up -d
    else
      echo "[init] WARNING: dockerd not ready; compose not started (see /var/log/dockerd.log)"
    fi
  ) &
fi

# --- k3s autostart (microvm.k3s=1) -----------------------------------------
# busybox init has no service manager, so the k3s preset relies on this
# hook: mount the unified cgroup hierarchy (busybox init mounts none;
# containerd/kubelet refuse without it) and start `k3s server` in the
# background. First boot pulls system images, so this must never gate
# MICROVM_READY/SSH. Data lives in the per-VM overlay (/var/lib/rancher),
# so a config-defined VM restarts from cached images.
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in
    microvm.k3s=1) _K3S=1 ;;
    microvm.k3s_manifests=*) _K3S_MANIFESTS=${_a#microvm.k3s_manifests=} ;;
  esac
done
if [ -n "${_K3S:-}" ] && command -v k3s >/dev/null 2>&1; then
  _i=0
  while [ "$_i" -lt 20 ]; do
    busybox ip -4 addr show dev eth0 2>/dev/null | busybox grep -q 'inet ' && break
    busybox sleep 0.5; _i=$((_i + 1))
  done
  mkdir -p /sys/fs/cgroup /var/log
  busybox mount -t cgroup2 cgroup2 /sys/fs/cgroup 2>/dev/null || true
  # Preseed (microvm.k3s_manifests=<file|dir>): k3s applies everything
  # in /var/lib/rancher/k3s/server/manifests itself, via its deploy
  # controller (AddOns) — no kubectl, no waiting for the API. Stage
  # the workspace YAML into an isolated microvm/ subdir (refreshed
  # from scratch every boot, so removed manifests do not linger)
  # BEFORE starting the server; the packaged components live at the
  # top level and are rewritten by k3s, so never touch those.
  if [ -n "${_K3S_MANIFESTS:-}" ]; then
    case "$_K3S_MANIFESTS" in
      /*) _mf="$_K3S_MANIFESTS" ;;
      *)  _mf="$WS_DEST/$_K3S_MANIFESTS" ;;
    esac
    if [ -f "$_mf" ] || [ -d "$_mf" ]; then
      _stage=/var/lib/rancher/k3s/server/manifests/microvm
      rm -rf "$_stage"
      mkdir -p "$_stage"
      if [ -f "$_mf" ]; then
        busybox cp "$_mf" "$_stage/" 2>/dev/null || true
      else
        for _f in "$_mf"/*.yaml "$_mf"/*.yml "$_mf"/*.json; do
          [ -f "$_f" ] && busybox cp "$_f" "$_stage/" 2>/dev/null || true
        done
      fi
      echo "[init] k3s-manifests: staged $(busybox ls "$_stage" 2>/dev/null | busybox wc -l) file(s) from $_mf into $_stage"
    else
      echo "[init] WARNING: k3s-manifests $_mf not found; starting k3s without preseed"
    fi
  fi
  # --disable=servicelb: klipper-lb detects iptables mode via `lsmod`,
  # which cannot work with CONFIG_MODULES=n (no /proc/modules), so it
  # falls back to legacy iptables and crash-loops. LoadBalancer
  # services stay Pending in this preset; reach the API/ingress via
  # `forwards:` instead.
  k3s server --disable=servicelb >/var/log/k3s.log 2>&1 &
  echo "[init] k3s server starting (see /var/log/k3s.log)"
else
  if [ -n "${_K3S:-}" ]; then
    echo "[init] WARNING: microvm.k3s=1 but k3s binary not found"
  fi
fi

# --- idle watchdog (idle_timeout: power off with no SSH session) ---
for _a in $(busybox cat /proc/cmdline 2>/dev/null); do
  case "$_a" in microvm.idle_timeout=*) _IT=${_a#microvm.idle_timeout=} ;; esac
done
if [ -n "${_IT:-}" ] && [ -x /usr/local/sbin/microvm-idle-watchdog.sh ]; then
  /usr/local/sbin/microvm-idle-watchdog.sh "$_IT" >/dev/console 2>&1 &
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
