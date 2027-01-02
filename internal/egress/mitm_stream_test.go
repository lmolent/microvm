package egress

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Chunked SSE-style response through handleMITM arrives intact
// (ReverseProxy FlushInterval: -1, no buffering until EOF in the
// proxy handler itself).
func TestMITMStreamingChunkedResponse(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, chunk := range []string{"data: first\n\n", "data: second\n\n", "data: third\n\n"} {
			_, _ = w.Write([]byte(chunk))
			fl.Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer upstream.Close()
	ca, _ := NewVMCA()
	b := &Broker{policy: &Policy{}, fakeIP: NewFakeIPAllocator(), checkIP: func(net.IP) error { return nil }, ca: ca, upstreamTLS: netPool(upstream), upstreamPort: upstream.Listener.Addr().(*net.TCPAddr).Port}
	guest, brokerEnd := net.Pipe()
	defer guest.Close()
	go b.handleMITM(brokerEnd, "127.0.0.1", 443, false)
	pool := caPool(ca)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: pool, DialTLSContext: dialGuest(guest, pool)}, Timeout: 5 * time.Second}
	resp, err := client.Get(upstream.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "data: first") || !strings.Contains(string(body), "data: third") {
		t.Fatalf("chunked body = %q", body)
	}
}
