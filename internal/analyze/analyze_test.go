package analyze

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amansuri1995/fetchahead/internal/trace"
)

func load(t *testing.T, name string) []trace.Conversation {
	t.Helper()
	cs, err := trace.ReadFile(filepath.Join("..", "..", "testdata", name), "")
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestTimedAnalysis(t *testing.T) {
	ro := map[string]bool{"lookup_customer": true, "list_orders": true, "get_shipment": true}
	r := Run(load(t, "support.jsonl"), Options{ReadOnly: func(s string) bool { return ro[s] }})
	if r.Conversations != 30 || r.Calls != 120 || r.Timed != 30 {
		t.Fatalf("counts: %+v", r)
	}
	if r.ToolShare < 0.2 || r.ToolShare > 0.6 {
		t.Fatalf("tool share %.2f", r.ToolShare)
	}
	if r.Coverage < 0.5 {
		t.Fatalf("a fixed pattern should be predictable, coverage %.2f", r.Coverage)
	}
	if r.ProjectedPct <= 0 || r.ProjectedSec > r.ToolSec {
		t.Fatalf("projection: %.3f (%.1fs of %.1fs tools)", r.ProjectedPct, r.ProjectedSec, r.ToolSec)
	}
	if r.SecondHalf < r.FirstHalf {
		t.Fatal("learning should not get worse on a fixed pattern")
	}
	if !strings.Contains(r.Verdict, "%") {
		t.Fatalf("verdict: %s", r.Verdict)
	}
	txt := r.Text()
	for _, want := range []string{"Where the time goes", "get_shipment", "Predictability"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("text report misses %q", want)
		}
	}
	if strings.Contains(txt, "cust-1000") || bytes.Contains(r.JSON(), []byte("cust-1000")) || bytes.Contains(r.HTML(), []byte("cust-1000")) {
		t.Fatal("reports must not contain argument or result values")
	}
	var back map[string]any
	if err := json.Unmarshal(r.JSON(), &back); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(r.HTML(), []byte("<table>")) {
		t.Fatal("html")
	}
}

func TestUntimedAndUpperBound(t *testing.T) {
	r := Run(load(t, "synthetic-retail.json"), Options{})
	if r.Timed != 0 || r.ReadOnlyGiven {
		t.Fatal("tau-bench has no timing; no list given")
	}
	if len(r.Notes) < 2 {
		t.Fatalf("expected notes about missing timing and read-only list: %v", r.Notes)
	}
}

func TestClaudeCodeAnalysis(t *testing.T) {
	r := Run(load(t, "claude-code-session.jsonl"), Options{ReadOnly: func(s string) bool { return trace.ClaudeCodeReadOnly[s] }})
	if r.Conversations != 2 || r.Calls != 4 || r.Timed != 2 {
		t.Fatalf("%+v", r)
	}
}

func TestLedger(t *testing.T) {
	in := strings.Join([]string{
		`{"ts":"x","event":"call","conv":"a","tool":"get","outcome":"forwarded","latency_ms":500}`,
		`{"ts":"x","event":"call","conv":"a","tool":"get","outcome":"served","saved_ms":400}`,
		`{"ts":"x","event":"call","conv":"b","tool":"get","outcome":"shadow_hit","latency_ms":300,"saved_ms":300}`,
		`{"ts":"x","event":"early","tool":"get","outcome":"early_ok"}`,
		`{"ts":"x","event":"mismatch","tool":"get"}`,
		``,
	}, "\n")
	r, err := ReadLedger(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if r.Calls != 3 || r.Served != 1 || r.ShadowHits != 1 || r.Conversations != 2 || r.Mismatches != 1 || r.EarlyOK != 1 {
		t.Fatalf("%+v", r)
	}
	if r.SavedSec != 0.4 {
		t.Fatalf("saved %v", r.SavedSec)
	}
	if !strings.Contains(r.Text(), "answered early") {
		t.Fatal(r.Text())
	}
	if _, err := ReadLedger(strings.NewReader("garbage\n")); err == nil {
		t.Fatal("bad ledger must fail")
	}
}
