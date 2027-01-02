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

## Install

With [mise](https://mise.jdx.dev):

```bash
mise use -g github:lmolent/microvm     # works today, straight from Releases
mise use -g microvm                    # once the registry entry lands
```

### Until mise-versions indexes this repo

Until `mise-versions.jdx.dev` indexes `lmolent/microvm`, the `github:`
backend gets a 404 from the versions host, and fresh releases are
hidden by the default `minimum_release_age`. Install like this
instead (verified against the `v0.2.0` release):

1. One-time: ask GitHub directly instead of the versions host
   (writes `use_versions_host = false` to `~/.config/mise/settings.toml`):

   ```bash
   mise settings set use_versions_host false
   ```

2. Authenticate (avoids the unauthenticated GitHub rate limit;
   needs the [GitHub CLI](https://cli.github.com) logged in):

   ```bash
   export GITHUB_TOKEN="$(gh auth token)"
   ```

3. Install a pinned version, bypassing `minimum_release_age`:

   ```bash
   MISE_MINIMUM_RELEASE_AGE=0 mise use -g github:lmolent/microvm@0.2.0
   ```

Once the repo is indexed and the registry entry lands, plain
`mise use -g microvm` works with no setup.

The guest kernel and base images download automatically from this
repository's GitHub Releases (verified against `.sha256` sidecars) —
no local builds needed. To use your own artifacts, set `artifacts_url`
in `~/.config/microvm/config.yaml`, or set `source: local` in a VM
definition to build them with `make kernel` / `make image` instead.
The release asset is `microvm-linux-x86_64.tar.gz` (linux/amd64 only);
the mise registry proposal lives in `docs/mise-registry/microvm.toml`.

## Quick start

Zero-config — no config files needed. `microvm run .` opens a sandbox with
your current directory mounted at the same path inside the guest. SSH access
works out of the box: microvm generates its own keypair
(`~/.config/microvm/id_ed25519`) on first start and injects it together with
your `~/.ssh/*.pub` keys. Pass `-i <pub>` to use only one of your own:

```bash
cd ~/my-project
microvm run .                    # opencode + agy + tmux sandbox (built-in default template)
microvm run opencode .           # built-in template, no -t needed; runs `opencode`
microvm run agy .                # built-in template (isolated, no host keyring); runs `agy`
microvm run -t opencode,agy .    # compose templates explicitly
microvm run shell .              # plain interactive shell, bypassing `command:`
microvm run -d --name my-sandbox .  # keep it running in the background
microvm ls                       # list sandboxes
microvm rm my-sandbox            # remove it
```

Your personal defaults apply everywhere once you write them once:

```bash
microvm config init --global     # $XDG_CONFIG_HOME/microvm/config.yaml (default ~/.config/...)
microvm config init              # ./microvm.yaml (project-only needs)
microvm run -d --name devbox .   # fetches kernel+image on first run (cached afterwards)
microvm ssh devbox               # ssh into it (or ssh vm-devbox after config-install)
microvm stop devbox
```

`microvm config example` prints the full reference; `microvm template`
lists the built-in templates and `microvm template show <name>` shows one.

## v0.2.0 features

- **Egress broker**: `egress: balanced|deny|learn`, `egress_allow`/`egress_deny`,
  `egress_http_deny`, `egress_secrets` (host-side placeholder injection via selective TLS MITM),
  `oauth:`, `host_services:`, and `microvm egress check|status|log`.
- **Groups**: `groups:` in the global config with group-scoped secrets and
  `microvm run --group <name>`.
- **Gateways (`gw`)**: route egress through a gateway VM (`via: headscale:<vm>`).
- **Preview**: `microvm run --dry-run` prints the merged assembly plan
  without starting or writing anything.
- **Mounts**: `mode: seed` (first-boot only), `mode: mask` (bind-mount over a
  file such as `.env` without touching the host file), `secret:` mounts,
  and JSON `patch:` merge-patches.
- **Agents**: built-in `claude` and `codex` templates (telemetry off by
  default), `idle_timeout:`, and `ssh_agent_keys:` (filtered host agent,
  forwarded over SSH).

## Sandboxes (sbx-style)

`microvm run` treats a VM as a **sandbox**: a named, persistent environment you
create and reconnect to. The workspace directory is mounted at the **same
absolute path** inside the guest (sbx-style), so absolute paths in build output
also work on your host. Config-defined VMs use guest `/workspace` unless
`shared_at_host: true`.

```bash
microvm run --name my-sandbox .          # create + attach an interactive shell
microvm run --name my-sandbox ~/proj     # mount a different directory
microvm run --name x -- make build       # run a command (args after --) in the guest
microvm run -d --name srv .              # start in the background, return
microvm run --rm --name tmp .            # throwaway: state removed when the session ends
microvm run --clone --name feat .        # private git clone (host tree stays read-only)
microvm run --autostart --name srv .     # start this VM automatically at boot
microvm run --name x -w src .            # start the session in a subdirectory
microvm run --name x -e API_URL=... .    # set an env var in the session
microvm run --name x . ~/docs:ro         # extra read-only workspace
microvm run --name x . ~/data:/target    # extra workspace at a chosen guest path
```

The common flags have short forms: `-n`/`--name`, `-t`/`--template`, `-f`/`--from`,
`-d`/`--detach`, `-c`/`--cpus`, `-m`/`--mem`, `-M`/`--max-mem`, `-a`/`--autostart`,
`-l`/`--clone`, `-i`/`--ssh-key`, `-u`/`--ssh-user`, `-p`/`--forward`, `-r`/`--rm`,
`-w`/`--workdir`, `-e`/`--env` (e.g. `microvm run -n web -t debian -d .`).

**List and connect from anywhere.** `run .` names the sandbox after the current
directory, but sandboxes are machine-wide — from any directory, `microvm ls`
shows them all (running first) and `run --name`/`exec` drop you into the sandbox's
own workspace:

```bash
cd ~/project-a && microvm run -d --name a .   # start a background sandbox
cd /tmp && microvm ls                          # a is listed (running), wherever you are
microvm run --name a .                       # interactive shell in ~/project-a
microvm exec a -- make test                    # run a command in ~/project-a
```

Lifecycle and helpers:

```bash
microvm ls                 # list sandboxes (running first)
microvm run --name my-sandbox . # reconnect (start if stopped) + shell in the workspace
microvm run --name my-sandbox -w src .   # ... starting in a subdirectory
microvm exec my-sandbox -- make test    # run a command in the workspace
microvm exec -t my-sandbox -- bash     # interactive shell (tty) in the workspace
microvm exec -e K=V my-sandbox -- cmd   # with an env var; exit code propagates
microvm ls -o json   # detailed VM list (pid, template, vpn, ...)
microvm status devbox        # guest IP/hostname/load + VPN up/down (via qemu-ga)
microvm status devbox -o json
microvm cp ./f my-sandbox:/home/lm/proj/f   # copy files (one side <vm>:/path)
microvm stop my-sandbox    # stop (config VMs keep files; ad-hoc VMs are removed)
microvm rm my-sandbox      # remove the sandbox and all its state
microvm prune              # remove all stopped sandboxes (--dry-run / -n to preview)
microvm df                 # disk usage: base images, templates, kernels, overlays
```

`microvm status` talks to the guest agent over virtio-serial: it needs a `q35`
VM on an image built with `qemu-guest-agent` (rebuild with `make image`, or use
the next artifacts release). It reports a VPN as `up` when the interface and IP
are present (plus a route, when the guest reports one), and the rx/tx rates are
a hint from repeated runs — never a handshake proof.

A sandbox you **start** is stopped when its attached session ends; one that was
**already running** is left running when you join it; `-d` never stops it.
While running, sandboxes persist across terminals (their spec lives in the VM
state dir). **Ad-hoc** sandboxes (created by `run`, not defined in config) are
removed entirely on every stop — spec and disk overlay included — so the next
`run` starts fresh; **config-defined** VMs keep their state across stops.
`--autostart` registers a systemd user service so the VM starts at login (for
boot without login: `loginctl enable-linger $USER`).

### Templates and presets

Templates are declarative YAML (`templates:` in the global or project
config, or built-in templates in `internal/config/templates/*.yaml` (one file per template; drop-ins in `~/.config/microvm/templates/` or `<project>/.microvm/templates/`) — inspect
with `microvm template` / `microvm template show <name>`). A template
is one build recipe (`from:` / `use:` / `packages:` / `mise:` / `run:`)
plus runtime fields (`command:`, `mounts:`, `env:`). The built-in
`default` template (opencode + agy + tmux) applies to `run .` when no
config names anything; override it with your own `templates.default`
(project > global > builtin), or opt out with `use: []`.

```yaml
# $XDG_CONFIG_HOME/microvm/config.yaml (default ~/.config/...) — personal defaults, applied everywhere
use: [opencode, agy, git]
packages: [ripgrep, jq, tmux]
cpus: 4
mem: 4G
command: tmux new-session -A -s main
mounts:
  - ~/.tmux.conf:copy?

# ./microvm.yaml — project-only delta (flat, no defaults: wrapper needed)
packages: [build-essential, pkg-config, libssl-dev, postgresql-client]
mise: [node@22, pnpm]
forwards: [3000:3000]
env_file: [.env.example]

# Named setups compose templates; `from:` chains on another template.
templates:
  corp-k8s:
    from: debian
    use: [dev]
    mise: [kubectl, helm, k9s]
    mounts:
      - ~/.kube:ro?

vms:
  cluster-box:
    from: corp-k8s
    mem: 8G
```

`mise:` accepts a list (`[node@22, pnpm]`, bare names mean `@latest`),
a `{tool: version}` map, or `{use: [...]}`. Each template named by
`use:` (or `template:`) builds **once** into a cached `template-<name>`
recipe shared by every VM that uses it; global/project/VM build fields
stack on top as their own small cached recipes. `mounts:` and
`command:` can also be set per VM (VM wins over the template).

#### Mounts: `mode: rw | ro | copy`

String form `HOST[:TO][:rw|:ro|:copy][?]` or a mapping with
`host:`/`to:`/`mode:`/`optional:`/`inline:`/`keyring:`. `?` (or
`optional: true`) skips a missing host source. A `~/…` host without an
explicit `to:` targets the same `~/…` path in the guest. Directories
with `rw`/`ro` are live 9p shares; files (and `copy` directories) are
staged at **every start** and are writable inside the guest — restart
the VM to pick up host edits, no `reset` needed:

```yaml
mounts:
  - ~/.config/opencode:ro?      # live read-only share (guest user home)
  - ~/.local/share/opencode/auth.json:copy?   # refreshed writable copy
  - host: ~/.gemini/config
    mode: ro                    # mapping form, same target derivation
  - inline: |                   # written at every Start (0644, or 0444 with mode: ro)
      set -g mouse on
    to: ~/.tmux.conf
  - keyring: gemini/antigravity-unified   # OS keyring -> guest token (0600)
    to: ~/.gemini/antigravity-cli/antigravity-oauth-token
```

Build a template ahead of time with `microvm template build <name>`
(or on demand at first start); `template export <name> <out.qcow2>`
flattens its chain.

A workspace that is the host home or contains `~/.ssh`,
`~/.config/microvm` or the state dir is rejected by default
(`allow_sensitive: true` / `--allow-sensitive` overrides). Declarative
session env files go in config: `env_file:` (list) — CLI `--env-file`
and `-e` override.

### Secrets

`microvm secret` stores host-side values (read from stdin) in the OS
keyring when a session bus is available, falling back to 0600 files in
`~/.config/microvm/secrets/` on headless systems. Applicable secrets
(VM > group > global) are auto-injected into every session
(`run`/`attach`/`exec`) as plain env vars; an explicit `-e KEY=VALUE`
always wins, and a bare `-e VAR` resolves from the secret store
(then the host env). Secrets can be scoped: global by default,
`--vm <name>` for one VM, or `--group <name>` for every VM with
`group: <name>` in its config (or `--group` on `run`):

```bash
printf '%s' "$TOKEN" | microvm secret set TOKEN --group dev
microvm secret ls --vm balvm   # shows global + group + vm secrets that apply
microvm secret rm TOKEN [--vm|--group <name>]

microvm exec balvm -- env | grep TOKEN   # injected automatically
```

For host-side injection that keeps credentials out of the guest
entirely, use `egress_secrets:` with `egress: balanced|deny` — the
guest gets a random placeholder and the host broker substitutes the
real value for bound hosts only (see `microvm-egress-spec.md`).

`--from <template>` builds the sandbox on a template recipe (e.g. a VPN recipe):

```bash
microvm run --name work --from vpn-openconnect .
```

## Configuration

Two YAML files, deep-merged (project overrides global):

- global: `$XDG_CONFIG_HOME/microvm/config.yaml` (default
  `~/.config/microvm/config.yaml`)
- project: `microvm.yaml` (or `.yml`) — the nearest one at or above the
  current directory (searched upward)

`microvm config` prints a short quickstart; `microvm config example`
prints the full reference. `microvm config init` writes a flat project
`./microvm.yaml`, `config init --global` writes personal defaults, and
`--path P` writes to an explicit path (overwrite only with `--force`,
previous file kept as `.bak`). `--config PATH` (or
`MICROVM_CONFIG`) uses that file as the **sole** config — the project
it is not merged. Otherwise precedence: flag values >
`MICROVM_CPUS`/`MICROVM_MEM`/`MICROVM_BASE` (also for config-defined
VMs; `MICROVM_TEMPLATE` is create-only) > project > global > built-ins.
Configs written by `config init` are mode `0600`.

A project file is flat — top-level fields act as defaults, merged over
the global file; `defaults:`/`templates:`/`vms:` blocks still work
(flat fields and `defaults:` must not be mixed in one file):

```yaml
packages: [build-essential, pkg-config]
mise: [node@22, pnpm]
forwards: [3000:3000]
env_file: [.env.example]
```

Essentials:

```yaml
defaults:
  from: debian                   # rootfs template (debian | ubuntu | alpine)
  cpus: 2
  mem: 2G                        # boot memory (balloon size / virtio-mem requested)
  max_mem: 4G                    # ceiling the guest can grow to (see memory modes)
  memory_mode: balloon           # balloon (default) | virtio-mem (host-resized)
  shared: ~/work                 # host dir mounted RW at guest:/workspace
  vpn: none                      # none | wg | tailscale | openconnect (stacks a built-in VPN recipe)
  ssh:
    user: guest
    port: auto                   # auto-assign from 2200+; keys default to microvm's own keypair

vms:
  devbox: { }                    # inherits defaults
  vpnbox:
    from: alpine
    vpn:
      wg: {}
    shared: ~/.wireguard
    forwards: ["51820:51820/udp"]
```

Legacy aliases are still read (`base:` for `from:`, `template:` for a
preset name or an OS base) but `from:`/`use:`/`templates:` are canonical. Base images live in
`templates/Containerfile.<name>` (embedded in the binary) and can be
overridden per-user at `~/.local/share/microvm/templates/` or system-wide
at `/usr/share/microvm/templates/`. List them with `microvm template`,
inspect one with `microvm template show <name>`.

Commands: `microvm config check` (validate + show merged VMs, exit 1 on failure),
`ls`, `stop`, `logs`, `mem`, `ssh`, `run`, `exec`, `cp`, `kernel`, `image`,
`config`, `template`, `secret`, `df`, `doctor`, `completion`. Listing
commands accept `-o text|json|yaml` / `--json`.

Hidden (advanced) commands: `microvm ssh key` (stage pubkeys for injection
on next start), `microvm ssh config-install` / `config-uninstall` /
`refresh` (manage the generated `~/.ssh/config` include), and
`microvm patch <vm> [--apply]` (diff a clone-mode guest workspace against
the host repo).

## Kernel

Guests boot a purpose-built **monolithic** kernel: virtio (blk/net/9p/balloon/
mem/rng), 9P, TUN, WireGuard, ext4 — all built-in (`=y`), no modules, no init
scanning, ~14 MB `bzImage`. It tracks an **LTS (longterm maintenance)** release
pinned in `kernel.version` and kept current by Renovate.

The binary never builds the kernel. At `start` it finds the kernel in
`~/.cache/microvm/kernel-<version>-<hash>/` or downloads a prebuilt one from
`kernel.url`; `microvm kernel` shows what is cached and the newest LTS
available. To build your own from a source checkout, run `make kernel` — it
needs `gcc make flex bison bc xz` + `libssl-dev` + `libelf-dev` headers, and
anything missing is reported with an `apt install` hint.

## Rootfs images

Guest rootfs images are built from parametric **templates**. The binary never
builds them: at `start` it finds the image in
`~/.cache/microvm/images/<template>-<user>[-gui]/` or downloads a prebuilt
one (`image_url`, or the `artifacts_url` releases — see below); `microvm image
show` lists what is cached.

To build your own from a source checkout, run `make image` (or
`scripts/build-image.sh`). It:

1. pulls the template's base image (package manager detected: apt / apk / dnf)
2. provisions **at build time** (`RUN` in the Containerfile): installs
   openssh/busybox/iproute2/**sudo** plus `curl`, `wget` and `python3`
   (agents' web/API calls + guest network diagnostics),
   creates the guest user at a fixed uid 1000 (remapped to your host uid at
   boot, so one cached image serves every user), enables passwordless sudo,
   hardens sshd, installs **mise** system-wide at `/opt/mise` (shared package
   cache at `/var/cache/microvm`), prepares `/workspace`
3. exports the filesystem (`podman create` + `export`, never started) into a
   20 GiB ext4 image (`mkfs.ext4 -d` under `podman unshare`, so files are
   root-owned and setuid bits — sudo — survive), then compresses it to the
   immutable `base-<hash12>.qcow2`

SSH keys are **not** baked into the image: they are served read-only over a 9P
share and reconciled into `authorized_keys` at every boot, so one cached image
works for any key set.

The guest user is in the `sudo` group with a NOPASSWD sudoers drop-in — safe
because KVM isolates the guest root from the host. sshd runs key-only.

The base image is an **immutable zstd-compressed `qcow2`** (`base-<hash12>.qcow2`,
mode `0444`, ~5-6× smaller than raw — a Debian rootfs is ~120 MB for a 20 GiB
virtual disk). Each VM gets its own **writable `qcow2` overlay**
(`~/.local/state/microvm/<vm>/disk.qcow2`) backed by the shared base, so many VMs
share one base safely, a rebuild never corrupts existing VMs, and the disk is
**elastic** (`discard=unmap` + guest `fstrim` punch freed blocks back into the
host file). `microvm image prune` deletes base images nothing references anymore.

## Prebuilt artifacts (downloads instead of builds)

Building the kernel / base image locally needs gcc + podman. Set `artifacts_url`
(the GitHub Releases base of the `microvm-artifacts` repo) and `microvm` will
download prebuilt ones instead, verifying each against its `.sha256` sidecar:

```yaml
artifacts_url: https://github.com/<owner>/microvm-artifacts/releases/download
```

- kernels resolve to `<artifacts_url>/k-<version>-<hash12>/bzImage` (the hash is
  computed locally — `sha256(version + fragment)` — so it always matches);
- base images resolve to `<artifacts_url>/i-<template>[-gui]-latest/`
  (a moving release tag; `meta.json` carries the identity).

Per-VM policy via `kernel.source` / `image_source`: `auto` (default — cache,
then download, then point at `make kernel` / `make image`), `local` (never
download), `download` (require a URL). Explicit `kernel.url` / `image_url`
override the artifacts pattern (`{version}` / `{hash}` placeholders ok).

## Templates (stacked recipes)

Reusable, content-addressed **qcow2 deltas** stack on the base image and on each
other — a Merkle hash (`sha256(parentHash + canonical spec)`) makes each recipe a
distinct, independently cacheable, immutable artifact. A VM references one via
`from:`; the chain is built bottom-up on demand by **ephemeral KVM builder VMs**
(no podman at runtime):

```yaml
templates:
  build-essential:
    from: debian                 # base template, or another template
    packages: [build-essential, git, ripgrep, jq]
    mise: [node@22, python@3.12]
  opencode:
    from: build-essential
    use: [dev]                   # compose mixins instead of chaining only
    run: npm install -g opencode-ai

vms:
  dev:
    from: opencode               # the VM boots on the opencode recipe
```

`microvm template` shows recipes (built-ins marked `(builtin)`),
`template build <name>` builds a chain, and
`template export <name> <out.qcow2>` flattens a chain into one
self-contained image.

### Built-in templates

Built-in YAML templates ship with the binary — `dev`/`dev-essentials` for
the things mise cannot install (system packages via `run:`), plus
`opencode`, `agy`, `claude`, `codex`, `git`, `compose`, `k3s` and `default`. Built-in AI-agent templates disable client telemetry by default (e.g. Claude's `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`); `egress: balanced` is the second line of defence.

```yaml
vms:
  dev:
    use: [dev-essentials]        # git, ripgrep, fd, jq, yq, curl, vim, tmux, htop,
                                 # build tools, gdb, strace, lsof + podman (rootless)
```

Everything mise can install (languages, CLIs, agents) belongs to **mise**,
not recipes — it versions and upgrades tools, while recipes freeze system state.

#### Docker Compose stacks

The built-in `compose` preset runs a real Docker Compose stack inside the
guest: Docker Engine + the official `docker compose` plugin from Docker's
apt repo (neither the Ubuntu nor the Debian archive ships
`docker-compose-plugin`), rootful inside the KVM-isolated guest. On boot the busybox init starts `dockerd` and runs
`docker compose up -d` for the `compose:` file in the shared workspace, in
the background so a first image pull never delays `MICROVM_READY`. Prebuild
once with `microvm template build compose`; later boots reuse the image
store in the per-VM overlay. Container published ports map to the guest;
forward them to the host with `forwards:`:

```yaml
vms:
  stack:
    use: [compose]            # docker.io + docker-compose-plugin, egress: balanced
    forwards: ["18080:8080"]  # host:guest — guest port = compose `ports:` target
```

```bash
microvm run -d --name stack .   # first run: recipe build + image pull; then fast
curl http://127.0.0.1:18080/    # the stack, without touching the host OS
microvm exec stack -- docker compose ps
```

Named volumes and the Docker image store live in the VM overlay, so use a
config-defined VM (not `--rm`) for persistence. Containers share the guest
kernel — host isolation comes from KVM, containers inside one VM do not
isolate from each other.

#### Single-node Kubernetes (k3s)

The built-in `k3s` preset boots a Debian guest with k3s + kubectl
installed via mise (pinned, checksum-verified by the aqua backend) and
autostarts `k3s server` from busybox init — no systemd. The guest
kernel carries the container block (namespaces, cgroups v2, overlayfs,
bridge, BPF) built in, so no modules are needed; the host needs nothing
but QEMU. The API is forwarded on `127.0.0.1:6443`. Prebuild once with
`microvm template build k3s`; first boot pulls system images into the
per-VM overlay, later boots reuse the containerd store — keep the VM
config-defined (not `--rm`) for persistence:

```yaml
vms:
  cluster:
    use: [k3s]               # 2 CPUs / 3G / 40G, API forwarded on 6443
```

```bash
microvm template build k3s        # prebuild the recipe (minutes, once)
microvm run -d --name cluster .   # first boot pulls k3s system images
microvm exec cluster -- sudo kubectl --kubeconfig=/etc/rancher/k3s/k3s.yaml get nodes   # node Ready
```

Fetch the kubeconfig with
`microvm exec cluster -- sudo cat /etc/rancher/k3s/k3s.yaml` and point
`server:` at `https://127.0.0.1:6443`. Live test: `scripts/e2e-k3s.sh`.

Preseed apps from the workspace — `k3s_manifests:` (a YAML file or
directory, workspace-relative) is staged into k3s's own
`/var/lib/rancher/k3s/server/manifests` dir at boot, so k3s applies
it itself as AddOns (no `kubectl` call, no waiting for the API):

```yaml
vms:
  cluster:
    use: [k3s]
    k3s_manifests: k8s   # ./k8s/*.yaml in the shared workspace
```

`LoadBalancer` services stay `Pending` in this preset
(`--disable=servicelb`: klipper-lb needs `lsmod`, which cannot work
with `CONFIG_MODULES=n`); reach services via `forwards:` and
NodePort/ClusterIP instead.
Pods share the guest kernel — host isolation comes from KVM, pods in
one VM do not isolate from each other.

> **agy models in opencode (first run):** the `opencode-agy-auth` plugin
> registers `google-agy-acp/*` models only after the provider is
> connected once. In a fresh guest, run any `opencode` command first
> (so the plugin installs), then connect it — `agy` itself is already
> signed in via the staged keyring token:
>
> ```bash
> opencode auth login google-agy-acp   # pick "Google login"
> opencode models                      # google-agy-acp/* now listed
> ```
>
> The confirmation is stored in the guest's `opencode.db`, so it
> survives restarts of config-defined VMs but must be repeated in
> throwaway `--rm` sandboxes.

Recipes that work on a fresh base:

```bash
# languages (core tools)
mise install node@22 python@3.12 go@latest rust@latest

# cloud / forge CLIs (aqua backend)
mise install kubectl helm gh terraform terragrunt aws-cli glab tea

# AI agents (mise installs the native binaries — no Node/npm needed)
mise install opencode agy

# databases (system packages — add a recipe or install once)
microvm run --name db . -- sudo apt install -y postgresql redis-server
```

### VPN recipes

VPN clients are **recipes**, not base-image variants — there is exactly one
base image per template/user/gui, and `vpn: wg|tailscale|openconnect` (or
`--vpn`) stacks a built-in VPN recipe on top of whatever was resolved (plain
base or a user `from:` chain). The guest kernel carries `CONFIG_TUN` +
`CONFIG_WIREGUARD`, so the clients work from the recipe. Boot-time connect is
driven by `microvm.vpn=` on the kernel cmdline, and credentials are delivered
read-only via the `hostvpn` 9p share (never baked into images or recipes):

```bash
# WireGuard: conf file is delivered into the guest and brought up at boot
microvm run --name work --vpn wg --wg-conf ~/wg0.conf .

# Tailscale: daemon starts at boot; with an auth key (microvm secret set TS_AUTHKEY) it joins unattended
microvm run --name work --vpn tailscale .

# OpenConnect / FortiGate: tools only — connect interactively inside the guest
microvm run --name work --vpn openconnect .
# inside the guest:
sudo openconnect --protocol=fortinet vpn.firma.sk     # FortiGate SSL VPN
```

In config, the same selection works declaratively:

```yaml
vms:
  work:
    vpn:
      wg:
        vpn_conf: ~/wg0.conf
  net:
    vpn:
      tailscale:
        login_server: https://headscale.example
```

Tailscale nodes (guest `tailscaled` and the broker's `tsnet`) never upload
logs to `log.tailscale.com` — the guest starts with
`--no-logs-no-support` and the broker sets `TS_NO_LOGS_NO_SUPPORT`.

You can still define your own `templates:` recipes (e.g.
`from: vpn-openconnect` is not needed — `--vpn` already stacks the
built-in recipe) and compose them with other templates via `from:`.

## VM lifecycle

- `microvm reset <vm>` — discard the disk overlay (fresh guest state, base intact)
- `microvm rm <vm>` — remove the VM and all host state (overlay, keys, launchers)
- `microvm snapshot <list|create|restore|delete> <vm> [<tag>]` — qcow2 disk
  snapshots (stop the VM to mutate); instant rollback before a risky change
- `microvm image prune` — delete base images no VM or cache references anymore

Per-VM disk config:

- `disk: 30G` — grow the VM's qcow2 overlay beyond the base's virtual size (the
  guest expands the filesystem online at boot).
- `ephemeral: true` — run on a QEMU snapshot of the base: disk changes are
  discarded on stop (disposable VMs). `microvm run --rm` is the ad-hoc equivalent
  (plus it removes all host state when the guest powers off).

## Memory

- `memory_mode: balloon` (default): the guest gets exactly `mem` at boot; a
  virtio-balloon device with free-page reporting returns idle pages to the
  host automatically, so the guest sees the full `mem` (no OOM cap) while
  host RSS stays low when idle. QMP can also steer pressure manually
  (`microvm mem <vm> <bytes>`; bigger value = guest gives up that much).
  `max_mem` is unused in this mode.
- `memory_mode: virtio-mem`: the guest boots with a small base and a
  virtio-mem device; it sees ~`mem` at boot. `requested-size` is a host-side
  QOM property — the guest cannot grow into `max_mem` on its own; resize
  from the host with `microvm mem <vm> <size>` (QMP `qom-set`). Note:
  virtio-mem memory lives above the 4G boundary, so the guest kernel
  enables SWIOTLB DMA bounce buffers (~64M reserved) — a fixed cost of
  having addressable memory above 4G.

virtio-mem requires a machine type other than `microvm` (QEMU's microvm machine
supports no hotplug), so the default machine is `q35`. `machine: microvm` is
still available for a minimal device model, but then only `balloon` memory mode
works.

## Shared directories

A config-defined VM's `shared` dir is mounted at guest `/workspace` by
default (with `shared_at_host: true`, or for `microvm run` sandboxes,
at the same absolute host path instead). SSH keys for the VM are
additionally served read-only via a second 9p share and reconciled into
`authorized_keys` at every boot (`microvm ssh key add <vm> <file>` stages keys
for the next start).

`share_driver` selects the workspace transport:

- `auto` (default) — **virtiofs** when `virtiofsd` is installed (it is on most
  distros: `/usr/libexec/virtiofsd`), else virtio-9p. virtiofsd runs rootless
  (as your user), is started per-VM at `start` and killed at `stop` — no system
  daemon, no sudo.
- `virtiofs` — require virtiofs (fail hard when virtiofsd is missing).
- `9p` — force the legacy virtio-9p path.

`shared_mode` controls how `/workspace` relates to the host dir:

- `rw` (default) — read-write mount; guest edits land on the host.
- `ro` — read-only mount; the guest can read but not modify the host tree.
- `clone` — the host tree is mounted read-only at `/mnt/host` and cloned into the
  fast local `/workspace` ext4 at first boot. The guest edits a private copy and
  the host tree (and `.git/hooks`) are never touched; `origin` stays `/mnt/host`
  so `git fetch` sees host changes. Restarts keep the existing clone (local
  commits survive). Needs `git` in the guest (add it via a recipe/template);
  falls back to a read-only bind mount otherwise.

## VPN

`vpn:` mapping by kind (or `--vpn`) stacks a built-in VPN recipe on top
of the resolved base/`from:` chain — no separate base images. Credentials are
never baked in; they are delivered read-only via the `hostvpn` 9p share at
`/run/microvm-vpn` and connected at boot by `microvm-net-start`:

- `vpn.wg.vpn_conf: ~/wg0.conf` (or `--wg-conf`) — `wg-quick up` on boot.
  Falls back to any `wg*.conf` in the workspace.
- `vpn.tailscale` (with `TS_AUTHKEY` from `microvm secret set`) — `tailscaled`
  autostarts and `tailscale up` joins unattended; state persists
  in the VM overlay across restarts. Without a key, run `sudo tailscale up`
  once in the guest (login URL on the serial console).
  Tailscale tags are **not** part of the config: they come from a tagged
  preauth key (`headscale preauthkeys create --tags tag:<name> --reusable`,
  stored per VM with `microvm secret set TS_AUTHKEY --vm <name>`), or are
  assigned after registration with `headscale nodes tag -i <id> -t tag:<name>`.
  Sending `--advertise-tags` with an auth key is rejected by Headscale.
- `vpn.openconnect` — tools only; connect manually
  (`sudo openconnect --protocol=fortinet <server>`).

The guest uses QEMU user-mode networking by default (outbound NAT);
`forwards:` publishes guest ports on 127.0.0.1 of the host.

## SSH

Authentication uses a keypair microvm generates once, host-side, at
`~/.config/microvm/id_ed25519` (private key `0600`, never leaves the host).
By default every guest also trusts your `~/.ssh/*.pub` keys — only the
`.pub` files are read and injected via the boot-time key share; your
`~/.ssh/config` is never read or written. To restrict a VM to specific keys
(use only these): `-i/--ssh-key <pub>` on `run`, `ssh.keys:` in config, or
`microvm ssh key add <vm> <file>`. Note: host-side connections offer only
the `IdentityFile` identities of that set (`IdentitiesOnly`) — a key staged
with `ssh key add` whose private half lives only in your ssh-agent won't be
offered; keep its private half in `~/.ssh` (or list it in `ssh.keys`).
To rotate microvm's key: delete the
keypair and restart the VMs (the new `.pub` is injected at boot).

Aliases live in a generated `~/.config/microvm/ssh_config` (VM as `vm-<name>`).
All `microvm ssh/exec/cp/gui` calls use that file directly (`ssh -F`), so
they never consult your `~/.ssh/config`. Nothing touches it until you run
`microvm ssh config-install` yourself (only needed for bare `ssh vm-<name>`):

```bash
microvm ssh config-install     # adds a marker-delimited Include line
... use: ssh vm-devbox
microvm ssh config-uninstall   # removes exactly that block
```

Direct usage without any install: `microvm ssh <vm>` / `microvm ssh <vm> -- <cmd>`.

## Console

`microvm run console` (or `microvm run <template> console .`) attaches the serial console (raw terminal; detach with
Ctrl-]). `microvm logs <vm>` tails the console log. The busybox init prints
`MICROVM_READY` and starts getty+sshd; `init: auto` picks systemd when the base
image provides it.

### One-command dev workflow

Bare `microvm run` (or `microvm run .`) selects the single VM defined in
`./microvm.yaml`, or creates an ad-hoc VM named after the current directory
when there is no project config, and mounts the current directory at
`guest:/workspace` (unless a shared dir is already configured). So this is
the whole workflow:

```bash
cd myproject
microvm run          # boot (if needed) + drop into a shell with . mounted
```

With several VMs in the project config, name the one you want:
`microvm run --name <vm> .`. `microvm run console` attaches the serial
console instead of a shell.

### Dev environments via mise

Guest images ship [mise](https://mise.jdx.dev) (pinned in `mise.version`), so a
project's `mise.toml` sets up its toolchain inside the VM:

```bash
cd myproject            # contains mise.toml
microvm run            # VM boots with this directory at guest:/workspace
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
    base: debian
    gui: true
```

Build the GUI artifacts once (separate cache entries — headless VMs stay
minimal and fast):

```bash
make kernel-gui    # guest kernel: virtio-gpu + Intel HDA sound
make image-gui     # guest image: Mesa (GL + Vulkan/Venus), waypipe, ALSA
```

What you get:

- **GPU acceleration:** a `virtio-gpu` device — **OpenGL** via virgl and
  **Vulkan via Venus** (`venus=on,blob=on,hostmem` on the device), so rendering
  runs on your real host GPU (`virglrenderer` → `radv`/…). Verified: the guest
  enumerates the host's AMD Radeon as an `INTEGRATED_GPU` Vulkan device through
  Venus. This is required for GTK apps — GTK 4.16+ dropped its GL renderer and
  uses Vulkan; without the Venus bits Mesa silently falls back to software
  (`lavapipe`/`llvmpipe`).
- **Sound:** an Intel HDA card routed to the host audio server (PipeWire) via
  QEMU's `-audiodev pipewire`. By default it is **playback only**
  (`hda-output`) — no capture stream is created, so the host microphone
  indicator stays off. Set `audio_capture: true` to give the guest a
  microphone (switches to `hda-duplex`); note the host mic indicator then
  lights for the VM's whole lifetime, because GNOME counts the connected
  capture stream even while it is idle (a false positive — nothing is being
  recorded until a guest app actually captures).
- **Display:** a single Wayland app runs in the VM and its window appears on
  your host desktop — the VM itself stays headless (no QEMU window).

Running a GUI app:

```bash
microvm run -d --name dev .
microvm gui dev -- foot        # foot window shows up on the host desktop
```

`microvm gui <vm> -- <app>` forwards the app with [waypipe](https://waypipe.pages.freedesktop.org/)
over **vsock** (a QEMU `vhost-vsock` device, one per GUI VM): the host runs
`waypipe client` (renders the window), the guest runs `waypipe server <app>`
(launches the app). SSH is only used to launch the guest side — the display
data never goes through SSH. The app's window is a native window on your host;
closing it exits the app.

Host requirements (one-time):

```bash
sudo apt install waypipe            # the waypipe client
sudo modprobe vhost_vsock           # vsock host transport
# give your user access to the vsock device (or add a udev rule):
sudo setfacl -m u:$USER:rw /dev/vhost-vsock
```

#### Per-VM window color

Qubes tints each VM's window decorations so you can tell at a glance which VM
a window belongs to. `window_color` does the same here: it colors the CSD
titlebar (headerbar) of every app that VM launches.

```yaml
vms:
  dev:
    gui: true
    window_color: red       # a name, or a hex like "#e01b24"
```

Names (`red green blue yellow orange magenta cyan brown black`) map to fixed
colors; any `#rgb`/`#rrggbb` passes through. The resolved color is passed on the
kernel command line (`microvm.window_color=…`) and the busybox init writes it to
the guest user's `~/.config/gtk-4.0/gtk.css`, so the tint applies to all that
VM's GTK apps automatically. It is applied per-boot, not baked: the shared
rootfs image holds no color, so each instance tints itself from its own config.
Requires `gui: true` (the tint needs a GTK desktop to matter).

#### App launchers (`apps:`)

A window forwarded over waypipe reaches your compositor as an anonymous
surface — mutter knows it only by its `WM_CLASS` (the guest app's app id) and
implements no icon protocol, so without help such windows never group and show
a generic icon. The `apps:` list fixes this the supported way: at VM start,
microvm generates a visible launcher for each app in your user session
(`$XDG_DATA_HOME/applications/microvm-<vm>-<app>.desktop` plus a wrapper
script), so the app appears in the GNOME app grid and clicking it boots the VM
(if needed) and runs `microvm gui <vm> -- <app>`:

```yaml
vms:
  dev:
    gui: true
    window_color: red
    apps:
      - gnome-calculator              # shorthand: the guest binary name
      - name: foot                    # full form with overrides
        wm_class: foot                # host WM_CLASS to match (default: name)
        icon: org.gnome.foot          # host icon name (default: auto-detected)
```

Icon names resolve automatically: microvm looks for an installed host
`.desktop` whose `Exec` launches the same binary and uses its `Icon`. When
`window_color` is set and ImageMagick is installed, the icon is additionally
stamped with a corner dot in the VM color (written under your user icon theme
as `microvm-<vm>-<app>`) — the Qubes-style cue of which VM owns which window.
Everything is generated under `$XDG_DATA_HOME` only (never root), is
content-diffed (unchanged launchers are not rewritten), and launchers of apps
removed from the config are pruned automatically. Failures (no matching icon,
missing ImageMagick) degrade to warnings — they never fail VM start.

#### Per-VM app folder (`group_apps:`)

When a VM has launchers, microvm also collects them into their own GNOME app
grid folder — Qubes-style, so each VM's apps are grouped and attributable at a
glance. The folder is named after the VM and, when `window_color` is set,
prefixed with a colored-dot emoji matching it (e.g. `🔴 dev`). This uses GNOME's
own `org.gnome.desktop.app-folders` GSettings — the same storage the
drag-and-drop grid folders use — so no extension is required. Only microvm's
namespaced folder (`microvm-<vm>`) is ever created or modified; your own folders
are left untouched. Set `group_apps: false` to keep the launchers loose in the
grid instead:

```yaml
vms:
  dev:
    gui: true
    window_color: red
    group_apps: false # default: true
    apps:
      - gnome-calculator
```

Folder management is best-effort and reversible: a missing `gsettings` or a
failed write degrades to a warning (never a start failure), and turning
`group_apps` off (or removing the VM's apps) removes microvm's folder again.

Notes:

- busybox guests have no udev, so init makes `/dev/dri/*`, `/dev/snd/*` and
  `/dev/vsock` accessible to the guest user (an isolated single-user microVM).
- The GUI kernel needs `CONFIG_SND_HDA_GENERIC` — QEMU's emulated HDA codec
  (vendor `0x1af4`) is matched by the generic codec parser — plus the vsock
  drivers (`CONFIG_VSOCKETS`, `CONFIG_VIRTIO_VSOCKETS`).
- The guest needs `waypipe` too (the GUI image ships it). vsock ports below
  1024 are privileged, so each VM's waypipe port is derived from its vsock CID
  (`CID + 1024`); CIDs are unique per running VM.

## Runtime notes

- Uses `podman` when available, else a working `docker` (a broken
  `DOCKER_HOST` docker shim will be reported, not silently used).
- `-machine q35` is the default (required for virtio-mem); `machine: microvm`
  gives a minimal device model but only supports balloon memory.
- QMP runs on a unix socket in the per-VM state dir
  (`~/.local/state/microvm/<vm>/`, mode 0700); stop is graceful
  (`system_powerdown`) and escalates to SIGTERM/SIGKILL.
