package config

// Template returns the full example config (stdout or `template init`).
func Template() string {
	return fullTemplate
}

// MinimalTemplate returns the smallest valid config.
func MinimalTemplate() string {
	return minimalTemplate
}

const fullTemplate = `# microvm configuration
# Docs: microvm --help / README.md
# Schema version: 1
version: 1

# defaults apply to every VM unless overridden (deep merge: this file < project file)
defaults:
  template: debian               # guest image template (debian | ubuntu | alpine | custom)
  cpus: 2                        # vCPUs
  mem: 512M                      # start memory (virtio-mem requested size / balloon floor)
  max_mem: 4G                    # max memory (virtio-mem ceiling / memory backend size)
  machine: q35                    # q35 (default) | microvm (minimal, but no virtio-mem/hotplug)
  init: auto                     # auto: systemd when the base has it, else busybox; or busybox|systemd|/path
  vpn: none                      # none | wg | tailscale
  shared: ~/work                 # host dir mounted RW into guest at /workspace
  memory_mode: virtio-mem        # virtio-mem (default, grows to max_mem) | balloon (fixed mem)
  ssh:
    user: guest
    port: auto                   # auto = assigned from pool 2200+ at start
    keys:                        # pubkey paths (or inline "ssh-ed25519 AAAA...") injected into guest
      - ~/.ssh/id_ed25519.pub

# Named VMs. Reference them by name: microvm start|stop|status|logs|shell|ssh <name>
vms:
  devbox:
    # inherits everything from defaults; override per field as needed:
    # template: alpine
    # cpus: 4
    # mem: 1G
    # max_mem: 8G
    # init: busybox              # force init mode
    # kernel:
    #   version: "6.18.68"        # LTS kernel version (default: newest LTS; pinned by kernel.version)
    #   config: kernel.fragment   # extra config fragment file (relative to this file)
    #   url: https://example/bzImage  # optional: fetch a prebuilt kernel instead of building
    # restart: on-failure        # restart guest process if it exits unexpectedly (not yet)
    forwards:
      - 8080:80                  # host 8080 -> guest 80 (tcp)
      - {host: 51820, guest: 51820, proto: udp}   # full form with proto
    ssh:
      user: guest
      port: auto

  # project-local configs (./microvm.yaml in a repo) merge over this file:
  #   microvm.yaml:
  #     defaults:
  #       shared: .              # repo root shared RW into the project VM
  #     vms:
  #       devbox:
  #         forwards: ["3000:3000"]
`

const minimalTemplate = `# minimal microvm config
version: 1

defaults:
  template: debian

vms:
  devbox: {}
`
