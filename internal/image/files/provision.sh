#!/bin/sh
# microvm-provision: runs inside the guest image container (as root).
# Installs the packages/init/ssh bits the guest needs on top of the base image.
# Reads options from /etc/microvm/options (KEY=VALUE) and keys from
# /etc/microvm/ssh-keys.txt (one pubkey line each).
set -eu
export SYSTEMD_OFFLINE=1

log()  { echo "[microvm-provision] $*"; }
fail() { echo "[microvm-provision] ERROR: $*" >&2; exit 1; }

[ -f /etc/microvm/options ] || fail "missing /etc/microvm/options"
. /etc/microvm/options
: "${GUEST_USER:=guest}"
: "${TEMPLATE:=unknown}"

# --- package manager detection ---------------------------------------------
if command -v apt-get >/dev/null 2>&1; then PM=apt
elif command -v apk >/dev/null 2>&1; then PM=apk
elif command -v dnf >/dev/null 2>&1; then PM=dnf
elif command -v microdnf >/dev/null 2>&1; then PM=dnf
else fail "no supported package manager (apt/apk/dnf) in template '$TEMPLATE'"
fi
log "package manager: $PM"

install_pkgs() {
  case "$PM" in
    apt)
      export DEBIAN_FRONTEND=noninteractive
      apt-get update -qq
      apt-get install -y -qq --no-install-recommends "$@" >/dev/null
      ;;
    apk) apk add --no-cache "$@" >/dev/null
      ;;
    dnf)
      ${PM} install -y "$@" >/dev/null 2>&1 || ${PM} install -y --best --allowerasing "$@" >/dev/null
      ;;
  esac
}

# --- base packages ----------------------------------------------------------
case "$PM" in
  apt) install_pkgs openssh-server busybox-static ca-certificates iproute2 sudo ;;
  apk) install_pkgs openssh ca-certificates iproute2 sudo
       # busybox is preinstalled on alpine; ensure binary path we rely on
       [ -x /bin/busybox ] || fail "busybox missing at /bin/busybox" ;;
  dnf) install_pkgs openssh-server busybox ca-certificates iproute sudo ;;
esac

# acpid is only needed for busybox-init guests: systemd distros (which have
# /sbin/init) handle the ACPI power button via systemd-logind, and a second
# handler would race with it.
if [ ! -e /sbin/init ]; then
  install_pkgs acpid
fi

# --- VPN packages -----------------------------------------------------------
case "${VPN:-none}" in
  wg)
    log "installing wireguard-tools"
    install_pkgs wireguard-tools || fail "could not install wireguard-tools"
    ;;
  tailscale)
    log "installing tailscale (official install script)"
    install_pkgs curl ca-certificates gnupg || install_pkgs curl || true
    if ! curl -fsSL --max-time 60 https://tailscale.com/install.sh -o /tmp/ts-install.sh; then
      fail "could not download tailscale install script"
    fi
    sh /tmp/ts-install.sh >/dev/null 2>&1 || fail "tailscale install failed"
    command -v tailscaled >/dev/null 2>&1 || fail "tailscaled not found after install"
    ;;
esac

# --- guest user -------------------------------------------------------------
# Match the guest user to the host user's uid/gid so the RW 9p share works
# regardless of the shared dir's mode (owner-match beats group-match). Some
# base images ship a locked account with the same name; repair it too.
: "${HOST_UID:=1000}"
: "${HOST_GID:=1000}"

# Base images may ship a default account already owning HOST_UID (Ubuntu ships
# "ubuntu"). microvm creates GUEST_USER on HOST_UID (owner-match makes the RW
# 9p share work). Two accounts on one uid make login resolve ambiguously
# (getpwuid returns whichever comes first in passwd) and NOPASSWD sudo miss,
# breaking both shell login and sudo. Remove the foreign account first so
# GUEST_USER owns HOST_UID unambiguously.
_uid_owner=$(getent passwd "$HOST_UID" 2>/dev/null | cut -d: -f1)
if [ -n "$_uid_owner" ] && [ "$_uid_owner" != "$GUEST_USER" ]; then
  log "removing base-image account '$_uid_owner' (collides with HOST_UID $HOST_UID)"
  userdel -r "$_uid_owner" >/dev/null 2>&1 || true
  groupdel "$_uid_owner" >/dev/null 2>&1 || true
fi

if ! id -u "$GUEST_USER" >/dev/null 2>&1; then
  case "$PM" in
    apk) adduser -D -u "$HOST_UID" -s /bin/sh "$GUEST_USER" >/dev/null 2>&1 || \
         adduser -D -s /bin/sh "$GUEST_USER" >/dev/null ;;
    *)   useradd -u "$HOST_UID" -m -s /bin/sh "$GUEST_USER" 2>/dev/null || \
         useradd -m -s /bin/sh "$GUEST_USER" ;;
  esac
  log "created user $GUEST_USER"
fi
# align uid/gid/home/shell with the host user (repairs locked accounts too)
CUR_UID=$(id -u "$GUEST_USER")
CUR_GID=$(id -g "$GUEST_USER")
CUR_HOME=$(grep "^$GUEST_USER:" /etc/passwd | cut -d: -f6)
CUR_SHELL=$(grep "^$GUEST_USER:" /etc/passwd | cut -d: -f7)
if [ "$CUR_UID" != "$HOST_UID" ] || [ "$CUR_GID" != "$HOST_GID" ] || \
   [ "$CUR_HOME" != "/home/$GUEST_USER" ] || \
   [ "$CUR_SHELL" = "/sbin/nologin" ] || [ "$CUR_SHELL" = "/bin/false" ] || [ -z "$CUR_SHELL" ]; then
  grep -qE "^[^:]*:[^:]*:$HOST_GID:" /etc/group 2>/dev/null || \
    echo "$GUEST_USER:x:$HOST_GID:" >> /etc/group
  sed -i "s|^$GUEST_USER:.*$|$GUEST_USER:x:$HOST_UID:$HOST_GID:$GUEST_USER:/home/$GUEST_USER:/bin/sh|" /etc/passwd
  log "aligned $GUEST_USER to uid=$HOST_UID gid=$HOST_GID home=/home/$GUEST_USER shell=/bin/sh"
fi
mkdir -p "/home/$GUEST_USER"
chown -R "$HOST_UID:$HOST_GID" "/home/$GUEST_USER"
chmod 755 "/home/$GUEST_USER"
# allow console (getty) login without a password; ssh stays key-only
passwd -d "$GUEST_USER" >/dev/null 2>&1 || true

# audio group: /dev/snd/timer and /dev/snd/seq are root:audio, and ALSA's
# default dmix/dsnoop opens the timer for BOTH playback and capture — without
# membership the guest user gets "Permission denied" and all audio breaks.
# (init's `chmod 666 /dev/snd/*` misses these two nodes; they are populated
# after init runs.)
if ! getent group audio >/dev/null 2>&1; then
  groupadd audio 2>/dev/null || addgroup audio 2>/dev/null || true
fi
usermod -aG audio "$GUEST_USER" 2>/dev/null || addgroup "$GUEST_USER" audio 2>/dev/null || true

# --- sudo ---------------------------------------------------------------------
# The guest user may use sudo inside the VM (KVM isolation makes this safe;
# the guest root cannot affect the host). Passwordless because the account
# has no password.
if command -v sudo >/dev/null 2>&1; then
  # ensure a sudo group exists and the guest user is a member
  if ! getent group sudo >/dev/null 2>&1; then
    case "$PM" in
      apk) addgroup sudo >/dev/null 2>&1 || true ;;
      *)   groupadd sudo >/dev/null 2>&1 || true ;;
    esac
  fi
  case "$PM" in
    apk) adduser "$GUEST_USER" sudo >/dev/null 2>&1 || true ;;
    *)   usermod -aG sudo "$GUEST_USER" >/dev/null 2>&1 || true ;;
  esac
  if [ -d /etc/sudoers.d ]; then
    echo "$GUEST_USER ALL=(ALL) NOPASSWD:ALL" >/etc/sudoers.d/90-microvm
    chmod 440 /etc/sudoers.d/90-microvm
  fi
  # setuid bit must survive the export/mkfs pipeline; enforce it here
  chmod 4755 "$(command -v sudo)"
  log "sudo enabled for $GUEST_USER (NOPASSWD)"
fi

# --- ACPI power button -> clean shutdown ------------------------------------
# `microvm stop` sends QMP system_powerdown, which raises the guest's ACPI
# power button. Without a handler the guest ignores it and stop has to kill
# qemu — losing uncommitted writes and forcing journal recovery on next boot.
# acpid (busybox-init guests only) catches the event and runs a clean shutdown:
# sync, remount read-only (commits the journal), power off. Systemd guests
# handle the power button via systemd-logind, so nothing is needed there.
if [ -x /usr/sbin/acpid ]; then
  mkdir -p /etc/acpi/events
  cat > /etc/acpi/events/powerbtn <<'EOF'
event=button/power.*
action=/usr/local/sbin/microvm-shutdown
EOF
  cat > /usr/local/sbin/microvm-shutdown <<'EOF'
#!/bin/sh
# microvm clean shutdown, run by acpid on the ACPI power button (QMP
# system_powerdown). Flush data, remount read-only so the journal is committed
# cleanly, then power off. Falls back to busybox poweroff -f (which syncs) if
# magic-sysrq is unavailable.
if [ -e /proc/sysrq-trigger ]; then
  busybox sync
  echo u > /proc/sysrq-trigger
  sleep 1
  echo o > /proc/sysrq-trigger
else
  busybox poweroff -f
fi
EOF
  chmod 755 /usr/local/sbin/microvm-shutdown
  log "acpid power-button handler installed (clean shutdown on system_powerdown)"
else
  log "systemd init detected — power button handled by systemd-logind, skipping acpid"
fi

# --- mise (dev environment manager) -------------------------------------------
# build-image.sh downloads the pinned release (mise.version at the repo root),
# verifies its checksum and copies it in. Install it system-wide and put the
# mise shims on PATH for every login shell, so tools installed from a project's
# mise.toml (mounted at /workspace) just work.
if [ -f /tmp/microvm-mise.tar.gz ]; then
  rm -rf /tmp/mise-extract; mkdir -p /tmp/mise-extract
  tar -xzf /tmp/microvm-mise.tar.gz -C /tmp/mise-extract
  cp /tmp/mise-extract/mise/bin/mise /usr/local/bin/mise
  chmod 755 /usr/local/bin/mise
  rm -rf /tmp/microvm-mise.tar.gz /tmp/mise-extract
  log "mise $(/usr/local/bin/mise --version 2>/dev/null | head -1) installed"
  # the guest shell is /bin/sh (no `mise activate` for sh); the shims dir works
  # in every shell and is populated by `mise install` inside the project
  mkdir -p /etc/profile.d
  cat > /etc/profile.d/microvm-mise.sh <<'EOF'
# microvm: mise tool shims (populated by `mise install` in the workspace)
case ":$PATH:" in
  *":$HOME/.local/share/mise/shims:"*) ;;
  *) PATH="$HOME/.local/share/mise/shims:$PATH" ;;
esac
export PATH
EOF
  chmod 644 /etc/profile.d/microvm-mise.sh
  log "mise shims on PATH for login shells"
else
  log "no mise tarball provided — skipping mise install"
fi

# --- GUI profile packages ----------------------------------------------------
# gui: true images bake in the userspace a GUI guest needs on top of the GUI
# kernel (DRM_VIRTIO_GPU + SND_HDA): Mesa for virtio-gpu/virgl 3D, waypipe for
# single-app display forwarding, ALSA for audio to the emulated HDA card.
if [ -n "${GUI:-}" ]; then
  log "installing GUI profile packages"
  case "$PM" in
    # ALSA runtime library: alsa-utils pulls in the right variant (libasound2
    # on Debian, libasound2t64 on Ubuntu 24.04+ after the t64 transition), so
    # naming it explicitly would break distro-independence.
    # mesa-vulkan-drivers brings the Vulkan loader plus the virtio-gpu Venus
    # and lavapipe ICDs — the path GTK4 uses for hardware-accelerated rendering
    # (Venus runs the guest's Vulkan on the host GPU through QEMU). Without it
    # the guest silently falls back to software (lavapipe/llvmpipe). Alpine has
    # no matching meta package, so its Vulkan/Venus path is not baked.
    apt) install_pkgs libgl1-mesa-dri libegl1 libgles2 mesa-utils waypipe alsa-utils mesa-vulkan-drivers ;;
    apk) install_pkgs mesa-dri-gallium mesa-utils waypipe alsa-utils alsa-lib || log "WARNING: some alpine GUI packages unavailable" ;;
    dnf) install_pkgs mesa-dri-drivers waypipe alsa-utils alsa-lib mesa-vulkan-drivers || log "WARNING: some GUI packages unavailable" ;;
  esac
fi

# --- ssh keys ---------------------------------------------------------------
if [ -s /etc/microvm/ssh-keys.txt ]; then
  SSHDIR="/home/$GUEST_USER/.ssh"
  mkdir -p "$SSHDIR"
  cat /etc/microvm/ssh-keys.txt > "$SSHDIR/authorized_keys"
  chmod 700 "$SSHDIR"
  chmod 600 "$SSHDIR/authorized_keys"
  chown -R "$GUEST_USER":"$(id -gn "$GUEST_USER")" "$SSHDIR"
  log "installed $(grep -c . /etc/microvm/ssh-keys.txt) ssh key(s) for $GUEST_USER"
else
  log "WARNING: no ssh keys provided — ssh login will not work"
fi

# --- sshd hardening ---------------------------------------------------------
if [ -f /etc/ssh/sshd_config ]; then
  grep -q '^PasswordAuthentication' /etc/ssh/sshd_config || \
    echo 'PasswordAuthentication no' >>/etc/ssh/sshd_config
  grep -q '^PermitRootLogin' /etc/ssh/sshd_config || \
    echo 'PermitRootLogin prohibit-password' >>/etc/ssh/sshd_config
fi

# --- workspace + record mode ------------------------------------------------
mkdir -p /workspace
echo "$GUEST_USER" >/etc/microvm/user
echo "${VPN:-none}" >/etc/microvm/vpn

# --- init mode --------------------------------------------------------------
# Use systemd only when the base is a real systemd distro that the kernel can
# boot into (i.e. /sbin/init exists AND points at systemd). NOTE: installing
# openssh-server pulls in the systemd *binary* even on slim images, but those
# are not set up to boot systemd (no /sbin/init), so checking the binary alone
# gives false positives. The kernel execs /sbin/init by default, /init when we
# pass init=/init (busybox mode).
if [ -e /sbin/init ] && { [ -x /usr/lib/systemd/systemd ] || [ -x /lib/systemd/systemd ]; }; then
  INIT=systemd
  if command -v systemctl >/dev/null 2>&1; then
    systemctl enable ssh 2>/dev/null || systemctl enable sshd 2>/dev/null || true
    systemctl enable serial-getty@ttyS0 2>/dev/null || true
  fi
else
  INIT=busybox
fi
echo "$INIT" >/etc/microvm/init-mode
log "provisioning done (init mode: $INIT)"
