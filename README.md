# microvm

A tiny wrapper for running QEMU microVMs on Linux/KVM: parametric guest rootfs
images built from any container base image, a custom monolithic guest kernel,
RW shared host directories, virtio-balloon memory control and SSH/serial access.

Everything works **without root** (container builds via rootless podman, ext4
images via `mkfs.ext4 -d`, kernel via a local cached build).

## Quick start

```bash
go build -o microvm ./cmd/microvm        # or: go install ./cmd/microvm
mkdir myproj && cd myproj
microvm template init                     # writes ./microvm.yaml
microvm start devbox                      # builds kernel+image on first run (~5-10 min, cached afterwards)
microvm ssh devbox                        # ssh into it (or ssh vm-devbox after config-install)
microvm stop devbox
```

## Configuration

Two YAML layers, deep-merged (project overrides global):

- global: `~/.config/microvm/config.yaml`
- project: `./microvm.yaml` (or `.yml`) in the current directory

`microvm template` prints a fully commented example; `microvm template init`
writes it. See the template for every field. Essentials:

```yaml
defaults:
  base: debian:trixie-slim    # OCI base image (podman/docker pullable, or local)
  cpus: 2
  mem: 512M                   # boot memory
  max_mem: 4G                 # ceiling (see memory modes)
  shared: ~/work              # host dir mounted RW at guest:/workspace
  vpn: none                   # none | wg | tailscale
  ssh:
    user: guest
    port: auto                # auto-assign from 2200+
    keys: [~/.ssh/id_ed25519.pub]

vms:
  devbox: { }                 # inherits defaults
  vpnbox:
    base: alpine:3.22
    vpn: wg
    shared: ~/.wireguard
    forwards: ["51820:51820/udp"]
```

Commands: `microvm check` (validate + show merged VMs), `list`, `status`,
`start`, `stop`, `logs`, `shell`, `balloon`, `ssh`, `run` (ad-hoc VM without
config), `kernel`, `image`.

## Kernel

Guests boot a purpose-built **monolithic** kernel: virtio (blk/net/9p/balloon/
mem/rng), 9P, TUN, WireGuard, ext4 — all built-in (`=y`), no modules, no init
scanning, ~14 MB `bzImage`.

- `microvm kernel build [--version latest]` builds once into
  `~/.cache/microvm/kernel-<version>-<hash>/`.
- When missing at `start`, behaviour is governed by `kernel.autobuild`:
  `prompt` (default; asks in a TTY, builds with a stderr warning when piped),
  `always` (quiet), `never` (error).
- Builds need `gcc make flex bison bc` + libssl/libelf headers. libelf is
  auto-provisioned into the cache from .debs when absent; anything else
  missing is reported with an `apt install` hint.

## Rootfs images

`microvm image build` (or automatically at `start`):

1. base image (any OCI image; the package manager is detected: apt / apk / dnf)
2. container runs a provisioning script: installs openssh/busybox/iproute2,
   optional wireguard-tools or tailscale, creates the guest user, injects your
   pubkey(s), hardens sshd, prepares `/workspace`
3. the container filesystem is exported and turned into an ext4 disk image
   (`mkfs.ext4 -d`, no root, no loop devices)

Artifacts are cached by content hash under `~/.cache/microvm/images/`.
`--pull` re-fetches the base; changing any input rebuilds automatically.

Notes for rootless-built images: file ownership inside the guest becomes your
uid (files created by the provisioning container stay root-owned); setuid bits
are dropped. sshd runs with key-only auth, which is unaffected.

## Memory

- `memory_mode: balloon` (default): the guest gets exactly `mem` at boot; a
  virtio-balloon device with free-page reporting lets QMP/Guest manage memory
  pressure (`microvm balloon <vm> <bytes>`; bigger value = guest gives up that
  much). Host-side RSS is whatever the guest actually touches.
- `memory_mode: virtio-mem`: 256M base + virtio-mem extents up to `max_mem`;
  the guest grows/shrinks memory from inside (see virtio-mem documentation).
  `microvm balloon` does not apply in this mode.

## Shared directories

Each VM's `shared` dir is mounted at guest `/workspace`, read-write, over
virtio-9p. SSH keys for the VM are additionally served read-only via a second
9p share and reconciled into `authorized_keys` at every boot
(`microvm ssh key add <vm> <file>` stages keys for the next start).

## VPN

- `vpn: wg` — install wireguard-tools and, at boot, bring up any
  `/workspace/wg*.conf` with `wg-quick`.
- `vpn: tailscale` — install tailscale; autostart `tailscaled` and `tailscale
  up`. Put an auth key at `/workspace/tailscale-authkey` to join unattended,
  otherwise the login URL appears on the serial console (`microvm logs <vm>`).

The guest uses QEMU user-mode networking by default (outbound NAT);
`forwards:` publishes guest ports on 127.0.0.1 of the host.

## SSH

Aliases live in a generated `~/.config/microvm/ssh_config` (VM as `vm-<name>`).
Nothing touches your `~/.ssh/config` until you run it yourself:

```bash
microvm ssh config-install     # adds a marker-delimited Include line
... use: ssh vm-devbox
microvm ssh config-uninstall   # removes exactly that block
```

Direct usage without any install: `microvm ssh <vm>` / `microvm ssh <vm> -- <cmd>`.

## Console

`microvm shell <vm>` attaches the serial console (raw terminal; detach with
Ctrl-]). `microvm logs <vm>` tails the console log. The busybox init prints
`MICROVM_READY` and starts getty+sshd; `init: auto` picks systemd when the base
image provides it.

## Runtime notes

- Uses `podman` when available, else a working `docker` (a broken
  `DOCKER_HOST` docker shim will be reported, not silently used).
- `-machine microvm` is used by default (minimal device model, no BIOS);
  falls back per-config via `machine: q35`.
- QMP runs on a unix socket in the per-VM state dir
  (`~/.local/state/microvm/<vm>/`); stop is graceful (`system_powerdown`) and
  escalates to SIGTERM/SIGKILL.
