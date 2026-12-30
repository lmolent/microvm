package config

import (
	"fmt"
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
	if err := s.Gateway.Validate(name); err != nil {
		return err
	}
	return validateEgress(name, s)
}

// ExpandPath resolves ~ and relative paths against the current working dir.
