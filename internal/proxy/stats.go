package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/policy"
)

// Stats are the proxy's counters.
type Stats struct {
	ToolCalls         atomic.Int64
	Forwarded         atomic.Int64
	Served            atomic.Int64
	Joined            atomic.Int64
	SavedMicros       atomic.Int64
	EarlyLaunched     atomic.Int64
	FollowLaunched    atomic.Int64
	EarlyOK           atomic.Int64
	EarlyFailed       atomic.Int64
	EarlyWasted       atomic.Int64
	ShadowPredicted   atomic.Int64
	ShadowHits        atomic.Int64
	ShadowWasted      atomic.Int64
	ShadowSavedMicros atomic.Int64
	WriteBarriers     atomic.Int64
	Throttled         atomic.Int64
	NoConversation    atomic.Int64
	UpstreamErrors    atomic.Int64
	FailOpen          atomic.Int64
	Verified          atomic.Int64
	Mismatches        atomic.Int64
}

// Snapshot returns the counters by name.
func (s *Stats) Snapshot() map[string]float64 {
	return map[string]float64{
		"tool_calls":            float64(s.ToolCalls.Load()),
		"forwarded":             float64(s.Forwarded.Load()),
		"served_early":          float64(s.Served.Load()),
		"joined_in_flight":      float64(s.Joined.Load()),
		"saved_seconds":         float64(s.SavedMicros.Load()) / 1e6,
		"early_launched":        float64(s.EarlyLaunched.Load()),
		"follow_launched":       float64(s.FollowLaunched.Load()),
		"early_ok":              float64(s.EarlyOK.Load()),
		"early_failed":          float64(s.EarlyFailed.Load()),
		"early_wasted":          float64(s.EarlyWasted.Load()),
		"shadow_predicted":      float64(s.ShadowPredicted.Load()),
		"shadow_hits":           float64(s.ShadowHits.Load()),
		"shadow_wasted":         float64(s.ShadowWasted.Load()),
		"shadow_saved_seconds":  float64(s.ShadowSavedMicros.Load()) / 1e6,
		"write_barriers":        float64(s.WriteBarriers.Load()),
		"throttled":             float64(s.Throttled.Load()),
		"no_conversation":       float64(s.NoConversation.Load()),
		"upstream_errors":       float64(s.UpstreamErrors.Load()),
		"fail_open":             float64(s.FailOpen.Load()),
		"verified":              float64(s.Verified.Load()),
		"verification_mismatch": float64(s.Mismatches.Load()),
	}
}

// Stats returns a pointer to the live counters.
func (s *Server) Stats() *Stats { return &s.stats }

// AdminHandler serves health, stats, Prometheus metrics and the off switch.
// Bind it to a private address.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(map[string]any{
			"mode":           s.Mode(),
			"uptime_seconds": int(time.Since(s.start).Seconds()),
			"upstream":       s.cfg.Upstream.Redacted(),
			"approved_tools": s.ApprovedTools(),
			"conversations":  s.Conversations(),
			"counters":       s.stats.Snapshot(),
		})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		snap := s.stats.Snapshot()
		names := make([]string, 0, len(snap))
		for k := range snap {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(w, "fetchahead_%s %g\n", k, snap[k])
		}
		fmt.Fprintf(w, "fetchahead_conversations %d\n", s.Conversations())
		on := 0
		if s.Mode() == policy.ModeAccelerate {
			on = 1
		}
		fmt.Fprintf(w, "fetchahead_accelerate_on %d\n", on)
	})
	mux.HandleFunc("POST /off", func(w http.ResponseWriter, _ *http.Request) {
		s.SetMode(policy.ModeOff)
		io.WriteString(w, "off\n")
	})
	mux.HandleFunc("POST /on", func(w http.ResponseWriter, _ *http.Request) {
		s.SetMode(s.pol.Mode)
		fmt.Fprintf(w, "%s\n", s.pol.Mode)
	})
	return mux
}

// event is one ledger line. Argument values are never written: only the
// tool name and a short keyed hash of the call.
type event struct {
	Time      string  `json:"ts"`
	Event     string  `json:"event"`
	Conv      string  `json:"conv,omitempty"`
	Tool      string  `json:"tool,omitempty"`
	Key       string  `json:"key,omitempty"`
	Outcome   string  `json:"outcome,omitempty"`
	LatencyMS float64 `json:"latency_ms,omitempty"`
	SavedMS   float64 `json:"saved_ms,omitempty"`
	P         float64 `json:"p,omitempty"`
	Mode      string  `json:"mode,omitempty"`
	// Kind is "follow" for calls made or served by list following.
	Kind string `json:"kind,omitempty"`
}

type ledger struct {
	mu sync.Mutex
	w  io.Writer
}

func newLedger(w io.Writer) *ledger { return &ledger{w: w} }

func (l *ledger) write(e event) {
	if l == nil || l.w == nil {
		return
	}
	e.Time = time.Now().UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	b = append(b, '\n')
	l.mu.Lock()
	l.w.Write(b)
	l.mu.Unlock()
}
