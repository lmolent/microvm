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

# MODE may be a comma-separated list (vpn: [tailscale, openconnect]).
for _mode in $(busybox printf '%s' "$MODE" | busybox tr ',' ' '); do
case "$_mode" in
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
    # --no-logs-no-support: no telemetry upload to log.tailscale.com;
    # local diagnostics still go to the serial console.
    tailscaled --no-logs-no-support --state=/var/lib/tailscale/tailscaled.state >/dev/console 2>&1 &
    busybox sleep 2
    HOST=$(busybox cat /proc/cmdline 2>/dev/null | busybox tr ' ' '\n' | busybox sed -n 's/^microvm\.name=//p' | head -1)
    [ -n "$HOST" ] || HOST=$(busybox cat /proc/sys/kernel/hostname 2>/dev/null || echo microvm)
    KEYFILE=""
    for _k in "$VPN_DIR"/ts-authkey "$WS"/tailscale-authkey; do
      [ -f "$_k" ] && KEYFILE="$_k" && break
    done
    # Flags from the hostvpn ts-flags file (vpn.tailscale: in config)
    # or $TS_LOGIN_SERVER; one flag per line, passed through verbatim.
    FLAGS=""
    if [ -f "$VPN_DIR/ts-flags" ]; then
      FLAGS=$(busybox cat "$VPN_DIR/ts-flags")
    elif [ -n "${TS_LOGIN_SERVER:-}" ]; then
      FLAGS="--login-server=$TS_LOGIN_SERVER"
    fi
    if [ -n "$KEYFILE" ]; then
      KEY=$(tr -d '\n' <"$KEYFILE")
      # shellcheck disable=SC2086
      tailscale up --authkey="$KEY" --hostname="microvm-$HOST" $FLAGS 2>&1 | sed 's/^/[net] /'
    else
      echo "[net] no ts-authkey — running 'tailscale up' (login URL below)"
      # shellcheck disable=SC2086
      tailscale up $FLAGS 2>&1 | sed 's/^/[net] /'
    fi
    # Gate MICROVM_READY on the backend actually being up (15s max).
    _i=0
    while [ "$_i" -lt 15 ]; do
      if tailscale status --json 2>/dev/null | busybox grep -q '"BackendState": *"Running"'; then
        break
      fi
      busybox sleep 1
      _i=$((_i + 1))
    done
    tailscale status --json 2>/dev/null | busybox grep -q '"BackendState": *"Running"' \
      || echo "[net] WARNING: tailscale backend not Running after 15s"
    # Gateway subnet router: enable forwarding into the VPN tunnel.
    [ -x /usr/local/sbin/microvm-gw-forward ] && /usr/local/sbin/microvm-gw-forward
    # Gateway SOCKS5 proxy for egress `via:` routing: serve only on the
    # tailscale IP (never 0.0.0.0). microvm-gw-connect is staged only
    # for gateway VMs, so its presence marks this VM as a gateway.
    # It reads /run/microvm-gw/resolv.conf per connection, so starting
    # before `gw login` is safe; the VPN DNS appears with vpnc-script.
    if [ -x /usr/local/sbin/microvm-gw-connect ] && [ -x /usr/local/sbin/microvm-gateway-proxy ]; then
      # The Tailscale IP can appear after the backend reports Running;
      # retry briefly instead of leaving the gateway down until restart.
      _TS_IP=""
      _i=0
      while [ "$_i" -lt 30 ]; do
        _TS_IP=$(tailscale ip -4 2>/dev/null | busybox head -n 1)
        [ -n "$_TS_IP" ] && break
        busybox sleep 1
        _i=$((_i + 1))
      done
      if [ -n "$_TS_IP" ]; then
        /usr/local/sbin/microvm-gateway-proxy --listen "$_TS_IP:1080" --health "$_TS_IP:1081" >/dev/console 2>&1 &
        echo "[net] microvm-gateway-proxy on $_TS_IP:1080 (health :1081)"
      else
        echo "[net] WARNING: no tailscale IP after 30s — microvm-gateway-proxy not started"
      fi
    fi
    ;;
  openconnect)
    echo "[net] openconnect ready (manual connect: sudo openconnect --protocol=fortinet <server>)"
    ;;
  ocserv)
    echo "[net] ocserv ready (server; set up manually, see e2e-gateway.sh)"
    ;;
  *)
    ;;
esac
done
