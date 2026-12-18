# microvm

A tiny wrapper for running QEMU microVMs on Linux/KVM: guest rootfs images built
from parametric **templates** (Debian/Ubuntu/Alpine) via rootless containers, a
custom monolithic guest kernel, RW shared host directories, virtio-mem memory
that grows to a ceiling, and SSH/serial access.

Everything works **without root** (container builds via rootless podman, ext4
images via `mkfs.ext4 -d` under `podman unshare`, kernel via a local cached
build).

## Quick start

```bash
go build -o microvm ./cmd/microvm        # or: go install ./cmd/microvm
mkdir myproj && cd myproj
microvm config init                      # writes ./microvm.yaml
microvm start devbox                     # builds kernel+image on first run (~5-10 min, cached afterwards)
microvm ssh devbox                       # ssh into it (or ssh vm-devbox after config-install)
microvm stop devbox
```

## Configuration

Two YAML layers, deep-merged (project overrides global):

- global: `~/.config/microvm/config.yaml`
- project: `./microvm.yaml` (or `.yml`) in the current directory

`microvm config` prints a fully commented example; `microvm config init`
writes it. See the template for every field. Essentials:

```yaml
defaults:
  template: debian               # guest image template (debian | ubuntu | alpine)
  cpus: 2
  mem: 512M                      # boot memory (virtio-mem requested size)
  max_mem: 4G                    # ceiling the guest can grow to (see memory modes)
  memory_mode: virtio-mem        # virtio-mem (default, grows to max_mem) | balloon (fixed mem)
  shared: ~/work                 # host dir mounted RW at guest:/workspace
  vpn: none                      # none | wg | tailscale
  ssh:
    user: guest
    port: auto                   # auto-assign from 2200+
    keys: [~/.ssh/id_ed25519.pub]

vms:
  devbox: { }                    # inherits defaults
  vpnbox:
    template: alpine
    vpn: wg
    shared: ~/.wireguard
    forwards: ["51820:51820/udp"]
```

Templates live in `templates/Containerfile.<name>` (embedded in the binary) and
can be overridden per-user at `~/.local/share/microvm/templates/` or system-wide
at `/usr/share/microvm/templates/`. A template is a Containerfile that owns the
`FROM` line and any pre-provisioning customization; microvm appends its own
provisioning (packages, user, sudo, ssh keys) at build time. List them with
`microvm template list`, inspect one with `microvm template show <name>`.

Commands: `microvm check` (validate + show merged VMs), `list`, `status`,
`start`, `stop`, `logs`, `shell`, `balloon`, `ssh`, `run` (ad-hoc VM without
config), `kernel`, `image`, `config`, `template`.

## Kernel

Guests boot a purpose-built **monolithic** kernel: virtio (blk/net/9p/balloon/
mem/rng), 9P, TUN, WireGuard, ext4 — all built-in (`=y`), no modules, no init
scanning, ~14 MB `bzImage`.

- `microvm kernel build [--version latest]` builds once into
  `~/.cache/microvm/kernel-<version>-<hash>/`.
- When missing at `start`, behaviour is governed by `kernel.autobuild`:
  `prompt` (default; asks in a TTY, builds with a stderr warning when piped),
  `always` (quiet), `never` (error).
- Builds need `gcc make flex bison bc xz` + `libssl-dev` + `libelf-dev`
  headers. Anything missing is reported with an `apt install` hint
  (`microvm kernel status` shows the dependency state).

## Rootfs images

`microvm image build --template <name>` (or automatically at `start`):

1. the template's base image is pulled (package manager detected: apt / apk / dnf)
2. provisioning runs **at build time** (`RUN` in the Containerfile): installs
   openssh/busybox/iproute2/**sudo**, optional wireguard-tools or tailscale,
   creates the guest user (uid/gid matched to your host user so RW shares work),
   injects your pubkey(s), enables passwordless sudo, hardens sshd, prepares
   `/workspace`
3. the fully provisioned filesystem is exported (`podman create` + `export`,
   never started) and turned into an ext4 disk image (`mkfs.ext4 -d` under
   `podman unshare`, so files are root-owned and setuid bits — sudo — survive)

Artifacts are cached by content hash under `~/.cache/microvm/images/`.
`--pull` re-fetches the base; changing any input (template, keys, user, ...)
rebuilds automatically.

The guest user is in the `sudo` group with a NOPASSWD sudoers drop-in — safe
because KVM isolates the guest root from the host. sshd runs key-only.

## Memory

- `memory_mode: virtio-mem` (default): the guest boots with a small base and a
  virtio-mem device; it sees ~`mem` at boot and can grow/shrink towards
  `max_mem` from inside the guest (blocks are onlined as movable). This is the
  mode that actually uses `max_mem`. Note: virtio-mem memory lives above the
  4G boundary, so the guest kernel enables SWIOTLB DMA bounce buffers (~64M
  reserved) — a fixed cost of having addressable memory above 4G.
- `memory_mode: balloon`: the guest gets exactly `mem` at boot; a virtio-balloon
  device with free-page reporting lets QMP manage memory pressure
  (`microvm balloon <vm> <bytes>`; bigger value = guest gives up that much).
  `max_mem` is unused in this mode.

virtio-mem requires a machine type other than `microvm` (QEMU's microvm machine
supports no hotplug), so the default machine is `q35`. `machine: microvm` is
still available for a minimal device model, but then only `balloon` memory mode
works.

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
- `-machine q35` is the default (required for virtio-mem); `machine: microvm`
  gives a minimal device model but only supports balloon memory.
- QMP runs on a unix socket in the per-VM state dir
  (`~/.local/state/microvm/<vm>/`, mode 0700); stop is graceful
  (`system_powerdown`) and escalates to SIGTERM/SIGKILL.
