package trace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fixture(name string) string { return filepath.Join("..", "..", "testdata", name) }

func TestTauBench(t *testing.T) {
	convs, err := ReadFile(fixture("synthetic-retail.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 40 {
		t.Fatalf("got %d runs", len(convs))
	}
	c := convs[0]
	if c.Domain != "retail" || c.Model != "synthetic" || c.Format != FormatTauBench {
		t.Fatalf("metadata: %+v", c)
	}
	if len(c.Calls) != 5 {
		t.Fatalf("calls: %d", len(c.Calls))
	}
	if c.Calls[0].B2B || !c.Calls[1].B2B || !c.Calls[2].B2B || c.Calls[3].B2B || !c.Calls[4].B2B {
		t.Fatalf("back-to-back flags wrong: %+v", c.Calls)
	}
	if string(c.Calls[0].Result) != "user_000" {
		t.Fatalf("result: %s", c.Calls[0].Result)
	}
	if string(c.Calls[1].Args) != `{"user_id": "user_000"}` {
		t.Fatalf("args from string: %s", c.Calls[1].Args)
	}
}

func TestJSONL(t *testing.T) {
	convs, err := ReadFile(fixture("support.jsonl"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 30 || convs[0].Format != FormatJSONL {
		t.Fatalf("got %d", len(convs))
	}
	c := convs[0]
	if !c.Timed() || len(c.Calls) != 4 {
		t.Fatal("expected a timed conversation of 4 calls")
	}
	if c.Calls[1].Latency() != 1100*time.Millisecond {
		t.Fatalf("latency: %v", c.Calls[1].Latency())
	}
	if c.Calls[0].B2B || !c.Calls[1].B2B || c.Calls[3].B2B {
		t.Fatal("back-to-back flags")
	}
}

func TestJSONLErrors(t *testing.T) {
	dir := t.TempDir()
	for i, body := range []string{`{"args":{}}`, `{"tool":"x","start":"yesterday"}`, `nope`} {
		p := filepath.Join(dir, "bad.jsonl")
		os.WriteFile(p, []byte(body+"\n"), 0o600)
		if _, err := ReadFile(p, FormatJSONL); err == nil {
			t.Fatalf("case %d should fail", i)
		}
	}
}

func TestClaudeCode(t *testing.T) {
	convs, err := ReadFile(fixture("claude-code-session.jsonl"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(convs))
	}
	a := convs[0]
	if a.Format != FormatClaudeCode || len(a.Calls) != 3 {
		t.Fatalf("task 1: %d calls (sidechain must be ignored)", len(a.Calls))
	}
	if a.Calls[0].Tool != "Grep" || a.Calls[0].Latency() != 400*time.Millisecond {
		t.Fatalf("first call: %+v", a.Calls[0])
	}
	if string(a.Calls[1].Result) != "package p" {
		t.Fatalf("block result: %q", a.Calls[1].Result)
	}
	if a.Calls[0].B2B || !a.Calls[1].B2B {
		t.Fatal("b2b flags")
	}
	if a.End.Sub(a.Start) != 12*time.Second {
		t.Fatalf("task span: %v", a.End.Sub(a.Start))
	}
}

func TestDetectAndExpand(t *testing.T) {
	files, err := Expand([]string{filepath.Join("..", "..", "testdata")})
	if err != nil || len(files) < 3 {
		t.Fatalf("expand: %v %v", files, err)
	}
	if _, err := Expand([]string{"does-not-exist"}); err == nil {
		t.Fatal("missing path must fail")
	}
	if Detect("x.json", []byte(`[]`)) != FormatTauBench || Detect("x.jsonl", []byte(`{"tool":"a"}`)) != FormatJSONL {
		t.Fatal("detect")
	}
}
