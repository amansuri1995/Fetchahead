package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeWiki answers like the MediaWiki Action API for three articles.
func fakeWiki(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("User-Agent"), "FetchaheadResearchServer") {
			http.Error(w, "missing user agent", http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case q.Get("list") == "search":
			io.WriteString(w, `{"query":{"search":[{"title":"Speculative execution","pageid":101},{"title":"Branch predictor","pageid":102},{"title":"AC/DC","pageid":103}]}}`)
		case q.Get("prop") == "extracts|info" && q.Get("pageids") == "101":
			io.WriteString(w, `{"query":{"pages":[{"pageid":101,"title":"Speculative execution","extract":"`+strings.Repeat("a", 3000)+`","fullurl":"https://en.wikipedia.org/wiki/Speculative_execution"}]}}`)
		case q.Get("prop") == "extracts|info" && q.Get("pageids") == "102":
			io.WriteString(w, `{"query":{"pages":[{"pageid":102,"title":"Branch predictor","extract":"Short text."}]}}`)
		case q.Get("prop") == "extracts|info":
			io.WriteString(w, `{"query":{"pages":[{"pageid":999,"missing":true}]}}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testServer(t *testing.T, maxChars int) (*server, string) {
	t.Helper()
	api := fakeWiki(t)
	s := newServer(&wiki{
		api: api.URL, lang: "en", results: 5, maxChars: maxChars,
		hc: &http.Client{Timeout: 5 * time.Second}, userAgent: "FetchaheadResearchServer/test",
	})
	mcp := httptest.NewServer(s)
	t.Cleanup(mcp.Close)
	return s, mcp.URL
}

func post(t *testing.T, url string, headers map[string]string, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("bad JSON %q: %v", raw, err)
		}
	}
	return resp, out
}

func callTool(t *testing.T, url string, headers map[string]string, name, args string) map[string]any {
	t.Helper()
	_, out := post(t, url, headers, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in %v", out)
	}
	return res
}

func TestInitializeHandsOutSession(t *testing.T) {
	_, url := testServer(t, 40000)
	resp, out := post(t, url, nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if id := resp.Header.Get("Mcp-Session-Id"); len(id) != 32 {
		t.Fatalf("session id %q, want 32 hex characters", id)
	}
	res := out["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" {
		t.Fatalf("protocolVersion %v", res["protocolVersion"])
	}
	_, out = post(t, url, nil, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if v := out["result"].(map[string]any)["protocolVersion"]; v != defaultVersion {
		t.Fatalf("unknown version answered with %v, want %s", v, defaultVersion)
	}
}

func TestNotificationIsAccepted(t *testing.T) {
	_, url := testServer(t, 40000)
	resp, out := post(t, url, nil, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if resp.StatusCode != http.StatusAccepted || out != nil {
		t.Fatalf("status %d body %v", resp.StatusCode, out)
	}
}

func TestToolsAreReadOnly(t *testing.T) {
	_, url := testServer(t, 40000)
	_, out := post(t, url, nil, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("%d tools", len(tools))
	}
	for _, tl := range tools {
		m := tl.(map[string]any)
		ann := m["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true {
			t.Fatalf("%v is not marked read-only", m["name"])
		}
	}
}

func TestSearchThenFetch(t *testing.T) {
	_, url := testServer(t, 40000)
	res := callTool(t, url, nil, "search", `{"query":"speculative execution"}`)
	if res["isError"] != false {
		t.Fatalf("search failed: %v", res)
	}
	sc := res["structuredContent"].(map[string]any)
	results := sc["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("%d results", len(results))
	}
	first := results[0].(map[string]any)
	if first["id"] != "101" || first["url"] != "https://en.wikipedia.org/wiki/Speculative_execution" {
		t.Fatalf("first result %v", first)
	}
	if third := results[2].(map[string]any); third["url"] != "https://en.wikipedia.org/wiki/AC/DC" {
		t.Fatalf("title with a slash: %v", third["url"])
	}
	// The text content carries the same JSON, for clients that ignore
	// structured content (and for Fetchahead, which learns from either).
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	var fromText map[string]any
	if err := json.Unmarshal([]byte(text), &fromText); err != nil || len(fromText["results"].([]any)) != 3 {
		t.Fatalf("text content %q", text)
	}

	doc := callTool(t, url, nil, "fetch", `{"id":"101"}`)
	if doc["isError"] != false {
		t.Fatalf("fetch failed: %v", doc)
	}
	d := doc["structuredContent"].(map[string]any)
	if d["id"] != "101" || d["title"] != "Speculative execution" || len(d["text"].(string)) != 3000 {
		t.Fatalf("document %v", d["title"])
	}
	// No fullurl in the answer: the URL is built from the title.
	if d2 := callTool(t, url, nil, "fetch", `{"id":"102"}`)["structuredContent"].(map[string]any); d2["url"] != "https://en.wikipedia.org/wiki/Branch_predictor" {
		t.Fatalf("built url %v", d2["url"])
	}
}

func TestFetchRefusesBadAndMissingIDs(t *testing.T) {
	_, url := testServer(t, 40000)
	for _, args := range []string{`{"id":"101&action=edit"}`, `{"id":"999"}`, `{"id":""}`, `{}`} {
		if res := callTool(t, url, nil, "fetch", args); res["isError"] != true {
			t.Fatalf("fetch %s did not fail: %v", args, res)
		}
	}
	if res := callTool(t, url, nil, "search", `{"query":"   "}`); res["isError"] != true {
		t.Fatalf("empty search did not fail")
	}
}

func TestLongArticlesAreTruncated(t *testing.T) {
	_, url := testServer(t, 1000)
	d := callTool(t, url, nil, "fetch", `{"id":"101"}`)["structuredContent"].(map[string]any)
	if text := d["text"].(string); !strings.HasSuffix(text, "[truncated]") || len(text) != 1000+len("\n\n[truncated]") {
		t.Fatalf("text of %d characters", len(text))
	}
}

func TestProtocolErrors(t *testing.T) {
	_, url := testServer(t, 40000)
	for body, code := range map[string]float64{
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`: -32600,
		`not json`: -32700,
		`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`:                      -32601,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit"}}`: -32602,
	} {
		_, out := post(t, url, nil, body)
		e, ok := out["error"].(map[string]any)
		if !ok || e["code"] != code {
			t.Fatalf("%s: got %v, want code %v", body, out, code)
		}
	}
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", resp.StatusCode)
	}
}

func TestRankLogHoldsNoQueriesOrIDs(t *testing.T) {
	s, url := testServer(t, 40000)
	var buf bytes.Buffer
	s.track.out = &buf
	h := map[string]string{"Fetchahead-Conversation": "conv-1"}
	callTool(t, url, h, "search", `{"query":"speculative execution"}`)
	callTool(t, url, h, "fetch", `{"id":"102"}`)
	callTool(t, url, h, "fetch", `{"id":"101"}`)
	callTool(t, url, nil, "fetch", `{"id":"101"}`) // no conversation: no rank
	early := map[string]string{"Fetchahead-Conversation": "conv-1", "Fetchahead-Early": "1"}
	callTool(t, url, early, "fetch", `{"id":"101"}`) // made ahead by Fetchahead: no rank

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("%d lines: %s", len(lines), buf.String())
	}
	var ev []rankEvent
	for _, l := range lines {
		var e rankEvent
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		ev = append(ev, e)
	}
	if ev[0].Event != "search" || ev[0].Results != 3 || ev[0].Conv == "" {
		t.Fatalf("search event %+v", ev[0])
	}
	if ev[1].Rank == nil || *ev[1].Rank != 2 || !*ev[1].SeenBefore {
		t.Fatalf("second result fetched: %+v", ev[1])
	}
	if ev[2].Rank == nil || *ev[2].Rank != 1 {
		t.Fatalf("first result fetched: %+v", ev[2])
	}
	if ev[3].Rank != nil || ev[3].Conv != "" {
		t.Fatalf("untracked fetch: %+v", ev[3])
	}
	if ev[4].Rank != nil || !ev[4].Early {
		t.Fatalf("early fetch must carry no rank: %+v", ev[4])
	}
	for _, banned := range []string{"speculative", "101", "102", "conv-1", "Branch"} {
		if strings.Contains(buf.String(), `"`+banned) || strings.Contains(buf.String(), banned+`"`) {
			t.Fatalf("rank log holds %q: %s", banned, buf.String())
		}
	}
}

func TestValidLang(t *testing.T) {
	for s, want := range map[string]bool{"en": true, "pt-br": true, "simple": true, "E": false, "en.evil.com": false, "": false} {
		if validLang(s) != want {
			t.Fatalf("validLang(%q) = %v", s, !want)
		}
	}
}
