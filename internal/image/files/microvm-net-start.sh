#!/bin/sh
# microvm-net-start: autostarts VPN inside the guest based on /etc/microvm/vpn.
# WireGuard:   any /workspace/wg*.conf is brought up with wg-quick.
# Tailscale:   tailscaled + `tailscale up`; if /workspace/tailscale-authkey
#              exists it is used as the auth key, otherwise the login URL is
#              printed to the serial console.

MODE=$(cat /etc/microvm/vpn 2>/dev/null || echo none)
WS=/workspace

case "$MODE" in
  wg)
    if ! command -v wg-quick >/dev/null 2>&1; then
      echo "[net] wireguard-tools missing, skipping"
      exit 0
    fi
    found=0
    for conf in "$WS"/wg*.conf; do
      [ -f "$conf" ] || continue
      found=1
      echo "[net] wg-quick up $conf"
      wg-quick up "$conf" || echo "[net] WARNING: wg-quick up $conf failed"
    done
    [ "$found" = 1 ] || echo "[net] no $WS/wg*.conf found — nothing to bring up"
    ;;
  tailscale)
    if ! command -v tailscaled >/dev/null 2>&1; then
      echo "[net] tailscaled missing, skipping"
      exit 0
    fi
    mkdir -p /var/lib/tailscale /var/run
    tailscaled --state=/var/lib/tailscale/tailscaled.state >/dev/console 2>&1 &
    sleep 2
    if [ -f "$WS/tailscale-authkey" ]; then
      KEY=$(tr -d '\n' <"$WS/tailscale-authkey")
      tailscale up --authkey="$KEY" --hostname=microvm 2>&1 | sed 's/^/[net] /'
    else
      echo "[net] no $WS/tailscale-authkey — running 'tailscale up' (login URL below)"
      tailscale up 2>&1 | sed 's/^/[net] /'
    fi
    ;;
  *)
    exit 0
    ;;
esac
