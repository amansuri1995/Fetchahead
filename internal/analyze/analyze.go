// Package analyze reports where an agent's time goes and how much of it
// Fetchahead could hide, from traces the team already has. Nothing leaves
// the machine: the report holds tool names and numbers, never arguments or
// results.
package analyze

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/amansuri1995/fetchahead/internal/predict"
	"github.com/amansuri1995/fetchahead/internal/trace"
)

// Options control the analysis.
type Options struct {
	// ReadOnly says which tools may be called early. Nil means every tool
	// is treated as eligible and the projection is an upper bound.
	ReadOnly   func(tool string) bool
	Threshold  float64
	MaxPerStep int
	// IdleCap: gaps and calls longer than this are treated as idle time
	// (a laptop asleep, a user away) and left out of the timing.
	IdleCap time.Duration
}

// ToolRow is per-tool statistics.
type ToolRow struct {
	Tool      string  `json:"tool"`
	Calls     int     `json:"calls"`
	ReadOnly  bool    `json:"read_only"`
	TotalSec  float64 `json:"total_seconds,omitempty"`
	MedianSec float64 `json:"median_seconds,omitempty"`
	P95Sec    float64 `json:"p95_seconds,omitempty"`
	HitRate   float64 `json:"early_hit_rate"` // share of its calls a launched guess matched
}

// Report is the result of an analysis.
type Report struct {
	Generated     time.Time `json:"generated"`
	Formats       []string  `json:"formats"`
	Conversations int       `json:"conversations"`
	Calls         int       `json:"tool_calls"`
	B2BCalls      int       `json:"back_to_back_calls"`
	ReadOnlyGiven bool      `json:"read_only_list_given"`

	Timed         int     `json:"timed_conversations"`
	TotalSec      float64 `json:"total_seconds,omitempty"`
	ToolSec       float64 `json:"tool_seconds,omitempty"`
	ToolShare     float64 `json:"tool_share,omitempty"`
	MedianGapSec  float64 `json:"median_model_gap_seconds,omitempty"`
	ProjectedSec  float64 `json:"projected_saved_seconds,omitempty"`
	ProjectedPct  float64 `json:"projected_saving,omitempty"`
	ProjectedTool float64 `json:"projected_tool_wait_saving,omitempty"`

	Hit1       float64 `json:"b2b_hit1"`
	Hit3       float64 `json:"b2b_hit3"`
	Coverage   float64 `json:"b2b_coverage_at_threshold"`
	Precision  float64 `json:"precision_at_threshold"`
	ExtraCalls float64 `json:"extra_calls_per_call"`
	Threshold  float64 `json:"threshold"`
	FirstHalf  float64 `json:"b2b_coverage_first_half"`
	SecondHalf float64 `json:"b2b_coverage_second_half"`

	Tools   []ToolRow `json:"tools"`
	Verdict string    `json:"verdict"`
	Notes   []string  `json:"notes,omitempty"`
}

// Run analyses conversations. Predictions are evaluated "as live": each
// call is predicted by a model that has only seen earlier calls and earlier
// conversations, exactly as the proxy would learn in production.
func Run(convs []trace.Conversation, o Options) *Report {
	if o.Threshold <= 0 {
		o.Threshold = 0.3
	}
	if o.MaxPerStep <= 0 {
		o.MaxPerStep = 2
	}
	if o.IdleCap <= 0 {
		o.IdleCap = 10 * time.Minute
	}
	r := &Report{Generated: time.Now().UTC(), Threshold: o.Threshold, ReadOnlyGiven: o.ReadOnly != nil}
	eligible := o.ReadOnly
	if eligible == nil {
		eligible = func(string) bool { return true }
	}
	formats := map[string]bool{}
	tools := map[string]*toolAcc{}
	m := predict.NewModel()
	var gaps []float64
	var b2bHit1, b2bHit3, covered, launched, launchedHit int
	var coveredFirst, b2bFirst, coveredSecond, b2bSecond int
	half := len(convs) / 2

	for ci, c := range convs {
		formats[c.Format] = true
		r.Conversations++
		calls := make([]predict.Call, 0, len(c.Calls))
		var savedConv time.Duration
		for i, call := range c.Calls {
			r.Calls++
			ta := tools[call.Tool]
			if ta == nil {
				ta = &toolAcc{}
				tools[call.Tool] = ta
			}
			ta.calls++
			if l := call.Latency(); l > 0 && l <= o.IdleCap {
				ta.lat = append(ta.lat, l.Seconds())
			}
			pc := predict.NewCall(call.Tool, call.Args, call.Result)
			if i > 0 && call.B2B {
				r.B2BCalls++
				want := pc.CanonicalArgs()
				gs := m.Guesses(calls, 3, eligible)
				hitAt := -1
				for gi, g := range gs {
					if g.Tool == call.Tool && want != nil && bytes.Equal(g.Args, want) {
						hitAt = gi
						break
					}
				}
				if hitAt == 0 {
					b2bHit1++
				}
				if hitAt >= 0 {
					b2bHit3++
				}
				// What the proxy would launch: top guesses above the bar.
				hit := false
				for gi, g := range gs {
					if gi >= o.MaxPerStep || g.P < o.Threshold {
						break
					}
					launched++
					if gi == hitAt {
						launchedHit++
						hit = true
					}
				}
				if hit {
					covered++
					ta.hits++
					prev := c.Calls[i-1]
					if !prev.End.IsZero() && !call.Start.IsZero() && call.Latency() <= o.IdleCap {
						gap := call.Start.Sub(prev.End)
						saved := call.Latency()
						if gap < saved {
							saved = gap
						}
						if saved > 0 {
							savedConv += saved
						}
					}
				}
				if ci < half {
					b2bFirst++
					if hit {
						coveredFirst++
					}
				} else {
					b2bSecond++
					if hit {
						coveredSecond++
					}
				}
				prevC := c.Calls[i-1]
				if !prevC.End.IsZero() && !call.Start.IsZero() && call.Start.After(prevC.End) && call.Start.Sub(prevC.End) <= o.IdleCap {
					gaps = append(gaps, call.Start.Sub(prevC.End).Seconds())
				}
			}
			m.Observe(calls, pc)
			calls = append(calls, pc)
		}
		if c.Timed() {
			r.Timed++
			r.TotalSec += activeSeconds(c, o.IdleCap)
			r.ToolSec += unionSeconds(c.Calls, o.IdleCap)
			r.ProjectedSec += savedConv.Seconds()
		}
	}
	for f := range formats {
		r.Formats = append(r.Formats, f)
	}
	sort.Strings(r.Formats)
	r.Hit1, r.Hit3 = ratio(b2bHit1, r.B2BCalls), ratio(b2bHit3, r.B2BCalls)
	r.Coverage, r.Precision = ratio(covered, r.B2BCalls), ratio(launchedHit, launched)
	r.ExtraCalls = ratio(launched-launchedHit, r.Calls)
	r.FirstHalf, r.SecondHalf = ratio(coveredFirst, b2bFirst), ratio(coveredSecond, b2bSecond)
	if r.TotalSec > 0 {
		r.ToolShare = r.ToolSec / r.TotalSec
		r.ProjectedPct = r.ProjectedSec / r.TotalSec
	}
	if r.ToolSec > 0 {
		r.ProjectedTool = r.ProjectedSec / r.ToolSec
	}
	r.MedianGapSec = median(gaps)
	for name, ta := range tools {
		row := ToolRow{Tool: name, Calls: ta.calls, ReadOnly: o.ReadOnly != nil && o.ReadOnly(name), HitRate: ratio(ta.hits, ta.calls)}
		if len(ta.lat) > 0 {
			sort.Float64s(ta.lat)
			for _, x := range ta.lat {
				row.TotalSec += x
			}
			row.MedianSec = quantile(ta.lat, 0.5)
			row.P95Sec = quantile(ta.lat, 0.95)
		}
		r.Tools = append(r.Tools, row)
	}
	sort.Slice(r.Tools, func(i, j int) bool {
		if r.Tools[i].TotalSec != r.Tools[j].TotalSec {
			return r.Tools[i].TotalSec > r.Tools[j].TotalSec
		}
		if r.Tools[i].Calls != r.Tools[j].Calls {
			return r.Tools[i].Calls > r.Tools[j].Calls
		}
		return r.Tools[i].Tool < r.Tools[j].Tool
	})
	r.Verdict, r.Notes = verdict(r)
	return r
}

type toolAcc struct {
	calls, hits int
	lat         []float64
}

func verdict(r *Report) (string, []string) {
	var notes []string
	if !r.ReadOnlyGiven {
		notes = append(notes, "No read-only tool list was given, so every tool was treated as callable early: the projection is an upper bound. Pass --read-only.")
	}
	if r.Calls == 0 {
		return "No tool calls found.", notes
	}
	if r.Timed == 0 {
		notes = append(notes, "These traces carry no timing, so only predictability is reported. Traces with timestamps also give the time split and projected saving.")
		switch {
		case r.Coverage >= 0.25:
			return fmt.Sprintf("Predictable: %.0f%% of back-to-back calls would have been ready early. Add timing to size the saving.", 100*r.Coverage), notes
		default:
			return fmt.Sprintf("Low predictability so far (%.0f%% of back-to-back calls). More history may help; see first vs second half.", 100*r.Coverage), notes
		}
	}
	switch {
	case r.ToolShare < 0.10:
		return fmt.Sprintf("Model-bound: tools take only %.0f%% of agent time, so Fetchahead can save little here (projected %.0f%%).", 100*r.ToolShare, 100*r.ProjectedPct), notes
	case r.Coverage < 0.05:
		return fmt.Sprintf("Hard to predict: tools take %.0f%% of agent time, but the exact next call was ready early for only %.0f%% of back-to-back calls, so Fetchahead would save little.", 100*r.ToolShare, 100*r.Coverage), notes
	case r.ToolShare >= 0.30 && r.ProjectedPct >= 0.05:
		return fmt.Sprintf("Tool-heavy: %.0f%% of agent time is spent waiting for tools; Fetchahead projects a %.0f%% cut. Worth a Shadow trial.", 100*r.ToolShare, 100*r.ProjectedPct), notes
	default:
		return fmt.Sprintf("Mixed: tools take %.0f%% of agent time; projected cut %.1f%%. A Shadow trial will show whether it holds on live traffic.", 100*r.ToolShare, 100*r.ProjectedPct), notes
	}
}

// activeSeconds is the conversation's span without idle stretches: the sum
// of the gaps between consecutive events, leaving out any gap over idleCap.
func activeSeconds(c trace.Conversation, idleCap time.Duration) float64 {
	ts := []time.Time{c.Start, c.End}
	for _, call := range c.Calls {
		if !call.Start.IsZero() {
			ts = append(ts, call.Start)
		}
		if !call.End.IsZero() {
			ts = append(ts, call.End)
		}
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
	var total time.Duration
	for i := 1; i < len(ts); i++ {
		if d := ts[i].Sub(ts[i-1]); d <= idleCap {
			total += d
		}
	}
	return total.Seconds()
}

// unionSeconds returns the time during which at least one call was running.
func unionSeconds(calls []trace.Call, idleCap time.Duration) float64 {
	type iv struct{ s, e time.Time }
	var ivs []iv
	for _, c := range calls {
		if l := c.Latency(); l > 0 && l <= idleCap {
			ivs = append(ivs, iv{c.Start, c.End})
		}
	}
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].s.Before(ivs[j].s) })
	var total time.Duration
	var cur *iv
	for i := range ivs {
		x := ivs[i]
		if cur == nil || x.s.After(cur.e) {
			if cur != nil {
				total += cur.e.Sub(cur.s)
			}
			c := x
			cur = &c
		} else if x.e.After(cur.e) {
			cur.e = x.e
		}
	}
	if cur != nil {
		total += cur.e.Sub(cur.s)
	}
	return total.Seconds()
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return quantile(s, 0.5)
}

func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	return sorted[i]
}

// Text renders the report for a terminal.
func (r *Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fetchahead analysis (%s)\n", strings.Join(r.Formats, ", "))
	fmt.Fprintf(&b, "  %d conversations, %d tool calls, %d back to back\n\n", r.Conversations, r.Calls, r.B2BCalls)
	fmt.Fprintf(&b, "Verdict: %s\n\n", r.Verdict)
	if r.Timed > 0 {
		fmt.Fprintf(&b, "Where the time goes (%d timed conversations)\n", r.Timed)
		fmt.Fprintf(&b, "  total agent time       %s\n", secs(r.TotalSec))
		fmt.Fprintf(&b, "  waiting for tools      %s (%.0f%%)\n", secs(r.ToolSec), 100*r.ToolShare)
		fmt.Fprintf(&b, "  median model gap       %s before a back-to-back call\n", secs(r.MedianGapSec))
		fmt.Fprintf(&b, "  projected saving       %s (%.1f%% of agent time, %.0f%% of tool wait)\n\n", secs(r.ProjectedSec), 100*r.ProjectedPct, 100*r.ProjectedTool)
	}
	fmt.Fprintf(&b, "Predictability (learning as it goes, threshold %.2f)\n", r.Threshold)
	fmt.Fprintf(&b, "  exact next call in 1 guess   %.1f%%   in 3 guesses %.1f%%\n", 100*r.Hit1, 100*r.Hit3)
	fmt.Fprintf(&b, "  ready early (would launch)   %.1f%% of back-to-back calls, precision %.0f%%\n", 100*r.Coverage, 100*r.Precision)
	fmt.Fprintf(&b, "  extra calls                  %.2f per real call\n", r.ExtraCalls)
	fmt.Fprintf(&b, "  first half vs second half    %.1f%% -> %.1f%%\n\n", 100*r.FirstHalf, 100*r.SecondHalf)
	fmt.Fprintf(&b, "  %-32s %6s %9s %9s %9s %8s\n", "tool", "calls", "total", "median", "p95", "early")
	for i, t := range r.Tools {
		if i >= 20 {
			fmt.Fprintf(&b, "  ... %d more tools\n", len(r.Tools)-20)
			break
		}
		ro := ""
		if t.ReadOnly {
			ro = " (read-only)"
		}
		fmt.Fprintf(&b, "  %-32s %6d %9s %9s %9s %7.0f%%\n", trunc(t.Tool+ro, 32), t.Calls, secsOr(t.TotalSec), secsOr(t.MedianSec), secsOr(t.P95Sec), 100*t.HitRate)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "\nNote: %s\n", n)
	}
	return b.String()
}

// JSON renders the report as indented JSON.
func (r *Report) JSON() []byte {
	b, _ := json.MarshalIndent(r, "", "  ")
	return append(b, '\n')
}

func secs(s float64) string {
	return (time.Duration(s * float64(time.Second))).Round(10 * time.Millisecond).String()
}

func secsOr(s float64) string {
	if s == 0 {
		return "-"
	}
	return secs(s)
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
