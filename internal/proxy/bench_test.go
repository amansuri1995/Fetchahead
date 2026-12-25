package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/policy"
)

// benchCall sends one tools/call to target and drains the answer.
func benchCall(b *testing.B, client *http.Client, target string, i int) {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"get_order","arguments":{"order_id":"o-%d"}}}`, i, i%1000)
	req, _ := http.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(HeaderConversation, fmt.Sprintf("c-%d", i%50))
	resp, err := client.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// BenchmarkOverhead compares a tool call made directly with the same call
// made through the proxy (accelerate mode, learning on, nothing served
// because every call has new arguments). The difference is the proxy's
// added latency. Run: go test -run ^$ -bench Overhead -benchtime 5000x ./internal/proxy
func BenchmarkOverhead(b *testing.B) {
	fake := newFake()
	up := httptest.NewServer(fake)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	p := policy.Default()
	p.Mode = policy.ModeAccelerate
	p.Tools["get_order"] = policy.Tool{TTL: policy.Duration(time.Millisecond)}
	px, err := New(Config{Upstream: u, Policy: p, Secret: []byte("bench-secret-0123456789")})
	if err != nil {
		b.Fatal(err)
	}
	defer px.Close()
	front := httptest.NewServer(px)
	defer front.Close()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	b.Run("direct", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			benchCall(b, client, up.URL+"/mcp", i)
		}
	})
	b.Run("through-proxy", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			benchCall(b, client, front.URL+"/mcp", i)
		}
	})
}
