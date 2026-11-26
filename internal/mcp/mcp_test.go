package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRequest(t *testing.T) {
	r, err := ParseRequest([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_order","arguments":{"id":"A1"},"_meta":{"traceparent":"00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Method != MethodToolsCall || string(r.ID) != "7" || r.IsNotification() {
		t.Fatalf("bad parse: %+v", r)
	}
	tc, err := r.ToolCall()
	if err != nil {
		t.Fatal(err)
	}
	if tc.Name != "get_order" || string(tc.Arguments) != `{"id":"A1"}` {
		t.Fatalf("bad tool call: %+v", tc)
	}
	if got := TraceID(tc.Meta); got != "0af7651916cd43dd8448eb211c80319c" {
		t.Fatalf("trace id: %q", got)
	}
	if _, err := ParseRequest([]byte(`[{"jsonrpc":"2.0"}]`)); err != ErrBatch {
		t.Fatalf("batch: %v", err)
	}
	if _, err := ParseRequest([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)); err == nil {
		t.Fatal("a response is not a request")
	}
	n, _ := ParseRequest([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if !n.IsNotification() {
		t.Fatal("notification")
	}
}

func TestTraceIDRejectsBadValues(t *testing.T) {
	for _, m := range []string{``, `{}`, `{"traceparent":"bad"}`, `{"traceparent":"00-00000000000000000000000000000000-00f067aa0ba902b7-01"}`} {
		if TraceID(json.RawMessage(m)) != "" {
			t.Fatalf("expected no trace id for %s", m)
		}
	}
}

func TestCacheable(t *testing.T) {
	ok := &Response{Result: json.RawMessage(`{"content":[{"type":"text","text":"x"}]}`)}
	if !Cacheable(ok) {
		t.Fatal("plain success must be cacheable")
	}
	for name, r := range map[string]*Response{
		"rpc error":      {Error: &RPCError{Code: -32000, Message: "x"}},
		"tool error":     {Result: json.RawMessage(`{"isError":true,"content":[]}`)},
		"input required": {Result: json.RawMessage(`{"resultType":"input_required"}`)},
		"empty":          {},
		"nil":            nil,
	} {
		if Cacheable(r) {
			t.Fatalf("%s must not be cacheable", name)
		}
	}
}

func TestFindResponseJSONAndSSE(t *testing.T) {
	id := json.RawMessage(`"abc"`)
	body := []byte(`{"jsonrpc":"2.0","id":"abc","result":{"content":[{"type":"text","text":"hi"}]}}`)
	r, err := FindResponse("application/json", body, id)
	if err != nil || r == nil {
		t.Fatalf("json: %v", err)
	}
	sse := "event: message\n" +
		"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n" +
		": keep-alive\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\"id\":\"other\",\"result\":{}}\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\n" +
		"data: \"id\":\"abc\",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"hi\"}]}}\n\n"
	r, err = FindResponse("text/event-stream; charset=utf-8", []byte(sse), id)
	if err != nil {
		t.Fatalf("sse: %v", err)
	}
	if !strings.Contains(string(r.Result), "hi") {
		t.Fatalf("wrong result %s", r.Result)
	}
	if _, err := FindResponse("text/event-stream", []byte("data: {}\n\n"), id); err == nil {
		t.Fatal("missing response must be an error")
	}
	if _, err := FindResponse("application/json", []byte(`{"jsonrpc":"2.0","id":"zzz","result":{}}`), id); err == nil {
		t.Fatal("id mismatch must be an error")
	}
}

func TestResultPayload(t *testing.T) {
	got := ResultPayload(json.RawMessage(`{"content":[{"type":"text","text":"{\"a\":"},{"type":"image"},{"type":"text","text":"1}"}]}`))
	if string(got) != `{"a":1}` {
		t.Fatalf("text join: %s", got)
	}
	got = ResultPayload(json.RawMessage(`{"content":[{"type":"text","text":"x"}],"structuredContent":{"b":2}}`))
	if string(got) != `{"b":2}` {
		t.Fatalf("structured: %s", got)
	}
}

func TestParseToolsList(t *testing.T) {
	tools, err := ParseToolsList(json.RawMessage(`{"tools":[{"name":"a","annotations":{"readOnlyHint":true}},{"name":"b"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if ro, ok := tools[0].ReadOnlyHint(); !ok || !ro {
		t.Fatal("a is read-only")
	}
	if _, ok := tools[1].ReadOnlyHint(); ok {
		t.Fatal("b has no hint")
	}
}

func TestEncodeResponse(t *testing.T) {
	b := EncodeResponse(json.RawMessage(`5`), json.RawMessage(`{"x":1}`))
	if string(b) != `{"jsonrpc":"2.0","id":5,"result":{"x":1}}` {
		t.Fatalf("got %s", b)
	}
}

func FuzzScanEvents(f *testing.F) {
	f.Add("data: a\n\ndata: b\ndata: c\n\n")
	f.Add(": comment\nevent: x\ndata:y\n")
	f.Fuzz(func(t *testing.T, in string) {
		_ = ScanEvents(strings.NewReader(in), func([]byte) bool { return true })
		_, _ = FindResponse("text/event-stream", []byte(in), json.RawMessage(`1`))
		_, _ = ParseRequest([]byte(in))
	})
}
