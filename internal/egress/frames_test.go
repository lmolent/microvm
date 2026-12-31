package egress

import (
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
