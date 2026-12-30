#!/usr/bin/env bash
# Local Headscale for real tsnet integration tests (issue #17).
#
# Usage: scripts/headscale-local.sh [start|stop|key]
#   start  configure + start a local Headscale on 0.0.0.0:8080 (embedded
#          DERP, region 999 — region 0 is reserved and breaks netcheck)
#   stop   stop the server
#   key    print a fresh reusable preauth key for user lm
#
# Requires the headscale binary (>= 0.29) on PATH.
set -euo pipefail

DIR="${HEADSCALE_DIR:-/tmp/opencode/headscale}"
HOST_IP="${HEADSCALE_HOST_IP:-$(hostname -I | awk '{print $1}')}"
URL="${HEADSCALE_URL:-http://$HOST_IP:8080}"

case "${1:-start}" in
start)
  mkdir -p "$DIR"
  cat > "$DIR/config.yaml" <<EOF
server_url: $URL
listen_addr: 0.0.0.0:8080
unix_socket: $DIR/headscale.sock
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
noise:
  private_key_path: $DIR/noise_private.key
database:
  type: sqlite
  sqlite:
    path: $DIR/db.sqlite
log:
  level: info
derp:
  urls: []
  server:
    enabled: true
    region_id: 999
    region_name: local
    listen_addr: 0.0.0.0:3478
    stun_listen_addr: 0.0.0.0:3478
    private_key_path: $DIR/derp.key
dns:
  override_local_dns: false
  nameservers:
    global: []
  # MagicDNS is required for broker `tsnet` dialing <gateway VM name>:1080
  # by name (egress via: routing).
  magic_dns: true
  base_domain: tailnet.internal
policy:
  mode: file
  path: $DIR/policy.json
tls:
  letsencrypt:
    enabled: false
EOF
  printf '{"groups":{},"hosts":{},"acls":[{"action":"accept","src":["*"],"dst":["*:*"]}]}' > "$DIR/policy.json"
  [ -f "$DIR/noise_private.key" ] || headscale -c "$DIR/config.yaml" generate private-key 2>/dev/null | grep '^privkey:' > "$DIR/noise_private.key"
  [ -f "$DIR/derp.key" ] || headscale -c "$DIR/config.yaml" generate private-key 2>/dev/null | grep '^privkey:' > "$DIR/derp.key"
  chmod 600 "$DIR/noise_private.key" "$DIR/derp.key"
  pgrep -x headscale | xargs -r kill 2>/dev/null || true
  sleep 1
  nohup headscale -c "$DIR/config.yaml" serve > "$DIR/server.log" 2>&1 &
  sleep 5
  headscale -c "$DIR/config.yaml" users create lm 2>/dev/null || true
  echo "Headscale up at $URL (log: $DIR/server.log)"
  ;;
stop)
  pgrep -x headscale | xargs -r kill 2>/dev/null || true
  ;;
key)
  headscale -c "$DIR/config.yaml" preauthkeys create --user 1 --reusable --expiration 24h 2>/dev/null | tail -1
  ;;
esac
