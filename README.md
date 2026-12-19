# microvm

A tiny wrapper for running QEMU microVMs on Linux/KVM: guest rootfs images from
parametric **templates** (Debian/Ubuntu/Alpine), a custom monolithic **LTS**
guest kernel, RW shared host directories, virtio-mem memory that grows to a
ceiling, and SSH/serial access.

The binary only ever **runs** VMs. It finds the guest kernel and rootfs image in
a local cache or downloads prebuilt ones — it never builds them. Producing those
artifacts is a separate, optional step (`make kernel` / `make image` from a
source checkout) that works **without root** (rootless podman, `mkfs.ext4 -d`
under `podman unshare`).

## Quick start

```bash
go build -o microvm ./cmd/microvm        # or: go install ./cmd/microvm
mkdir myproj && cd myproj
microvm config init                      # writes ./microvm.yaml
microvm start devbox                     # fetches kernel+image on first run (cached afterwards)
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
scanning, ~14 MB `bzImage`. It tracks an **LTS (longterm maintenance)** release
pinned in `kernel.version` and kept current by Renovate.

The binary never builds the kernel. At `start` it finds the kernel in
`~/.cache/microvm/kernel-<version>-<hash>/` or downloads a prebuilt one from
`kernel.url`; `microvm kernel status` shows what is cached and the newest LTS
available. To build your own from a source checkout, run `make kernel` — it
needs `gcc make flex bison bc xz` + `libssl-dev` + `libelf-dev` headers, and
anything missing is reported with an `apt install` hint.

## Rootfs images

Guest rootfs images are built from parametric **templates**. The binary never
builds them: at `start` it finds the image in
`~/.cache/microvm/images/<template>-<vpn>-<user>-<uid>/` or downloads a prebuilt
one from `image_url`; `microvm image show` lists what is cached.

To build your own from a source checkout, run `make image` (or
`scripts/build-image.sh`). It:

1. pulls the template's base image (package manager detected: apt / apk / dnf)
2. provisions **at build time** (`RUN` in the Containerfile): installs
   openssh/busybox/iproute2/**sudo**, optional wireguard-tools or tailscale,
   creates the guest user (uid/gid matched to your host user so RW shares work),
   enables passwordless sudo, hardens sshd, prepares `/workspace`
3. exports the filesystem (`podman create` + `export`, never started) into an
   ext4 disk image (`mkfs.ext4 -d` under `podman unshare`, so files are
   root-owned and setuid bits — sudo — survive)

SSH keys are **not** baked into the image: they are served read-only over a 9P
share and reconciled into `authorized_keys` at every boot, so one cached image
works for any key set.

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

### One-command dev workflow

`microvm shell` with **no name** is project mode: it uses the single VM defined
in `./microvm.yaml` (or an ad-hoc VM named after the current directory when
there is no project config), starts it if needed, and mounts the current
directory at `guest:/workspace` (unless a shared dir is already configured).
So this is the whole workflow:

```bash
cd myproject
microvm shell        # boot (if needed) + drop into a console with . mounted
```

With several VMs in the project config, name the one you want:
`microvm shell <vm>`.

### Dev environments via mise

Guest images ship [mise](https://mise.jdx.dev) (pinned in `mise.version`), so a
project's `mise.toml` sets up its toolchain inside the VM:

```bash
cd myproject            # contains mise.toml
microvm shell           # VM boots with this directory at guest:/workspace
cd /workspace
mise install            # installs the tools from mise.toml (needs network)
```

- Installed tools live in the guest rootfs: they persist across VM restarts
  and are shared by all VMs of the same template (a cache, not isolation).
- Tool shims are on `PATH` for every login shell (serial console and ssh).
- Rebuild images after changing `mise.version` or the provisioning scripts —
  `scripts/build-image.sh` detects source changes via a source hash and
  rebuilds automatically.

### GUI applications

`gui: true` gives a VM hardware-accelerated graphics and sound:

```yaml
vms:
  dev:
    template: debian
    gui: true
```

Build the GUI artifacts once (separate cache entries — headless VMs stay
minimal and fast):

```bash
make kernel-gui    # guest kernel: virtio-gpu + Intel HDA sound
make image-gui     # guest image: Mesa, waypipe, ALSA
```

What you get:

- **3D acceleration (virgl):** a `virtio-gpu` device whose 3D rendering is done
  by the host's `virglrenderer` on your real GPU. Guest Mesa reports
  `virgl (… radeonsi …)` — verified on an AMD/radeonsi host.
- **Sound:** an Intel HDA card routed to the host audio server (PipeWire) via
  QEMU's `-audiodev pipewire`.
- **Display:** the image ships `waypipe` to forward a single Wayland app to the
  host compositor; the VM itself stays headless (no QEMU window).

Notes:

- busybox guests have no udev, so init makes `/dev/dri/*` and `/dev/snd/*`
  accessible to the guest user (an isolated single-user microVM).
- The GUI kernel needs `CONFIG_SND_HDA_GENERIC` — QEMU's emulated HDA codec
  (vendor `0x1af4`) is matched by the generic codec parser.

## Runtime notes

- Uses `podman` when available, else a working `docker` (a broken
  `DOCKER_HOST` docker shim will be reported, not silently used).
- `-machine q35` is the default (required for virtio-mem); `machine: microvm`
  gives a minimal device model but only supports balloon memory.
- QMP runs on a unix socket in the per-VM state dir
  (`~/.local/state/microvm/<vm>/`, mode 0700); stop is graceful
  (`system_powerdown`) and escalates to SIGTERM/SIGKILL.
