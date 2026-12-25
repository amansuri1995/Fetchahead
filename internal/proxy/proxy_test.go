package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/mcp"
	"github.com/amansuri1995/Fetchahead/internal/policy"
)

// fakeMCP is a small MCP server with per-conversation state.
type fakeMCP struct {
	sse     bool
	delay   time.Duration
	mu      sync.Mutex
	status  map[string]string // conv|order -> status
	calls   map[string]int    // tool -> real calls
	early   map[string]int    // tool -> early calls
	lastHdr http.Header
	down    atomic.Bool
}

func newFake() *fakeMCP {
	return &fakeMCP{status: map[string]string{}, calls: map[string]int{}, early: map[string]int{}}
}

func (f *fakeMCP) counts(tool string) (real, early int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[tool], f.early[tool]
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, ": listening\n\n")
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, err := mcp.ParseRequest(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.IsNotification() {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}}
	case "tools/list":
		result = map[string]any{"tools": []any{
			map[string]any{"name": "get_order", "annotations": map[string]any{"readOnlyHint": true}},
			map[string]any{"name": "get_user", "annotations": map[string]any{"readOnlyHint": true}},
			map[string]any{"name": "cancel_order", "annotations": map[string]any{"readOnlyHint": false}},
		}}
	case "tools/call":
		tc, _ := req.ToolCall()
		var args map[string]string
		json.Unmarshal(tc.Arguments, &args)
		conv := r.Header.Get(HeaderConversation)
		f.mu.Lock()
		f.lastHdr = r.Header.Clone()
		if r.Header.Get(HeaderEarly) != "" {
			f.early[tc.Name]++
		} else {
			f.calls[tc.Name]++
		}
		st := f.status[conv+"|"+args["order_id"]]
		if st == "" {
			st = "pending"
		}
		switch tc.Name {
		case "cancel_order":
			f.status[conv+"|"+args["order_id"]] = "cancelled"
		}
		f.mu.Unlock()
		time.Sleep(f.delay)
		var text string
		isErr := false
		switch tc.Name {
		case "get_order":
			id := args["order_id"]
			text = fmt.Sprintf(`{"order_id":%q,"user_id":"u-%s","status":%q}`, id, strings.TrimPrefix(id, "o-"), st)
		case "get_user":
			// Includes conversation state so stale results are detectable.
			f.mu.Lock()
			n := 0
			for k, v := range f.status {
				if strings.HasPrefix(k, conv+"|") && v == "cancelled" {
					n++
				}
			}
			f.mu.Unlock()
			text = fmt.Sprintf(`{"user_id":%q,"cancelled_orders":%d}`, args["user_id"], n)
		case "cancel_order":
			text = "ok"
		case "search":
			q := args["query"]
			text = fmt.Sprintf(`{"results":[{"id":"%s-1","title":"one"},{"id":"%s-2","title":"two"},{"id":"%s-3","title":"three"}]}`, q, q, q)
		case "fetch":
			text = fmt.Sprintf(`{"id":%q,"text":"article %s"}`, args["id"], args["id"])
		case "broken":
			text, isErr = "boom", true
		default:
			text = "unknown"
		}
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isErr}
	default:
		result = map[string]any{}
	}
	rb, _ := json.Marshal(result)
	out := mcp.EncodeResponse(req.ID, rb)
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", out)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

type harness struct {
	t     *testing.T
	fake  *fakeMCP
	up    *httptest.Server
	px    *Server
	front *httptest.Server
	led   *bytes.Buffer
	ledMu *sync.Mutex
	seq   int
}

type syncBuf struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (s syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func newHarness(t *testing.T, pol *policy.Policy, fake *fakeMCP) *harness {
	t.Helper()
	if fake == nil {
		fake = newFake()
	}
	up := httptest.NewServer(fake)
	u, _ := url.Parse(up.URL)
	led, mu := &bytes.Buffer{}, &sync.Mutex{}
	px, err := New(Config{Upstream: u, Policy: pol, Secret: []byte("test-secret-0123456789"), Ledger: syncBuf{mu, led}})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(px)
	h := &harness{t: t, fake: fake, up: up, px: px, front: front, led: led, ledMu: mu}
	t.Cleanup(func() {
		front.Close()
		px.Close()
		up.Close()
	})
	return h
}

func (h *harness) ledger() string {
	h.ledMu.Lock()
	defer h.ledMu.Unlock()
	return h.led.String()
}

// call sends tools/call and returns the result text and the
// Fetchahead-Result header.
func (h *harness) call(conv, auth, tool string, args map[string]string) (string, string) {
	h.t.Helper()
	h.seq++
	ab, _ := json.Marshal(args)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, h.seq, tool, ab)
	req, _ := http.NewRequest(http.MethodPost, h.front.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if conv != "" {
		req.Header.Set(HeaderConversation, conv)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	before := h.px.processed.Load()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if conv != "" && resp.StatusCode == 200 && h.px.Mode() != policy.ModeOff {
		// The proxy learns from a result just after the client has it;
		// wait for that so tests are deterministic.
		waitFor(h.t, "learning", func() bool { return h.px.processed.Load() > before })
	}
	if resp.StatusCode != 200 {
		return fmt.Sprintf("HTTP %d", resp.StatusCode), resp.Header.Get(HeaderResult)
	}
	r, err := mcp.FindResponse(resp.Header.Get("Content-Type"), data, json.RawMessage(fmt.Sprint(h.seq)))
	if err != nil {
		h.t.Fatalf("bad response %q: %v", data, err)
	}
	var tr mcp.ToolResult
	json.Unmarshal(r.Result, &tr)
	if len(tr.Content) == 0 {
		return "", resp.Header.Get(HeaderResult)
	}
	return tr.Content[0].Text, resp.Header.Get(HeaderResult)
}

// train runs n conversations of get_order -> get_user.
func (h *harness) train(n int) {
	for i := 0; i < n; i++ {
		conv := fmt.Sprintf("train-%d", i)
		oid := fmt.Sprintf("o-%d", 100+i)
		h.call(conv, "", "get_order", map[string]string{"order_id": oid})
		h.call(conv, "", "get_user", map[string]string{"user_id": fmt.Sprintf("u-%d", 100+i)})
	}
}

func accel(tools ...string) *policy.Policy {
	p := policy.Default()
	p.Mode = policy.ModeAccelerate
	for _, t := range tools {
		p.Tools[t] = policy.Tool{}
	}
	return p
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAccelerateServesExactEarlyResult(t *testing.T) {
	h := newHarness(t, accel("get_order", "get_user"), nil)
	h.train(4)
	direct := newHarness(t, policy.Default(), nil)

	_, before := h.fake.counts("get_user")
	h.call("live", "", "get_order", map[string]string{"order_id": "o-900"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	realBefore, _ := h.fake.counts("get_user")
	got, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-900"})
	if how != "early" {
		t.Fatalf("expected an early result, got %q", how)
	}
	realAfter, _ := h.fake.counts("get_user")
	if realAfter != realBefore {
		t.Fatal("served call must not reach the server again")
	}
	direct.call("live", "", "get_order", map[string]string{"order_id": "o-900"})
	want, _ := direct.call("live", "", "get_user", map[string]string{"user_id": "u-900"})
	if got != want {
		t.Fatalf("served %q, server says %q", got, want)
	}
	st := h.px.Stats()
	if st.Served.Load()+st.Joined.Load() < 1 || st.EarlyLaunched.Load() < 1 {
		t.Fatalf("stats: %+v", st.Snapshot())
	}
	if strings.Contains(h.ledger(), "o-900") || strings.Contains(h.ledger(), "u-900") {
		t.Fatal("ledger must not contain argument values")
	}
}

func TestDifferentArgumentsAreNotServed(t *testing.T) {
	h := newHarness(t, accel("get_order", "get_user"), nil)
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "", "get_order", map[string]string{"order_id": "o-901"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	if _, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-999"}); how == "early" {
		t.Fatal("a different argument must never be served")
	}
}

func TestDefaultDenyMakesNoEarlyCalls(t *testing.T) {
	p := accel() // accelerate mode, but no tools approved
	h := newHarness(t, p, nil)
	h.train(4)
	h.call("live", "", "get_order", map[string]string{"order_id": "o-902"})
	time.Sleep(50 * time.Millisecond)
	if _, e := h.fake.counts("get_user"); e != 0 {
		t.Fatal("unapproved tool was called early")
	}
	if _, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-902"}); how == "early" {
		t.Fatal("unapproved tool served early")
	}
}

func TestWriteBarrierPreventsStaleResults(t *testing.T) {
	h := newHarness(t, accel("get_order", "get_user"), nil)
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "", "get_order", map[string]string{"order_id": "o-903"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	// The agent changes data before asking for the predicted call.
	h.call("live", "", "cancel_order", map[string]string{"order_id": "o-903"})
	got, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-903"})
	if how == "early" {
		t.Fatal("a result from before a write must not be served")
	}
	if !strings.Contains(got, `"cancelled_orders":1`) {
		t.Fatalf("expected fresh data, got %s", got)
	}
	if h.px.Stats().WriteBarriers.Load() == 0 {
		t.Fatal("write barrier not recorded")
	}
}

func TestOtherCallerIsNotServed(t *testing.T) {
	h := newHarness(t, accel("get_order", "get_user"), nil)
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "Bearer alice", "get_order", map[string]string{"order_id": "o-904"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	if _, how := h.call("live", "Bearer mallory", "get_user", map[string]string{"user_id": "u-904"}); how == "early" {
		t.Fatal("another caller's early result must not be served")
	}
	if got := h.fake.lastHdr.Get("Authorization"); got != "Bearer mallory" {
		t.Fatalf("real call must carry the caller's own credentials, got %q", got)
	}
}

func TestEarlyCallUsesCallersCredentials(t *testing.T) {
	h := newHarness(t, accel("get_order", "get_user"), nil)
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "Bearer alice", "get_order", map[string]string{"order_id": "o-905"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	h.fake.mu.Lock()
	auth, early := h.fake.lastHdr.Get("Authorization"), h.fake.lastHdr.Get(HeaderEarly)
	h.fake.mu.Unlock()
	if auth != "Bearer alice" || early != "1" {
		t.Fatalf("early call headers: auth=%q early=%q", auth, early)
	}
}

func TestExpiredResultIsNotServed(t *testing.T) {
	p := accel("get_order", "get_user")
	p.Tools["get_user"] = policy.Tool{TTL: policy.Duration(30 * time.Millisecond)}
	h := newHarness(t, p, nil)
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "", "get_order", map[string]string{"order_id": "o-906"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	time.Sleep(120 * time.Millisecond)
	if _, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-906"}); how == "early" {
		t.Fatal("expired result served")
	}
}

func TestShadowNeverChangesTraffic(t *testing.T) {
	p := policy.Default() // shadow
	p.Tools["get_order"], p.Tools["get_user"] = policy.Tool{}, policy.Tool{}
	h := newHarness(t, p, nil)
	h.train(4)
	h.call("live", "", "get_order", map[string]string{"order_id": "o-907"})
	_, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-907"})
	if how != "" {
		t.Fatal("shadow mode must never answer a call itself")
	}
	for _, tool := range []string{"get_order", "get_user"} {
		if _, e := h.fake.counts(tool); e != 0 {
			t.Fatal("shadow mode made an extra call")
		}
	}
	if h.px.Stats().ShadowHits.Load() == 0 {
		t.Fatal("shadow hit not recorded")
	}
	if !strings.Contains(h.ledger(), `"outcome":"shadow_hit"`) {
		t.Fatal("ledger missing shadow hit")
	}
}

func TestErrorsAreNeverCached(t *testing.T) {
	h := newHarness(t, accel("broken"), nil)
	h.call("c", "", "broken", nil)
	h.call("c", "", "broken", nil)
	if real, _ := h.fake.counts("broken"); real != 2 {
		t.Fatalf("error result was reused: %d real calls", real)
	}
}

func TestIdenticalRepeatIsServedFromStore(t *testing.T) {
	h := newHarness(t, accel("get_order"), nil)
	a, _ := h.call("c", "", "get_order", map[string]string{"order_id": "o-1"})
	b, how := h.call("c", "", "get_order", map[string]string{"order_id": "o-1"})
	if how != "early" || a != b {
		t.Fatalf("repeat should be served: how=%q", how)
	}
	if real, _ := h.fake.counts("get_order"); real != 1 {
		t.Fatalf("server saw %d calls", real)
	}
}

func TestSSEUpstream(t *testing.T) {
	f := newFake()
	f.sse = true
	h := newHarness(t, accel("get_order", "get_user"), f)
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "", "get_order", map[string]string{"order_id": "o-908"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
	got, how := h.call("live", "", "get_user", map[string]string{"user_id": "u-908"})
	if how != "early" || !strings.Contains(got, "u-908") {
		t.Fatalf("sse early serve failed: how=%q got=%q", how, got)
	}
}

func TestNoConversationPassesThrough(t *testing.T) {
	h := newHarness(t, accel("get_order"), nil)
	h.call("", "", "get_order", map[string]string{"order_id": "o-1"})
	_, how := h.call("", "", "get_order", map[string]string{"order_id": "o-1"})
	if how != "" {
		t.Fatal("without a conversation nothing may be served")
	}
	if h.px.Stats().NoConversation.Load() != 2 {
		t.Fatal("no-conversation counter")
	}
}

func TestPassThroughOtherMessages(t *testing.T) {
	h := newHarness(t, accel("get_order"), nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	resp, err := http.Post(h.front.URL+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Mcp-Session-Id") != "sess-1" || !strings.Contains(string(data), "2025-11-25") {
		t.Fatalf("initialize not passed through: %s", data)
	}
	resp, err = http.Get(h.front.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), "listening") {
		t.Fatal("GET stream not passed through")
	}
	resp, _ = http.Post(h.front.URL+"/mcp", "application/json", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`))
	resp.Body.Close()
	resp, _ = http.Post(h.front.URL+"/mcp", "application/json", strings.NewReader(`not json`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad body should reach the server and fail there, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestToolsListAnnotationsWithTrust(t *testing.T) {
	p := accel()
	p.TrustAnnotations = true
	h := newHarness(t, p, nil)
	resp, err := http.Post(h.front.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":"l","method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	// Learning happens just after the response reaches the client.
	waitFor(t, "annotations", func() bool { return h.px.eligible("get_user") })
	if h.px.eligible("cancel_order") {
		t.Fatal("a tool marked not read-only must not become eligible")
	}
	h.train(4)
	_, before := h.fake.counts("get_user")
	h.call("live", "", "get_order", map[string]string{"order_id": "o-909"})
	waitFor(t, "early call", func() bool { _, e := h.fake.counts("get_user"); return e > before })
}

func TestUpstreamDownFailsLikeDirect(t *testing.T) {
	h := newHarness(t, accel("get_order", "get_user"), nil)
	h.train(4)
	h.fake.down.Store(true)
	got, _ := h.call("live", "", "get_order", map[string]string{"order_id": "o-910"})
	if got != "HTTP 503" {
		t.Fatalf("expected the server's 503, got %q", got)
	}
	if h.px.allowLaunch("get_user", time.Now()) {
		t.Fatal("early calls must be paused while the server returns 5xx")
	}
	h.px.mu.Lock()
	paused := time.Now().Before(h.px.pauseAll)
	h.px.mu.Unlock()
	if !paused {
		t.Fatal("5xx from the server should pause early calls")
	}
}

func TestOffSwitch(t *testing.T) {
	h := newHarness(t, accel("get_order"), nil)
	admin := httptest.NewServer(h.px.AdminHandler())
	defer admin.Close()
	resp, _ := http.Post(admin.URL+"/off", "", nil)
	resp.Body.Close()
	h.call("c", "", "get_order", map[string]string{"order_id": "o-1"})
	if _, how := h.call("c", "", "get_order", map[string]string{"order_id": "o-1"}); how != "" {
		t.Fatal("off switch ignored")
	}
	resp, _ = http.Post(admin.URL+"/on", "", nil)
	resp.Body.Close()
	if h.px.Mode() != policy.ModeAccelerate {
		t.Fatal("on switch")
	}
	resp, _ = http.Get(admin.URL + "/metrics")
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), "fetchahead_tool_calls ") {
		t.Fatalf("metrics: %s", data)
	}
	resp, _ = http.Get(admin.URL + "/stats")
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), `"approved_tools"`) {
		t.Fatalf("stats: %s", data)
	}
}

func TestVerifySamplingCatchesMismatch(t *testing.T) {
	p := accel("get_user", "get_order")
	p.VerifyRate = 1
	h := newHarness(t, p, nil)
	// Serve a stored result, then change data behind Fetchahead's back
	// (a write that did not go through the proxy).
	h.call("c", "", "get_user", map[string]string{"user_id": "u-1"})
	h.fake.mu.Lock()
	h.fake.status["c|o-1"] = "cancelled"
	h.fake.mu.Unlock()
	if _, how := h.call("c", "", "get_user", map[string]string{"user_id": "u-1"}); how != "early" {
		t.Fatal("expected a stored result to be served")
	}
	waitFor(t, "verification", func() bool { return h.px.Stats().Mismatches.Load() == 1 })
	if h.px.eligible("get_user") {
		t.Fatal("tool must be switched off after a mismatch")
	}
}

func TestBudgetLimitsExtraCalls(t *testing.T) {
	p := accel("get_order", "get_user")
	p.Budget = 0
	p.MaxPerStep = 1
	h := newHarness(t, p, nil)
	h.train(4) // learning conversations also launch early calls and use tokens
	launched := h.px.Stats().EarlyLaunched.Load()
	// With zero budget, only the initial burst (2 tokens) plus refunds for
	// used results can ever be spent.
	for i := 0; i < 10; i++ {
		conv := fmt.Sprintf("b-%d", i)
		h.call(conv, "", "get_order", map[string]string{"order_id": fmt.Sprintf("o-%d", 500+i)})
	}
	time.Sleep(50 * time.Millisecond)
	if got := h.px.Stats().EarlyLaunched.Load() - launched; got > 2 {
		t.Fatalf("budget exceeded: %d extra early calls", got)
	}
}

func TestPolicyRejectsBadConfig(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("missing upstream must fail")
	}
	u, _ := url.Parse("http://x")
	if _, err := New(Config{Upstream: u, Secret: []byte("short")}); err == nil {
		t.Fatal("short secret must fail")
	}
}

func TestUnlistedToolIsAWriteBarrierEvenIfAnnotatedReadOnly(t *testing.T) {
	h := newHarness(t, accel("get_user"), nil)
	resp, err := http.Post(h.front.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":"l","method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	h.call("c", "", "get_user", map[string]string{"user_id": "u-1"})
	before := h.px.Stats().WriteBarriers.Load()
	// get_order is annotated read-only by the server but not approved, and
	// annotations are not trusted: it must clear what was fetched.
	h.call("c", "", "get_order", map[string]string{"order_id": "o-1"})
	if h.px.Stats().WriteBarriers.Load() != before+1 {
		t.Fatal("unlisted tool must act as a write barrier when annotations are not trusted")
	}
	if _, how := h.call("c", "", "get_user", map[string]string{"user_id": "u-1"}); how == "early" {
		t.Fatal("stored result survived a barrier")
	}
}

// followPolicy approves search and fetch and turns on list following only,
// so no ordinary guess can explain an early call.
func followPolicy(k int) *policy.Policy {
	p := accel("search", "fetch")
	p.MaxPerStep = 0
	p.FollowLists = k
	return p
}

// research runs one search and reads the first n results.
func (h *harness) research(conv, q string, n int) []string {
	h.call(conv, "", "search", map[string]string{"query": q})
	var how []string
	for i := 1; i <= n; i++ {
		_, hw := h.call(conv, "", "fetch", map[string]string{"id": fmt.Sprintf("%s-%d", q, i)})
		how = append(how, hw)
	}
	return how
}

func TestFollowListsServesSearchResultsEarly(t *testing.T) {
	h := newHarness(t, followPolicy(2), nil)
	for i := 0; i < 4; i++ {
		h.research(fmt.Sprintf("train-%d", i), fmt.Sprintf("t%d", i), 2)
	}
	_, before := h.fake.counts("fetch")
	h.call("live", "", "search", map[string]string{"query": "live"})
	waitFor(t, "two early fetches", func() bool { _, e := h.fake.counts("fetch"); return e >= before+2 })
	realBefore, _ := h.fake.counts("fetch")
	for i := 1; i <= 2; i++ {
		got, how := h.call("live", "", "fetch", map[string]string{"id": fmt.Sprintf("live-%d", i)})
		if how != "early" {
			t.Fatalf("read %d: got %q, want an early result", i, how)
		}
		if want := fmt.Sprintf("article live-%d", i); !strings.Contains(got, want) {
			t.Fatalf("read %d served %q", i, got)
		}
	}
	if realAfter, _ := h.fake.counts("fetch"); realAfter != realBefore {
		t.Fatal("served reads must not reach the server again")
	}
	// Each read moves the window: the third result is requested ahead too.
	waitFor(t, "third early fetch", func() bool { _, e := h.fake.counts("fetch"); return e >= before+3 })
	if n := h.px.Stats().FollowLaunched.Load(); n < 3 {
		t.Fatalf("follow_launched = %d", n)
	}
	led := h.ledger()
	if !strings.Contains(led, `"kind":"follow"`) {
		t.Fatal("the ledger should mark list following")
	}
	if strings.Contains(led, "live-1") || strings.Contains(led, "article") {
		t.Fatal("ledger must not contain argument values or results")
	}
}

func TestFollowListsOffMakesNoEarlyCalls(t *testing.T) {
	h := newHarness(t, followPolicy(0), nil)
	for i := 0; i < 5; i++ {
		h.research(fmt.Sprintf("c-%d", i), fmt.Sprintf("q%d", i), 2)
	}
	time.Sleep(50 * time.Millisecond)
	if _, early := h.fake.counts("fetch"); early != 0 {
		t.Fatalf("%d early fetches with list following off", early)
	}
}

func TestFollowListsNeverCallsUnapprovedTools(t *testing.T) {
	p := accel("search") // fetch is not approved
	p.MaxPerStep = 0
	p.FollowLists = 3
	h := newHarness(t, p, nil)
	for i := 0; i < 5; i++ {
		h.research(fmt.Sprintf("c-%d", i), fmt.Sprintf("q%d", i), 2)
	}
	time.Sleep(50 * time.Millisecond)
	if _, early := h.fake.counts("fetch"); early != 0 {
		t.Fatalf("%d early calls to a tool that was never approved", early)
	}
}

func TestFollowListsRespectWriteBarrier(t *testing.T) {
	h := newHarness(t, followPolicy(2), nil)
	for i := 0; i < 4; i++ {
		h.research(fmt.Sprintf("train-%d", i), fmt.Sprintf("t%d", i), 2)
	}
	_, before := h.fake.counts("fetch")
	h.call("live", "", "search", map[string]string{"query": "w"})
	waitFor(t, "early fetches", func() bool { _, e := h.fake.counts("fetch"); return e >= before+2 })
	// A call that may change data discards everything fetched ahead.
	h.call("live", "", "cancel_order", map[string]string{"order_id": "o-1"})
	if _, how := h.call("live", "", "fetch", map[string]string{"id": "w-1"}); how == "early" {
		t.Fatal("a result fetched before a write must not be served")
	}
}

func TestFollowListsInShadowMakeNoCalls(t *testing.T) {
	p := followPolicy(2)
	p.Mode = policy.ModeShadow
	h := newHarness(t, p, nil)
	for i := 0; i < 4; i++ {
		h.research(fmt.Sprintf("train-%d", i), fmt.Sprintf("t%d", i), 2)
	}
	hitsBefore := h.px.Stats().ShadowHits.Load()
	for _, how := range h.research("live", "live", 2) {
		if how == "early" {
			t.Fatal("shadow mode must never answer early")
		}
	}
	if _, early := h.fake.counts("fetch"); early != 0 {
		t.Fatalf("shadow mode made %d extra calls", early)
	}
	if got := h.px.Stats().ShadowHits.Load() - hitsBefore; got != 2 {
		t.Fatalf("shadow hits for the two reads = %d, want 2", got)
	}
	if !strings.Contains(h.ledger(), `"kind":"follow"`) {
		t.Fatal("the ledger should mark list following")
	}
}
