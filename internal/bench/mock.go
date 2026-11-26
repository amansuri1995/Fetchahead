// Package bench measures Fetchahead on recorded agent runs, for free and
// without any model or customer system.
//
// The mock MCP server replays the real tool outputs recorded in tau-bench
// trajectories. It keeps per-run state: every call to a tool that is not
// read-only starts a new "epoch", and a read returns the output recorded for
// that exact call in the current epoch. So a stale result (from before a
// write) is detectable: it differs from what the recording says.
package bench

import (
	"encoding/json"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amansuri1995/fetchahead/internal/canon"
	"github.com/amansuri1995/fetchahead/internal/mcp"
	"github.com/amansuri1995/fetchahead/internal/trace"
)

// Latency draws a deterministic log-normal duration from a key.
type Latency struct {
	Median time.Duration
	Sigma  float64
}

// Draw returns the duration for key: the same key always gets the same
// duration, so an early call and the real call it replaces take equally long.
func (l Latency) Draw(key string) time.Duration {
	if l.Median <= 0 {
		return 0
	}
	h := fnv.New64a()
	h.Write([]byte(key))
	u := (float64(h.Sum64()>>11) + 0.5) / float64(1<<53) // uniform in (0,1)
	z := normInv(u)
	return time.Duration(float64(l.Median) * math.Exp(l.Sigma*z))
}

// normInv is the inverse standard normal CDF (Acklam's approximation).
func normInv(p float64) float64 {
	a := []float64{-3.969683028665376e+01, 2.209460984245205e+02, -2.759285104469687e+02, 1.383577518672690e+02, -3.066479806614716e+01, 2.506628277459239e+00}
	b := []float64{-5.447609879822406e+01, 1.615858368580409e+02, -1.556989798598866e+02, 6.680131188771972e+01, -1.328068155288572e+01}
	c := []float64{-7.784894002430293e-03, -3.223964580411365e-01, -2.400758277161838e+00, -2.549732539343734e+00, 4.374664141464968e+00, 2.938163982698783e+00}
	d := []float64{7.784695709041462e-03, 3.224671290700398e-01, 2.445134137142996e+00, 3.754408661907416e+00}
	const lo, hi = 0.02425, 1 - 0.02425
	switch {
	case p < lo:
		q := math.Sqrt(-2 * math.Log(p))
		return (((((c[0]*q+c[1])*q+c[2])*q+c[3])*q+c[4])*q + c[5]) / ((((d[0]*q+d[1])*q+d[2])*q+d[3])*q + 1)
	case p > hi:
		q := math.Sqrt(-2 * math.Log(1-p))
		return -(((((c[0]*q+c[1])*q+c[2])*q+c[3])*q+c[4])*q + c[5]) / ((((d[0]*q+d[1])*q+d[2])*q+d[3])*q + 1)
	default:
		q := p - 0.5
		r := q * q
		return (((((a[0]*r+a[1])*r+a[2])*r+a[3])*r+a[4])*r + a[5]) * q / (((((b[0]*r+b[1])*r+b[2])*r+b[3])*r+b[4])*r + 1)
	}
}

type output struct {
	text    string
	isError bool
}

// Mock is an MCP server that replays recorded tool outputs.
type Mock struct {
	readOnly map[string]bool
	latency  Latency
	scale    float64

	recs map[string]map[string]output // recording id -> key -> output

	mu     sync.Mutex
	epochs map[string]int    // live run id -> epoch
	recOf  map[string]string // live run id -> recording id

	RealCalls  atomic.Int64
	EarlyCalls atomic.Int64
	Unknown    atomic.Int64
}

func recKey(tool string, args []byte, epoch int) string {
	return tool + "\x00" + string(args) + "\x00" + itoa(epoch)
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// NewMock builds a mock from recorded conversations. Conversations whose
// recording is self-contradictory (the same read in the same epoch gave two
// different outputs) are rejected and returned in skipped.
func NewMock(convs []trace.Conversation, readOnly map[string]bool, lat Latency, scale float64) (*Mock, []string) {
	m := &Mock{readOnly: readOnly, latency: lat, scale: scale,
		recs: map[string]map[string]output{}, epochs: map[string]int{}, recOf: map[string]string{}}
	var skipped []string
	for _, c := range convs {
		rec := map[string]output{}
		epoch, bad := 0, false
		for _, call := range c.Calls {
			args, err := canon.Canonical(call.Args)
			if err != nil {
				bad = true
				break
			}
			k := recKey(call.Tool, args, epoch)
			o := output{text: string(call.Result), isError: call.IsError}
			if old, ok := rec[k]; ok && old != o && readOnly[call.Tool] {
				bad = true
				break
			}
			if _, ok := rec[k]; !ok {
				rec[k] = o
			}
			if !readOnly[call.Tool] {
				epoch++
			}
		}
		if bad {
			skipped = append(skipped, c.ID)
			continue
		}
		m.recs[c.ID] = rec
	}
	return m, skipped
}

// Has reports whether a recording was accepted.
func (m *Mock) Has(id string) bool { _, ok := m.recs[id]; return ok }

// Bind starts a live run named runID that replays recording recID.
func (m *Mock) Bind(runID, recID string) {
	m.mu.Lock()
	m.recOf[runID] = recID
	m.epochs[runID] = 0
	m.mu.Unlock()
}

// ServeHTTP implements the MCP endpoint (Streamable HTTP, JSON responses).
func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, err := mcp.ParseRequest(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.IsNotification() {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "fetchahead-bench-mock", "version": "1"}}
	case "tools/call":
		result = m.toolCall(r, req)
	default:
		result = map[string]any{}
	}
	rb, _ := json.Marshal(result)
	w.Header().Set("Content-Type", "application/json")
	w.Write(mcp.EncodeResponse(req.ID, rb))
}

func (m *Mock) toolCall(r *http.Request, req *mcp.Request) any {
	tc, err := req.ToolCall()
	if err != nil {
		return errResult("bad call")
	}
	args, err := canon.Canonical(tc.Arguments)
	if err != nil {
		return errResult("bad arguments")
	}
	run := r.Header.Get("Fetchahead-Conversation")
	early := r.Header.Get("Fetchahead-Early") != ""
	if early {
		m.EarlyCalls.Add(1)
	} else {
		m.RealCalls.Add(1)
	}
	m.mu.Lock()
	recID, ok := m.recOf[run]
	epoch := m.epochs[run]
	if ok && !m.readOnly[tc.Name] && !early {
		m.epochs[run] = epoch + 1
	}
	m.mu.Unlock()
	// Latency depends on the recording, not the live run, so both passes
	// of a benchmark see the same backend.
	time.Sleep(time.Duration(float64(m.latency.Draw(recID+"|"+tc.Name+"|"+string(args)+"|"+itoa(epoch))) * m.scale))
	if !ok {
		m.Unknown.Add(1)
		return errResult("unknown run")
	}
	o, found := m.recs[recID][recKey(tc.Name, args, epoch)]
	if !found {
		m.Unknown.Add(1)
		return errResult("not in recording")
	}
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": o.text}}, "isError": o.isError}
}

func errResult(msg string) any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": true}
}
