#!/usr/bin/env bash
# E2E test for the builtin k3s preset: prebuild the recipe, boot a named
# VM on the busybox-init Debian base, wait for the k3s node to go Ready,
# deploy nginx and confirm its pod runs. First boot pulls k3s system
# images into the per-VM overlay (minutes); later boots reuse the
# containerd store.
#
# Usage: scripts/e2e-k3s.sh [path-to-microvm-binary]
# Requires: KVM, qemu, podman (for image builds), network.
set -euo pipefail

BIN="${1:-$(pwd)/microvm}"
case "$BIN" in
  /*) ;;
  *) BIN="$(pwd)/$BIN" ;;
esac
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d /tmp/microvm-e2e-k3s.XXXXXX)"
VM="k3s-e2e"
trap '"$BIN" rm -f "$VM" >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT
KVER=$(tr -d '[:space:]' < "$SCRIPT_DIR/../kernel.version" 2>/dev/null || true)

mkdir -p "$WORK/work"
ssh-keygen -t ed25519 -N '' -f "$WORK/testkey" -q

cat > "$WORK/microvm.yaml" <<EOF
version: 1
defaults:
  kernel:
    version: $KVER
  ssh:
    user: guest
    port: auto
    keys:
      - $WORK/testkey.pub
vms:
  $VM:
    use: [k3s]
    k3s_manifests: k8s
    shared: $WORK/work
EOF
mkdir -p "$WORK/work/k8s"
cat > "$WORK/work/k8s/nginx.yaml" <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx
  labels:
    app: nginx
spec:
  replicas: 1
  selector:
    matchLabels:
      app: nginx
  template:
    metadata:
      labels:
        app: nginx
    spec:
      containers:
        - name: nginx
          image: nginx:1.27
YAML
cd "$WORK"

echo "== kernel (cache hit expected)"
"$SCRIPT_DIR/build-kernel.sh" >/dev/null
echo "== image (debian, cache hit expected)"
"$SCRIPT_DIR/build-image.sh" debian guest "$(id -u)" "$(id -g)" >/dev/null
echo "== prebuild k3s recipe"
"$BIN" template build k3s

echo "== start $VM"
"$BIN" run -d --name "$VM" .

echo "== wait for k3s node Ready"
for _ in $(seq 1 240); do
  if "$BIN" exec "$VM" -- sudo kubectl --kubeconfig=/etc/rancher/k3s/k3s.yaml get nodes --no-headers 2>/dev/null | grep -q ' Ready'; then
    echo "OK: node Ready"
    break
  fi
  sleep 5
done
"$BIN" exec "$VM" -- sudo kubectl --kubeconfig=/etc/rancher/k3s/k3s.yaml get nodes --no-headers | grep -q ' Ready' \
  || { echo "FAIL: k3s node not Ready"; "$BIN" exec "$VM" -- sudo tail -40 /var/log/k3s.log || true; "$BIN" logs "$VM" 2>/dev/null | tail -40 || true; exit 1; }

echo "== preseeded nginx (k3s_manifests: k8s, staged into k3s manifests dir, no kubectl)"
for _ in $(seq 1 60); do
  if "$BIN" exec "$VM" -- sudo kubectl --kubeconfig=/etc/rancher/k3s/k3s.yaml get pods -l app=nginx --no-headers 2>/dev/null | grep -q ' Running'; then
    echo "OK: nginx pod Running"
    echo "== E2E K3S PASS"
    exit 0
  fi
  sleep 5
done
echo "FAIL: nginx pod not Running"
"$BIN" exec "$VM" -- sudo kubectl --kubeconfig=/etc/rancher/k3s/k3s.yaml get pods -l app=nginx || true
exit 1
