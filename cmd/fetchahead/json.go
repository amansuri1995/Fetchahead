package main

import (
	"encoding/json"
	"time"

	"github.com/amansuri1995/fetchahead/internal/bench"
)

// jsonIndent writes a benchmark report with durations in seconds.
func jsonIndent(r *bench.Report) ([]byte, error) {
	totals := func(t bench.Totals) map[string]any {
		return map[string]any{
			"runs": t.Runs, "calls": t.Calls,
			"agent_seconds":      t.AgentTime.Seconds(),
			"tool_wait_seconds":  t.ToolWait.Seconds(),
			"median_run_seconds": bench.Percentile(t.RunTimes, 50).Seconds(),
			"p90_run_seconds":    bench.Percentile(t.RunTimes, 90).Seconds(),
			"wrong_answers":      t.WrongAnswers, "answered_early": t.EarlyAnswers, "errors": t.Errors,
		}
	}
	o := r.Options
	out := map[string]any{
		"domain": o.Domain, "train_runs": r.TrainRuns, "test_runs": r.TestRuns, "skipped_runs": r.Skipped,
		"assumptions": map[string]any{
			"tool_latency_median_seconds": o.ToolLatency.Median.Seconds(), "tool_latency_sigma": o.ToolLatency.Sigma,
			"think_median_seconds": o.Think.Median.Seconds(), "think_sigma": o.Think.Sigma,
			"user_turn_seconds": o.UserTurn.Seconds(), "time_scale": o.TimeScale,
			"threshold": o.Policy.Threshold, "budget": o.Policy.Budget, "max_per_step": o.Policy.MaxPerStep,
		},
		"direct": totals(r.Direct), "fetchahead": totals(r.Fetchahead),
		"agent_time_saving":      bench.Saving(r.Fetchahead.AgentTime, r.Direct.AgentTime),
		"tool_wait_saving":       bench.Saving(r.Fetchahead.ToolWait, r.Direct.ToolWait),
		"server_calls_direct":    r.DirectReal,
		"server_calls_with":      r.MockReal + r.MockEarly,
		"proxy_counters":         r.ProxyStats,
		"approved_tools":         r.ApprovedTool,
		"benchmark_wall_seconds": r.Elapsed.Round(time.Millisecond).Seconds(),
	}
	b, err := json.MarshalIndent(out, "", "  ")
	return append(b, '\n'), err
}
