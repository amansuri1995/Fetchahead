package predict_test

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amansuri1995/Fetchahead/internal/predict"
	"github.com/amansuri1995/Fetchahead/internal/trace"
)

// TestGoldenTauBench checks the Go predictor against the research
// predictor's published numbers on the public tau-bench trajectories.
// It needs the data: set FETCHAHEAD_TAU_DIR to tau-bench's
// historical_trajectories folder (CI downloads it; see Makefile "golden").
func TestGoldenTauBench(t *testing.T) {
	dir := os.Getenv("FETCHAHEAD_TAU_DIR")
	if dir == "" {
		t.Skip("FETCHAHEAD_TAU_DIR not set")
	}
	if !filepath.IsAbs(dir) {
		// A relative path is taken from the repository root, where
		// `make tau-bench` puts the data; go test runs in this folder.
		dir = filepath.Join("..", "..", dir)
	}
	splitData, err := os.ReadFile(filepath.Join("..", "..", "research", "tau_split.json"))
	if err != nil {
		t.Fatal(err)
	}
	var split map[string]struct{ Train, Test []json.RawMessage }
	if err := json.Unmarshal(splitData, &split); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no trajectories in %s", dir)
	}
	var convs []trace.Conversation
	for _, f := range files {
		cs, err := trace.ReadFile(f, trace.FormatTauBench)
		if err != nil {
			t.Fatal(err)
		}
		convs = append(convs, cs...)
	}
	// Published by research/tau_scored.py (b2b = back-to-back calls).
	want := map[string]struct{ hit1, hit3 float64 }{
		"retail":  {0.374, 0.668},
		"airline": {0.173, 0.374},
	}
	for domain, w := range want {
		inSet := func(xs []json.RawMessage) map[string]bool {
			m := map[string]bool{}
			for _, x := range xs {
				m[strings.Trim(string(x), `"`)] = true
			}
			return m
		}
		train, test := inSet(split[domain].Train), inSet(split[domain].Test)
		m := predict.NewModel()
		var testRuns []predict.EvalRun
		for _, c := range convs {
			if c.Domain != domain {
				continue
			}
			run := ToEval(c)
			if train[c.Task] {
				m.ObserveRun(run.Calls)
			} else if test[c.Task] {
				testRuns = append(testRuns, run)
			}
		}
		ro := trace.TauReadOnly[domain]
		rows := predict.Evaluate(m, testRuns, 3, func(tool string) bool { return ro[tool] })
		s := predict.Summarize(rows)
		t.Logf("%s: b2b n=%d hit@1=%.3f hit@3=%.3f name@1=%.3f | all hit@1=%.3f hit@3=%.3f",
			domain, s.B2BN, s.B2BHit1, s.B2BHit3, s.B2BName1, s.Hit1, s.Hit3)
		for _, th := range predict.Thresholds(rows, []float64{0.2, 0.3, 0.5}) {
			t.Logf("  tau=%.1f coverage=%.3f precision=%.3f launched/step=%.2f wasted/step=%.2f",
				th.Tau, th.Coverage, th.Precision, th.LaunchedPerStep, th.WastedPerStep)
		}
		const tol = 0.01
		if math.Abs(s.B2BHit1-w.hit1) > tol || math.Abs(s.B2BHit3-w.hit3) > tol {
			t.Errorf("%s: got hit@1 %.3f hit@3 %.3f, want %.3f %.3f (±%.2f)", domain, s.B2BHit1, s.B2BHit3, w.hit1, w.hit3, tol)
		}
	}
}

// ToEval converts a trace conversation for the predictor.
func ToEval(c trace.Conversation) predict.EvalRun {
	var r predict.EvalRun
	for _, call := range c.Calls {
		r.Calls = append(r.Calls, predict.NewCall(call.Tool, call.Args, call.Result))
		r.B2B = append(r.B2B, call.B2B)
	}
	return r
}
