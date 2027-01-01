package config

import (
	"fmt"
	"net"
	"strings"
	"time"
)

func validate(name string, s *Spec) error {
	if s.Mem != nil && s.MaxMem != nil && int64(*s.Mem) > int64(*s.MaxMem) {
		return fmt.Errorf("VM %q: mem (%v) must be <= max_mem (%v)", name, *s.Mem, *s.MaxMem)
	}
	if s.CPUs != nil && (*s.CPUs < 1 || *s.CPUs > 256) {
		return fmt.Errorf("VM %q: cpus must be 1..256", name)
	}
	// Upper bounds keep an auto-discovered project config from asking
	// QEMU for absurd host resources.
	if s.Mem != nil && int64(*s.Mem) > 1<<40 {
		return fmt.Errorf("VM %q: mem must be <= 1T", name)
	}
	if s.MaxMem != nil && int64(*s.MaxMem) > 1<<40 {
		return fmt.Errorf("VM %q: max_mem must be <= 1T", name)
	}
	for _, f := range s.Forwards {
		if f.Host < 1 || f.Host > 65535 || f.Guest < 1 || f.Guest > 65535 {
			return fmt.Errorf("VM %q: invalid forward %d:%d", name, f.Host, f.Guest)
		}
	}
	if s.Base == "" && s.From == "" {
		return fmt.Errorf("VM %q: needs base (e.g. debian) or from (a template)", name)
	}
	if s.Machine != nil {
		switch *s.Machine {
		case "microvm", "q35":
		default:
			return fmt.Errorf("VM %q: machine must be microvm or q35", name)
		}
	}
	if s.MemMode != nil {
		switch *s.MemMode {
		case "balloon", "virtio-mem":
		default:
			return fmt.Errorf("VM %q: memory_mode must be balloon or virtio-mem", name)
		}
		if *s.MemMode == "virtio-mem" && s.Machine != nil && *s.Machine == "microvm" {
			return fmt.Errorf("VM %q: virtio-mem needs a machine type other than microvm "+
				"(QEMU limitation: microvm supports no hotplug); use machine: q35 or memory_mode: balloon", name)
		}
	}
	if s.Disk != nil && (int64(*s.Disk) <= 0 || int64(*s.Disk) > 2<<40) {
		return fmt.Errorf("VM %q: disk must be positive and <= 2T (e.g. 20G)", name)
	}
	if s.SharedMode != nil {
		switch *s.SharedMode {
		case "rw", "ro", "clone":
		default:
			return fmt.Errorf("VM %q: shared_mode must be rw|ro|clone", name)
		}
	}
	if s.ShareDriver != nil {
		switch *s.ShareDriver {
		case "auto", "virtiofs", "9p":
		default:
			return fmt.Errorf("VM %q: share_driver must be auto|virtiofs|9p", name)
		}
	}
	if s.ImageSource != nil {
		switch *s.ImageSource {
		case "auto", "local", "download":
		default:
			return fmt.Errorf("VM %q: image_source must be auto|local|download", name)
		}
	}
	if s.Kernel != nil {
		switch s.Kernel.Source {
		case "", "auto", "local", "download":
		default:
			return fmt.Errorf("VM %q: kernel.source must be auto|local|download", name)
		}
	}
	if s.Source != nil {
		switch *s.Source {
		case "auto", "local", "download":
		default:
			return fmt.Errorf("VM %q: source must be auto|local|download", name)
		}
	}
	if s.IdleTimeout != nil {
		if d, err := time.ParseDuration(*s.IdleTimeout); err != nil || d <= 0 {
			return fmt.Errorf("VM %q: idle_timeout %q must be a positive duration (e.g. 15m)", name, *s.IdleTimeout)
		}
	}
	if s.K3sManifests != nil {
		// Passed verbatim on the kernel cmdline
		// (microvm.k3s_manifests=), so it must be a single
		// whitespace-free guest path.
		if *s.K3sManifests == "" || strings.ContainsAny(*s.K3sManifests, " \t\r\n") {
			return fmt.Errorf("VM %q: k3s_manifests %q must be a whitespace-free guest path (e.g. k8s/ or k8s/app.yaml)", name, *s.K3sManifests)
		}
	}
	if s.Compose != nil {
		// Passed verbatim on the kernel cmdline (microvm.compose=), so it
		// must be a single whitespace-free guest path.
		if *s.Compose == "" || strings.ContainsAny(*s.Compose, " \t\r\n") {
			return fmt.Errorf("VM %q: compose %q must be a whitespace-free guest path (e.g. compose.yaml)", name, *s.Compose)
		}
	}
	if s.VPN != nil && s.VPN.OpenConnect != nil && !s.VPN.OpenConnect.empty() {
		if err := s.VPN.OpenConnect.Validate(name); err != nil {
			return err
		}
	}
	if s.VPN != nil && s.VPN.Tailscale != nil {
		for _, adv := range s.VPN.Tailscale.AdvertiseRoutes {
			_, advNet, err := net.ParseCIDR(adv)
			if err != nil {
				return fmt.Errorf("VM %q: tailscale.advertise_routes %q is not a CIDR", name, adv)
			}
			if s.VPN.OpenConnect == nil {
				return fmt.Errorf("VM %q: tailscale.advertise_routes %s requires openconnect.routes (a subnet router must not announce prefixes the tunnel cannot reach)", name, adv)
			}
			contained := false
			for _, route := range s.VPN.OpenConnect.Routes {
				_, routeNet, err := net.ParseCIDR(route)
				if err != nil {
					return fmt.Errorf("VM %q: openconnect.routes %q is not a CIDR", name, route)
				}
				if routeNet.Contains(advNet.IP) {
					ones, _ := advNet.Mask.Size()
					routeOnes, _ := routeNet.Mask.Size()
					if ones >= routeOnes {
						contained = true
					}
				}
			}
			if !contained {
				return fmt.Errorf("VM %q: tailscale.advertise_routes %s is not contained in openconnect.routes", name, adv)
			}
		}
	}
	if s.SlirpSubnet != nil {
		_, ipnet, err := net.ParseCIDR(*s.SlirpSubnet)
		if err != nil || ipnet.IP.To4() == nil {
			return fmt.Errorf("VM %q: slirp_subnet %q must be an IPv4 CIDR (e.g. 172.20.5.0/24)", name, *s.SlirpSubnet)
		}
		ones, _ := ipnet.Mask.Size()
		if ones != 24 {
			return fmt.Errorf("VM %q: slirp_subnet %q must be a /24", name, *s.SlirpSubnet)
		}
		// Inside 10.0.0.0/8 or the tailnet CGNAT range, accepted
		// subnet routes hijack replies to the slirp gateway.
		for _, bad := range []string{"10.0.0.0/8", "100.64.0.0/10"} {
			_, badNet, _ := net.ParseCIDR(bad)
			if badNet.Contains(ipnet.IP) {
				return fmt.Errorf("VM %q: slirp_subnet %q overlaps %s (replies to the slirp gateway would leave via tailscale0)", name, *s.SlirpSubnet, bad)
			}
		}
	}
	return validateEgress(name, s)
}

// ExpandPath resolves ~ and relative paths against the current working dir.
