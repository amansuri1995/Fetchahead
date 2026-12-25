package bench

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/policy"
	"github.com/amansuri1995/Fetchahead/internal/trace"
)

func TestLatencyIsDeterministicAndCentred(t *testing.T) {
	l := Latency{Median: 100 * time.Millisecond, Sigma: 0.5}
	a, b := l.Draw("a"), l.Draw("a")
	if a != b {
		t.Fatal("same key must give the same latency")
	}
	below := 0
	for i := 0; i < 2000; i++ {
		if l.Draw(string(rune(i))+"k") < l.Median {
			below++
		}
	}
	if below < 900 || below > 1100 {
		t.Fatalf("median is off: %d of 2000 below", below)
	}
	if (Latency{}).Draw("x") != 0 {
		t.Fatal("zero latency")
	}
}

func TestMockEpochs(t *testing.T) {
	convs, err := trace.ReadFile(filepath.Join("..", "..", "testdata", "synthetic-retail.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	m, skipped := NewMock(convs[:1], trace.TauReadOnly["retail"], Latency{}, 1)
	if len(skipped) != 0 || !m.Has(convs[0].ID) {
		t.Fatal("recording rejected")
	}
}

func TestReplayIsCorrectAndFaster(t *testing.T) {
	o := Options{
		DataDir:     filepath.Join("..", "..", "testdata"),
		SplitFile:   filepath.Join("..", "..", "testdata", "synthetic_split.json"),
		Domain:      "retail",
		ToolLatency: Latency{Median: 40 * time.Millisecond, Sigma: 0.2},
		Think:       Latency{Median: 80 * time.Millisecond, Sigma: 0.2},
		UserTurn:    50 * time.Millisecond,
		TimeScale:   1,
		Concurrency: 8,
		Policy:      policy.Default(),
	}
	// The fixture file is named synthetic-retail.json, which LoadTau finds.
	rep, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.Text())
	if rep.TestRuns == 0 {
		t.Fatal("no test runs")
	}
	if rep.Direct.WrongAnswers != 0 || rep.Fetchahead.WrongAnswers != 0 {
		t.Fatalf("wrong answers: direct %d, fetchahead %d", rep.Direct.WrongAnswers, rep.Fetchahead.WrongAnswers)
	}
	if rep.Direct.Errors != 0 || rep.Fetchahead.Errors != 0 {
		t.Fatal("errors during replay")
	}
	if rep.Fetchahead.EarlyAnswers == 0 {
		t.Fatal("expected some calls answered early")
	}
	if rep.Fetchahead.ToolWait >= rep.Direct.ToolWait {
		t.Fatalf("no tool wait saved: %v vs %v", rep.Fetchahead.ToolWait, rep.Direct.ToolWait)
	}
}
