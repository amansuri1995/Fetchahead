package analyze

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// LedgerReport summarises a proxy ledger: what Fetchahead did (accelerate
// mode) or would have done (shadow mode).
type LedgerReport struct {
	Calls         int                    `json:"tool_calls"`
	Forwarded     int                    `json:"forwarded"`
	Served        int                    `json:"served_early"`
	Joined        int                    `json:"joined_in_flight"`
	ShadowHits    int                    `json:"shadow_hits"`
	ToolSec       float64                `json:"tool_seconds_forwarded"`
	SavedSec      float64                `json:"saved_seconds"`
	ShadowSec     float64                `json:"shadow_saved_seconds"`
	EarlyOK       int                    `json:"early_ok"`
	EarlyFailed   int                    `json:"early_failed"`
	EarlyDiscard  int                    `json:"early_discarded"`
	Mismatches    int                    `json:"mismatches"`
	Conversations int                    `json:"conversations"`
	Tools         map[string]*LedgerTool `json:"tools"`
}

// LedgerTool is per-tool ledger totals.
type LedgerTool struct {
	Calls     int     `json:"calls"`
	Early     int     `json:"answered_early"`
	Shadow    int     `json:"shadow_hits"`
	ToolSec   float64 `json:"tool_seconds"`
	SavedSec  float64 `json:"saved_seconds"`
	ShadowSec float64 `json:"shadow_saved_seconds"`
}

// ReadLedger aggregates ledger lines.
func ReadLedger(r io.Reader) (*LedgerReport, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	rep := &LedgerReport{Tools: map[string]*LedgerTool{}}
	convs := map[string]bool{}
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e struct {
			Event     string  `json:"event"`
			Conv      string  `json:"conv"`
			Tool      string  `json:"tool"`
			Outcome   string  `json:"outcome"`
			LatencyMS float64 `json:"latency_ms"`
			SavedMS   float64 `json:"saved_ms"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("ledger line %d: %w", n, err)
		}
		switch e.Event {
		case "call":
			convs[e.Conv] = true
			t := rep.Tools[e.Tool]
			if t == nil {
				t = &LedgerTool{}
				rep.Tools[e.Tool] = t
			}
			rep.Calls++
			t.Calls++
			switch e.Outcome {
			case "served", "joined":
				if e.Outcome == "served" {
					rep.Served++
				} else {
					rep.Joined++
				}
				t.Early++
				rep.SavedSec += e.SavedMS / 1000
				t.SavedSec += e.SavedMS / 1000
			case "forwarded", "shadow_hit":
				rep.Forwarded++
				rep.ToolSec += e.LatencyMS / 1000
				t.ToolSec += e.LatencyMS / 1000
				if e.Outcome == "shadow_hit" {
					rep.ShadowHits++
					t.Shadow++
					rep.ShadowSec += e.SavedMS / 1000
					t.ShadowSec += e.SavedMS / 1000
				}
			}
		case "early":
			switch e.Outcome {
			case "early_ok":
				rep.EarlyOK++
			case "early_failed":
				rep.EarlyFailed++
			case "early_discarded":
				rep.EarlyDiscard++
			}
		case "mismatch":
			rep.Mismatches++
		}
	}
	rep.Conversations = len(convs)
	return rep, sc.Err()
}

// Text renders the ledger report.
func (r *LedgerReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fetchahead ledger: %d tool calls in %d conversations\n", r.Calls, r.Conversations)
	if r.Served+r.Joined > 0 {
		fmt.Fprintf(&b, "  answered early        %d (%d ready, %d joined in flight)\n", r.Served+r.Joined, r.Served, r.Joined)
		fmt.Fprintf(&b, "  time saved            %s\n", secs(r.SavedSec))
	}
	if r.ShadowHits > 0 {
		fmt.Fprintf(&b, "  shadow: would have answered %d calls early, saving %s\n", r.ShadowHits, secs(r.ShadowSec))
	}
	base := r.ToolSec + r.SavedSec
	if base > 0 {
		fmt.Fprintf(&b, "  tool wait saved       %.1f%% (accelerate), %.1f%% (shadow estimate)\n", 100*r.SavedSec/base, 100*r.ShadowSec/math1(r.ToolSec))
	}
	if r.EarlyOK+r.EarlyFailed+r.EarlyDiscard > 0 {
		fmt.Fprintf(&b, "  early calls           %d ok, %d failed, %d discarded by a write\n", r.EarlyOK, r.EarlyFailed, r.EarlyDiscard)
	}
	fmt.Fprintf(&b, "  verification mismatches %d\n\n", r.Mismatches)
	names := make([]string, 0, len(r.Tools))
	for k := range r.Tools {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool { return r.Tools[names[i]].Calls > r.Tools[names[j]].Calls })
	fmt.Fprintf(&b, "  %-32s %7s %7s %7s %10s %10s\n", "tool", "calls", "early", "shadow", "saved", "shadow")
	for _, n := range names {
		t := r.Tools[n]
		fmt.Fprintf(&b, "  %-32s %7d %7d %7d %10s %10s\n", trunc(n, 32), t.Calls, t.Early, t.Shadow, secs(t.SavedSec), secs(t.ShadowSec))
	}
	return b.String()
}

func math1(x float64) float64 {
	if x <= 0 {
		return 1
	}
	return x
}
