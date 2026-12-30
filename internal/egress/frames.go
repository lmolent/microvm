package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
)

// Frame-level packet handling for the QEMU -netdev stream socket, which
// carries raw Ethernet frames. The broker replaces the gVisor netstack
// (not plain-go-buildable in current upstream) with a small, testable
// L3/L4 relay: ARP, DHCP, DNS and a minimal TCP state machine.

const (
	etherTypeIPv4 = 0x0800
	etherTypeARP  = 0x0806

	protoICMP = 1
	protoTCP  = 6
	protoUDP  = 17

	tcpFlagFIN = 0x01
	tcpFlagSYN = 0x02
	tcpFlagRST = 0x04
	tcpFlagPSH = 0x08
	tcpFlagACK = 0x10
	tcpFlagURG = 0x20
)

func checksum(data []byte) uint16 {
	if len(data)%2 == 1 {
		data = append(data, 0)
	}
	var sum uint32
	for i := 0; i < len(data); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(data[i:]))
		if sum > 0xffff {
			sum -= 0xffff
		}
	}
	return ^uint16(sum)
}

func tcpUDPChecksum(src, dst net.IP, proto byte, payload []byte) uint16 {
	hdr := make([]byte, 12)
	copy(hdr[0:4], src.To4())
	copy(hdr[4:8], dst.To4())
	hdr[9] = proto
	binary.BigEndian.PutUint16(hdr[10:12], uint16(len(payload)))
	return checksum(append(hdr, payload...))
}

type ethernetFrame struct {
	Dst, Src [6]byte
	Type     uint16
	Payload  []byte
}

func parseEthernet(b []byte) (ethernetFrame, error) {
	if len(b) < 14 {
		return ethernetFrame{}, errors.New("short ethernet frame")
	}
	var f ethernetFrame
	copy(f.Dst[:], b[0:6])
	copy(f.Src[:], b[6:12])
	f.Type = binary.BigEndian.Uint16(b[12:14])
	f.Payload = b[14:]
	return f, nil
}

func buildEthernet(dst, src [6]byte, etherType uint16, payload []byte) []byte {
	out := make([]byte, 14, 14+len(payload))
	copy(out[0:6], dst[:])
	copy(out[6:12], src[:])
	binary.BigEndian.PutUint16(out[12:14], etherType)
	return append(out, payload...)
}

type ipv4Packet struct {
	ID    uint16
	TTL   uint8
	Proto byte
	Src   net.IP
	Dst   net.IP
	Data  []byte
}

func parseIPv4(b []byte) (ipv4Packet, error) {
	var p ipv4Packet
	if len(b) < 20 || b[0]>>4 != 4 {
		return p, errors.New("short or non-IPv4 packet")
	}
	hlen := int(b[0]&0x0f) * 4
	total := int(binary.BigEndian.Uint16(b[2:4]))
	if hlen < 20 || hlen > total || total > len(b) {
		return p, fmt.Errorf("bad IPv4 lengths: header %d total %d frame %d", hlen, total, len(b))
	}
	if checksum(b[:hlen]) != 0 {
		return p, errors.New("bad IPv4 header checksum")
	}
	p.ID = binary.BigEndian.Uint16(b[4:6])
	p.TTL = b[8]
	p.Proto = b[9]
	p.Src = net.IP(append([]byte(nil), b[12:16]...))
	p.Dst = net.IP(append([]byte(nil), b[16:20]...))
	p.Data = b[hlen:total]
	return p, nil
}

func buildIPv4(src, dst net.IP, proto byte, id uint16, payload []byte) []byte {
	out := make([]byte, 20, 20+len(payload))
	out[0] = 0x45
	binary.BigEndian.PutUint16(out[2:4], uint16(20+len(payload)))
	binary.BigEndian.PutUint16(out[4:6], id)
	out[8] = 64
	out[9] = proto
	copy(out[12:16], src.To4())
	copy(out[16:20], dst.To4())
	binary.BigEndian.PutUint16(out[10:12], checksum(out[:20]))
	return append(out, payload...)
}

type udpPacket struct {
	SrcPort, DstPort uint16
	Data             []byte
}

func parseUDP(src, dst net.IP, b []byte) (udpPacket, error) {
	var p udpPacket
	if len(b) < 8 {
		return p, errors.New("short UDP packet")
	}
	p.SrcPort = binary.BigEndian.Uint16(b[0:2])
	p.DstPort = binary.BigEndian.Uint16(b[2:4])
	length := int(binary.BigEndian.Uint16(b[4:6]))
	if length < 8 || length > len(b) {
		return p, errors.New("bad UDP length")
	}
	if binary.BigEndian.Uint16(b[6:8]) != 0 {
		hdr := make([]byte, 12)
		copy(hdr[0:4], src.To4())
		copy(hdr[4:8], dst.To4())
		hdr[9] = protoUDP
		binary.BigEndian.PutUint16(hdr[10:12], uint16(length))
		if checksum(append(hdr, b[:length]...)) != 0 {
			return p, errors.New("bad UDP checksum")
		}
	}
	p.Data = b[8:length]
	return p, nil
}

func buildUDP(src, dst net.IP, sport, dport uint16, payload []byte) []byte {
	out := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint16(out[0:2], sport)
	binary.BigEndian.PutUint16(out[2:4], dport)
	binary.BigEndian.PutUint16(out[4:6], uint16(8+len(payload)))
	out = append(out, payload...)
	binary.BigEndian.PutUint16(out[6:8], tcpUDPChecksum(src, dst, protoUDP, out))
	return out
}

type tcpSegment struct {
	SrcPort, DstPort uint16
	Seq, Ack         uint32
	Flags            byte
	Window           uint16
	Data             []byte
}

func parseTCP(src, dst net.IP, b []byte) (tcpSegment, error) {
	var s tcpSegment
	if len(b) < 20 {
		return s, errors.New("short TCP segment")
	}
	hlen := int(b[12]>>4) * 4
	if hlen < 20 || hlen > len(b) {
		return s, errors.New("bad TCP header length")
	}
	s.SrcPort = binary.BigEndian.Uint16(b[0:2])
	s.DstPort = binary.BigEndian.Uint16(b[2:4])
	s.Seq = binary.BigEndian.Uint32(b[4:8])
	s.Ack = binary.BigEndian.Uint32(b[8:12])
	s.Flags = b[13]
	s.Window = binary.BigEndian.Uint16(b[14:16])
	if binary.BigEndian.Uint16(b[16:18]) != 0 {
		hdr := make([]byte, 12)
		copy(hdr[0:4], src.To4())
		copy(hdr[4:8], dst.To4())
		hdr[9] = protoTCP
		binary.BigEndian.PutUint16(hdr[10:12], uint16(len(b)))
		if checksum(append(hdr, b...)) != 0 {
			return s, errors.New("bad TCP checksum")
		}
	}
	s.Data = b[hlen:]
	return s, nil
}

func buildTCP(src, dst net.IP, sport, dport uint16, seq, ack uint32, flags byte, window uint16, payload []byte) []byte {
	out := make([]byte, 20, 20+len(payload))
	binary.BigEndian.PutUint16(out[0:2], sport)
	binary.BigEndian.PutUint16(out[2:4], dport)
	binary.BigEndian.PutUint32(out[4:8], seq)
	binary.BigEndian.PutUint32(out[8:12], ack)
	out[12] = 0x50 // data offset 5
	out[13] = flags
	binary.BigEndian.PutUint16(out[14:16], window)
	out = append(out, payload...)
	binary.BigEndian.PutUint16(out[16:18], tcpUDPChecksum(src, dst, protoTCP, out))
	return out
}

// parseARP returns (op, senderMAC, senderIP, targetIP, ok).
func parseARP(b []byte) (op uint16, senderMAC [6]byte, senderIP, targetIP net.IP, ok bool) {
	if len(b) < 28 || binary.BigEndian.Uint16(b[0:2]) != 1 || binary.BigEndian.Uint16(b[2:4]) != etherTypeIPv4 {
		return 0, senderMAC, nil, nil, false
	}
	if b[4] != 6 || b[5] != 4 {
		return 0, senderMAC, nil, nil, false
	}
	op = binary.BigEndian.Uint16(b[6:8])
	copy(senderMAC[:], b[8:14])
	senderIP = net.IP(append([]byte(nil), b[14:18]...))
	targetIP = net.IP(append([]byte(nil), b[24:28]...))
	return op, senderMAC, senderIP, targetIP, true
}

func buildARPReply(senderMAC [6]byte, senderIP net.IP, targetMAC [6]byte, targetIP net.IP) []byte {
	out := make([]byte, 28)
	binary.BigEndian.PutUint16(out[0:2], 1)
	binary.BigEndian.PutUint16(out[2:4], etherTypeIPv4)
	out[4], out[5] = 6, 4
	binary.BigEndian.PutUint16(out[6:8], 2) // reply
	copy(out[8:14], senderMAC[:])
	copy(out[14:18], senderIP.To4())
	copy(out[18:24], targetMAC[:])
	copy(out[24:28], targetIP.To4())
	return out
}
