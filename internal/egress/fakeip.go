package egress

import (
	"errors"
	"net"
	"sync"
)

// fakeIPRange is the D3 Fake-IP pool: 198.18.0.0/15 (RFC 2544
// benchmarking space, never routed on the real network).
var fakeIPRange = net.ParseIP("198.18.0.0").To4()

// FakeIPAllocator hands out stable host -> Fake-IP assignments and
// resolves them back. Sequential allocation keeps debugging easy.
type FakeIPAllocator struct {
	mu     sync.Mutex
	byHost map[string]net.IP
	byIP   map[string]string
	next   uint32 // next candidate, as IPv4 integer
	end    uint32
}

func newFakeIPAllocator(start, end uint32) *FakeIPAllocator {
	return &FakeIPAllocator{
		byHost: map[string]net.IP{},
		byIP:   map[string]string{},
		next:   start,
		end:    end,
	}
}

func NewFakeIPAllocator() *FakeIPAllocator {
	return newFakeIPAllocator(ipToUint32(fakeIPRange)+1, ipToUint32(fakeIPRange)+0x1FFFF)
}

// Allocate returns the Fake-IP for host (stable across calls).
func (a *FakeIPAllocator) Allocate(host string) (net.IP, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ip, ok := a.byHost[host]; ok {
		return ip, nil
	}
	for a.next <= a.end {
		ip := uint32ToIP(a.next)
		a.next++
		if _, taken := a.byIP[ip.String()]; taken {
			continue
		}
		a.byHost[host] = ip
		a.byIP[ip.String()] = host
		return ip, nil
	}
	return nil, errors.New("Fake-IP pool exhausted")
}

// Lookup returns the host assigned to ip, if any.
func (a *FakeIPAllocator) Lookup(ip net.IP) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	host, ok := a.byIP[ip.String()]
	return host, ok
}

func ipToUint32(ip net.IP) uint32 {
	v4 := ip.To4()
	return uint32(v4[0])<<24 | uint32(v4[1])<<16 | uint32(v4[2])<<8 | uint32(v4[3])
}

func uint32ToIP(v uint32) net.IP {
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}
