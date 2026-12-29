#!/bin/sh
# microvm-net-start: autostarts VPN inside the guest. The mode comes from the
# microvm.vpn= kernel cmdline (set by the engine when vpn: is configured;
# tools come from the built-in VPN recipe). Falls back to the baked
# /etc/microvm/vpn marker of old images. Credentials arrive read-only via the
# hostvpn 9p share at /run/microvm-vpn; the legacy $WS files still work.
#
# WireGuard:   wg*.conf from /run/microvm-vpn (or $WS) is brought up with wg-quick.
# Tailscale:   tailscaled + `tailscale up`; an auth key from /run/microvm-vpn
#              (or $WS/tailscale-authkey) is used, otherwise the login URL is
#              printed to the serial console.
# OpenConnect: tools only — connect manually (interactive credentials).

MODE=$(busybox cat /proc/cmdline 2>/dev/null | busybox tr ' ' '\n' | busybox sed -n 's/^microvm\.vpn=//p' | head -1)
[ -n "$MODE" ] || MODE=$(cat /etc/microvm/vpn 2>/dev/null || echo none)
WS=$(busybox cat /proc/cmdline 2>/dev/null | busybox tr ' ' '\n' | busybox sed -n 's/^microvm\.workspace=//p' | head -1)
[ -n "$WS" ] || WS=/workspace
VPN_DIR=/run/microvm-vpn

case "$MODE" in
  wg)
    if ! command -v wg-quick >/dev/null 2>&1; then
      echo "[net] wireguard-tools missing, skipping"
      exit 0
    fi
    found=0
    for conf in "$VPN_DIR"/wg*.conf "$WS"/wg*.conf; do
      [ -f "$conf" ] || continue
      found=1
      echo "[net] wg-quick up $conf"
      wg-quick up "$conf" || echo "[net] WARNING: wg-quick up $conf failed"
    done
    [ "$found" = 1 ] || echo "[net] no wg*.conf found — nothing to bring up"
    ;;
  tailscale)
    if ! command -v tailscaled >/dev/null 2>&1; then
      echo "[net] tailscaled missing, skipping"
      exit 0
    fi
    mkdir -p /var/lib/tailscale /var/run
    tailscaled --state=/var/lib/tailscale/tailscaled.state >/dev/console 2>&1 &
    busybox sleep 2
    HOST=$(busybox cat /proc/cmdline 2>/dev/null | busybox tr ' ' '\n' | busybox sed -n 's/^microvm\.name=//p' | head -1)
    [ -n "$HOST" ] || HOST=$(busybox cat /proc/sys/kernel/hostname 2>/dev/null || echo microvm)
    KEYFILE=""
    for _k in "$VPN_DIR"/ts-authkey "$WS"/tailscale-authkey; do
      [ -f "$_k" ] && KEYFILE="$_k" && break
    done
    if [ -n "$KEYFILE" ]; then
      KEY=$(tr -d '\n' <"$KEYFILE")
      tailscale up --authkey="$KEY" --hostname="microvm-$HOST" 2>&1 | sed 's/^/[net] /'
    else
      echo "[net] no ts-authkey — running 'tailscale up' (login URL below)"
      tailscale up 2>&1 | sed 's/^/[net] /'
    fi
    ;;
  openconnect)
    echo "[net] openconnect ready (manual connect: sudo openconnect --protocol=fortinet <server>)"
    ;;
  *)
    exit 0
    ;;
esac
