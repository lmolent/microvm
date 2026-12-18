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
: "${BASE:=unknown}"

# --- package manager detection ---------------------------------------------
if command -v apt-get >/dev/null 2>&1; then PM=apt
elif command -v apk >/dev/null 2>&1; then PM=apk
elif command -v dnf >/dev/null 2>&1; then PM=dnf
elif command -v microdnf >/dev/null 2>&1; then PM=dnf
else fail "no supported package manager (apt/apk/dnf) in base image '$BASE'"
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
  apt) install_pkgs openssh-server busybox-static ca-certificates iproute2 ;;
  apk) install_pkgs openssh ca-certificates iproute2
       # busybox is preinstalled on alpine; ensure binary path we rely on
       [ -x /bin/busybox ] || fail "busybox missing at /bin/busybox" ;;
  dnf) install_pkgs openssh-server busybox ca-certificates iproute ;;
esac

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
# Some base images ship a locked account with the same name (e.g. Alpine's
# "guest": home=/dev/null, shell=/sbin/nologin). Ensure the user exists AND
# has a usable home + shell, repairing the passwd entry when needed.
if ! id -u "$GUEST_USER" >/dev/null 2>&1; then
  case "$PM" in
    apk) adduser -D -s /bin/sh "$GUEST_USER" >/dev/null ;;
    *)   useradd -m -s /bin/sh "$GUEST_USER" ;;
  esac
  log "created user $GUEST_USER"
fi
GU_ID=$(id -u "$GUEST_USER")
GU_GID=$(id -g "$GUEST_USER")
GU_HOME=$(grep "^$GUEST_USER:" /etc/passwd | cut -d: -f6)
GU_SHELL=$(grep "^$GUEST_USER:" /etc/passwd | cut -d: -f7)
if [ "$GU_HOME" != "/home/$GUEST_USER" ] || [ "$GU_SHELL" = "/sbin/nologin" ] || [ "$GU_SHELL" = "/bin/false" ] || [ -z "$GU_SHELL" ]; then
  sed -i "s|^$GUEST_USER:.*$|$GUEST_USER:x:$GU_ID:$GU_GID:$GUEST_USER:/home/$GUEST_USER:/bin/sh|" /etc/passwd
  log "repaired $GUEST_USER passwd entry (home=/home/$GUEST_USER shell=/bin/sh)"
fi
mkdir -p "/home/$GUEST_USER"
chown "$GU_ID:$GU_GID" "/home/$GUEST_USER"
chmod 755 "/home/$GUEST_USER"
# allow console (getty) login without a password; ssh stays key-only
passwd -d "$GUEST_USER" >/dev/null 2>&1 || true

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
# systemd only when the base actually provides it; else busybox init.
if [ -x /usr/lib/systemd/systemd ] || [ -x /lib/systemd/systemd ]; then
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
