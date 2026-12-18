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
  base: debian:trixie-slim       # OCI base image for the guest rootfs (podman/docker pullable)
  cpus: 2                        # vCPUs
  mem: 512M                      # start memory (balloon floor)
  max_mem: 4G                    # max memory (balloon ceiling / memory backend size)
  machine: microvm               # microvm (default, minimal) | q35
  init: auto                     # auto: systemd when the base has it, else busybox; or busybox|systemd|/path
  vpn: none                      # none | wg | tailscale
  shared: ~/work                 # host dir mounted RW into guest at /workspace
  ssh:
    user: guest
    port: auto                   # auto = assigned from pool 2200+ at start
    keys:                        # pubkey paths (or inline "ssh-ed25519 AAAA...") injected into guest
      - ~/.ssh/id_ed25519.pub

# Named VMs. Reference them by name: microvm start|stop|status|logs|shell|ssh <name>
vms:
  devbox:
    # inherits everything from defaults; override per field as needed:
    # base: alpine:3.22
    # cpus: 4
    # mem: 1G
    # max_mem: 8G
    # image: my-rootfs:latest    # use a prebuilt rootfs image instead of building from base
    # init: busybox              # force init mode
    # kernel:
    #   version: "6.18.9"        # pinned kernel version ("latest" = newest stable)
    #   config: kernel.fragment  # extra config fragment file (relative to this file)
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
  base: debian:trixie-slim

vms:
  devbox: {}
`
