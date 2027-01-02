package egress

import (
	"encoding/binary"
	"net"
	"testing"
)

func BenchmarkChecksum(b *testing.B) {
	payload := make([]byte, 1460)
	for i := range payload {
		payload[i] = byte(i)
	}
	src, dst := net.ParseIP("10.0.2.2").To4(), net.ParseIP("10.0.2.15").To4()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = tcpUDPChecksum(src, dst, protoTCP, payload)
	}
}

func TestParseTCPWindowScaleOption(t *testing.T) {
	seg := buildTCPWithOpts(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(),
		40000, 443, 1000, 0, tcpFlagSYN, 64240, nil, 7, true)
	parsed, err := parseTCP(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(), seg)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.HasWinShift || parsed.WinShift != 7 {
		t.Fatalf("parsed window scale = %v shift %d, want true/7", parsed.HasWinShift, parsed.WinShift)
	}
	// Hand-built SYN with MSS + window_scale options parses both.
	var hdr []byte
	hdr = binary.BigEndian.AppendUint16(hdr, 40000)
	hdr = binary.BigEndian.AppendUint16(hdr, 443)
	hdr = binary.BigEndian.AppendUint32(hdr, 1000)
	hdr = binary.BigEndian.AppendUint32(hdr, 0)
	hdr = append(hdr, 0x80, tcpFlagSYN) // data offset 8 (32-byte header)
	hdr = binary.BigEndian.AppendUint16(hdr, 64240)
	hdr = append(hdr, 0, 0, 0, 0)
	hdr = append(hdr, 2, 4, 0x05, 0xb4)       // MSS 1460
	hdr = append(hdr, 3, 3, 5, 1, 1, 1, 1, 1) // window_scale kind 3, shift 5 + nop padding to 32
	binary.BigEndian.PutUint16(hdr[16:18], tcpUDPChecksum(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(), protoTCP, hdr))
	parsed, err = parseTCP(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(), hdr)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.MSS != 1460 || !parsed.HasWinShift || parsed.WinShift != 5 {
		t.Fatalf("parsed MSS=%d shift=%d has=%v, want 1460/5/true", parsed.MSS, parsed.WinShift, parsed.HasWinShift)
	}
	// No options: no shift.
	plain := buildTCP(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(),
		40000, 443, 1000, 0, tcpFlagSYN, 64240, nil)
	parsed, err = parseTCP(net.ParseIP("10.0.2.15").To4(), net.ParseIP("10.0.2.2").To4(), plain)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.HasWinShift {
		t.Fatal("plain SYN reported window scale")
	}
}

func BenchmarkBuildTCP(b *testing.B) {
	payload := make([]byte, 1460)
	for i := range payload {
		payload[i] = byte(i)
	}
	src, dst := net.ParseIP("10.0.2.2").To4(), net.ParseIP("10.0.2.15").To4()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = buildTCP(src, dst, 443, 40000, uint32(i), uint32(i), tcpFlagPSH|tcpFlagACK, 65535, payload)
	}
}
