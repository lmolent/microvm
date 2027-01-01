package config

// Template returns the full example config (stdout of `microvm config example`).
func Template() string {
	return fullTemplate
}

// QuickstartTemplate returns the short neutral quickstart printed by
// bare `microvm config` (stdout). The full reference is Template(),
// printed by `microvm config example`.
func QuickstartTemplate() string {
	return `# microvm.yaml — project sandbox (microvm run .)
# Inherits your global $XDG_CONFIG_HOME/microvm/config.yaml (default
# ~/.config/microvm/config.yaml, if any) and stacks project tools on top
# as a cached delta recipe. Uncomment what you need.

# packages: [build-essential, pkg-config]   # OS packages (apt/apk/dnf)
# mise: [node@22, pnpm]                     # toolchains via mise
# forwards: [3000:3000]                     # host:guest port forwards
# env_file: [.env]                          # session env files

# Named multi-VM setups: add a ` + "`vms:`" + ` block — see ` + "`microvm config example`" + `.
# Built-in presets: microvm template list / microvm template show <name>
` + "`microvm config init --global`" + ` writes personal defaults.
`
}

// ProjectTemplate returns the short project config written by
// `microvm config init` (./microvm.yaml).
func ProjectTemplate() string {
	return projectTemplate
}

// GlobalTemplate returns the personal defaults written by
// `microvm config init --global`
// ($XDG_CONFIG_HOME/microvm/config.yaml, default ~/.config/...).
func GlobalTemplate() string {
	return globalTemplate
}

const projectTemplate = `# Project sandbox configuration (microvm run .)
# Inherits your global $XDG_CONFIG_HOME/microvm/config.yaml (default
# ~/.config/microvm/config.yaml) and stacks project tools on top as a
# small cached delta recipe. Uncomment what you need.

# packages: [build-essential, pkg-config]   # OS packages (apt/apk/dnf)
# mise: [node@22, pnpm]                     # toolchains via mise
# forwards: [3000:3000]                     # host:guest port forwards
# env_file: [.env]                          # session env files
`

const globalTemplate = `# Personal microvm defaults
# ($XDG_CONFIG_HOME/microvm/config.yaml, default ~/.config/microvm/config.yaml)
# Applied to every 'microvm run .' sandbox across your machine.
# Inspect built-in presets with: microvm template list / microvm template show <name>

use: [opencode, agy, git]
packages: [ripgrep, jq, tmux]
cpus: 4
mem: 4G
# command: tmux new-session -A -s main
mounts:
  - ~/.tmux.conf:copy?
`

const fullTemplate = `# microvm configuration
# Docs: microvm --help / README.md
# Schema version: 1
version: 1

# templates: named environment presets (one recipe on a base image, plus
# runtime fields). "microvm run ." uses templates.default; "microvm run
# --template <name> ." or "template: <name>" in a VM picks another.
templates:
  default:
    from: debian
    use: [opencode, agy]
    packages: [git, ripgrep, tmux]
    command: tmux new-session -A -s main 'opencode'
    mounts:
      - ~/.config/opencode:ro?
      - ~/.gemini/config:ro?
      - ~/.local/share/opencode/auth.json:copy?
      - keyring: gemini/antigravity-unified
        to: ~/.gemini/antigravity-cli/antigravity-oauth-token
      - inline: |
          unbind-key C-b
          set-option -g prefix C-a
          bind-key C-a send-prefix
          set -g mouse on
          set -g status-position top
          set -g status-style 'bg=#313244,fg=#cdd6f4'
          set -g pane-active-border-style 'fg=magenta,bg=default'
          set -g pane-border-style 'fg=brightblack,bg=default'
          bind O new-window -n opencode opencode
          bind A new-window -n agy agy
        to: ~/.tmux.conf
    env:
      AGY_CLI_FORCE_FILE_TOKEN_STORAGE: "1"
      AGY_CLI_DISABLE_AUTO_UPDATE: "1"

# defaults apply to every VM unless overridden (deep merge: this file < project file)
defaults:
  base: debian                   # rootfs template (debian | ubuntu | alpine | custom)
  cpus: 2                        # vCPUs
  mem: 2G                        # start memory
  max_mem: 4G                    # max memory (virtio-mem ceiling)
  machine: q35                    # q35 (default) | microvm (minimal)
  init: auto                     # auto: systemd when the base has it, else busybox
  vpn: none                      # mapping by kind: openconnect | wg | tailscale | ocserv (see vms: example below)
  shared: ~/work                 # host dir mounted RW into guest (same path)
  memory_mode: balloon           # balloon (default) | virtio-mem
  # disk: 20G                    # per-VM virtual disk ceiling (default = base size)
  # ephemeral: false             # true = run on a snapshot; disk changes discarded on stop
  ssh:
    user: guest
    port: auto                   # auto = assigned from pool 2200+ at start
    # keys: []                   # pubkey paths (auto-detected from ~/.ssh/*.pub if empty)

# Named VMs. Reference them by name: microvm run|stop|logs|ssh <name>
vms:
  devbox:
    # inherits everything from defaults; override per field as needed:
    # base: alpine
    # cpus: 4
    # mem: 1G
    # max_mem: 8G
    # init: busybox              # force init mode
    # kernel:
    #   version: "6.18.68"        # LTS kernel version (default: newest LTS)
    #   config: kernel.fragment   # extra config fragment file (relative to this file)
    #   url: https://example/bzImage  # optional: fetch a prebuilt kernel instead of building
    forwards:
      - 8080:80                  # host 8080 -> guest 80 (tcp)
    # Per-VPN config, keyed by kind (each parameter belongs to one VPN):
    # vpn:
    #   openconnect:              # gateway VM (anyconnect/fortinet/gp/nc)
    #     protocol: anyconnect
    #     iface: osk0
    #     server: vpn.example.sk
    #     user: user1
    #     routes: [10.0.0.0/8]    # split-include: traffic into the tunnel
    #   tailscale:                # subnet router / client
    #     login_server: https://headscale.example
    #     accept_routes: true
    #     advertise_routes: [10.0.0.0/8]  # announced to the tailnet
    #   wg:                       # WireGuard
    #     vpn_conf: ~/wg0.conf
    # Hidden commands: 'microvm ssh key', 'microvm ssh config-install',
    # 'microvm patch <vm> [--apply]' (clone-mode workspace diff).

# groups: named run profiles, global config only (project groups: are
# ignored). Applied when a VM sets group: or is started with
# microvm run --group <name> . — the auth key comes from the secret
# store (microvm secret set --group <name> TS_AUTHKEY), never from
# here. Manage with: microvm group add/ls/show/rm.
groups:
  zakaznik1:                       # tailscale group (open egress)
    egress: open
    vpn:
      tailscale:
        login_server: https://headscale.example
        accept_routes: true
  corp:                            # broker group via a gateway VM
    egress: balanced
    via: headscale:gw-1
`
