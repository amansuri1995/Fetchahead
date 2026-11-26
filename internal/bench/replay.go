package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amansuri1995/fetchahead/internal/mcp"
	"github.com/amansuri1995/fetchahead/internal/policy"
	"github.com/amansuri1995/fetchahead/internal/predict"
	"github.com/amansuri1995/fetchahead/internal/proxy"
	"github.com/amansuri1995/fetchahead/internal/trace"
)

// Options configure a replay benchmark.
type Options struct {
	DataDir     string  // tau-bench historical_trajectories
	SplitFile   string  // optional research/tau_split.json
	Domain      string  // retail or airline
	ToolLatency Latency // per tool call
	Think       Latency // model time before each tool call
	UserTurn    time.Duration
	TimeScale   float64 // multiply every wait by this to run faster
	Concurrency int
	Policy      *policy.Policy // tools default to the domain's read-only set
	MaxRuns     int            // 0 = all test runs
	Progress    io.Writer
}

// Totals summarise one pass over the test runs. Durations are in real-world
// terms (already divided by the time scale).
type Totals struct {
	Runs, Calls  int
	AgentTime    time.Duration // model thinking + waiting for tools
	ToolWait     time.Duration
	RunTimes     []time.Duration
	WrongAnswers int
	EarlyAnswers int
	Errors       int
}

// Report is the outcome of a benchmark.
type Report struct {
	Options      Options
	TrainRuns    int
	TestRuns     int
	Skipped      int
	Direct       Totals
	Fetchahead   Totals
	ProxyStats   map[string]float64
	MockReal     int64
	MockEarly    int64
	MockUnknown  int64
	DirectReal   int64
	StartedAt    time.Time
	Elapsed      time.Duration
	ApprovedTool []string
}

// LoadTau reads all tau-bench trajectory files of a domain.
func LoadTau(dir, domain string) ([]trace.Conversation, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*-"+domain+".json"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("bench: no *-%s.json files in %s", domain, dir)
	}
	var out []trace.Conversation
	for _, f := range files {
		cs, err := trace.ReadFile(f, trace.FormatTauBench)
		if err != nil {
			return nil, err
		}
		out = append(out, cs...)
	}
	return out, nil
}

// Split divides conversations by task into train and test sets, using the
// research split file when given, otherwise a fixed 70/30 split of task ids.
func Split(convs []trace.Conversation, domain, splitFile string) (train, test []trace.Conversation, err error) {
	inTest := map[string]bool{}
	if splitFile != "" {
		data, err := os.ReadFile(splitFile)
		if err != nil {
			return nil, nil, err
		}
		var s map[string]struct{ Test []json.RawMessage }
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, nil, err
		}
		for _, t := range s[domain].Test {
			inTest[strings.Trim(string(t), `"`)] = true
		}
	} else {
		tasks := map[string]bool{}
		for _, c := range convs {
			tasks[c.Task] = true
		}
		var ids []string
		for t := range tasks {
			ids = append(ids, t)
		}
		sort.Strings(ids)
		for i, t := range ids {
			if i%10 >= 7 {
				inTest[t] = true
			}
		}
	}
	for _, c := range convs {
		if inTest[c.Task] {
			test = append(test, c)
		} else {
			train = append(train, c)
		}
	}
	return train, test, nil
}

// Run executes the benchmark: the same test runs replayed once directly
// against the mock server and once through Fetchahead.
func Run(ctx context.Context, o Options) (*Report, error) {
	if o.TimeScale <= 0 {
		o.TimeScale = 1
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 32
	}
	ro := trace.TauReadOnly[o.Domain]
	if ro == nil {
		return nil, fmt.Errorf("bench: unknown domain %q", o.Domain)
	}
	convs, err := LoadTau(o.DataDir, o.Domain)
	if err != nil {
		return nil, err
	}
	train, test, err := Split(convs, o.Domain, o.SplitFile)
	if err != nil {
		return nil, err
	}
	mock, skipped := NewMock(test, ro, o.ToolLatency, o.TimeScale)
	var runs []trace.Conversation
	for _, c := range test {
		if mock.Has(c.ID) && len(c.Calls) > 0 {
			runs = append(runs, c)
		}
	}
	if o.MaxRuns > 0 && len(runs) > o.MaxRuns {
		runs = runs[:o.MaxRuns]
	}
	rep := &Report{Options: o, TrainRuns: len(train), TestRuns: len(runs), Skipped: len(skipped), StartedAt: time.Now()}

	mockURL, stopMock, err := serve(mock)
	if err != nil {
		return nil, err
	}
	defer stopMock()

	pol := o.Policy
	if pol == nil {
		pol = policy.Default()
	}
	pol.Mode = policy.ModeAccelerate
	if len(pol.Tools) == 0 {
		for t := range ro {
			pol.Tools[t] = policy.Tool{}
		}
	}
	rep.ApprovedTool = pol.ToolNames()
	up, _ := url.Parse(mockURL)
	px, err := proxy.New(proxy.Config{Upstream: up, Policy: pol, Secret: []byte("fetchahead-benchmark-secret")})
	if err != nil {
		return nil, err
	}
	defer px.Close()
	// Warm the predictor on the training runs, as a deployment would have
	// learned from earlier conversations.
	for _, c := range train {
		var calls []predict.Call
		for _, call := range c.Calls {
			calls = append(calls, predict.NewCall(call.Tool, call.Args, call.Result))
		}
		px.Model().ObserveRun(calls)
	}
	pxURL, stopPx, err := serve(px)
	if err != nil {
		return nil, err
	}
	defer stopPx()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1024, MaxIdleConns: 2048}}
	progress(o.Progress, "replaying %d %s runs directly against the mock server\n", len(runs), o.Domain)
	rep.Direct = replayAll(ctx, client, mockURL+"/mcp", "direct", runs, mock, o)
	rep.DirectReal = mock.RealCalls.Swap(0)
	mock.EarlyCalls.Store(0)
	mock.Unknown.Store(0)
	progress(o.Progress, "replaying the same runs through Fetchahead\n")
	rep.Fetchahead = replayAll(ctx, client, pxURL+"/mcp", "fetchahead", runs, mock, o)
	time.Sleep(50 * time.Millisecond) // let the last early calls finish
	rep.MockReal, rep.MockEarly, rep.MockUnknown = mock.RealCalls.Load(), mock.EarlyCalls.Load(), mock.Unknown.Load()
	rep.ProxyStats = px.Stats().Snapshot()
	rep.Elapsed = time.Since(rep.StartedAt)
	return rep, nil
}

func progress(w io.Writer, f string, a ...any) {
	if w != nil {
		fmt.Fprintf(w, f, a...)
	}
}

func serve(h http.Handler) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}, nil
}

type runResult struct {
	agent, tool         time.Duration
	calls, wrong, early int
	errors              int
}

func replayAll(ctx context.Context, client *http.Client, target, pass string, runs []trace.Conversation, mock *Mock, o Options) Totals {
	results := make([]runResult, len(runs))
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < o.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(runs) || ctx.Err() != nil {
					return
				}
				runID := pass + "/" + runs[i].ID
				mock.Bind(runID, runs[i].ID)
				results[i] = replayRun(ctx, client, target, runID, runs[i], o)
			}
		}()
	}
	wg.Wait()
	var t Totals
	for _, r := range results {
		t.Runs++
		t.Calls += r.calls
		t.AgentTime += r.agent
		t.ToolWait += r.tool
		t.WrongAnswers += r.wrong
		t.EarlyAnswers += r.early
		t.Errors += r.errors
		t.RunTimes = append(t.RunTimes, r.agent)
	}
	sort.Slice(t.RunTimes, func(i, j int) bool { return t.RunTimes[i] < t.RunTimes[j] })
	return t
}

// replayRun plays one recorded conversation: before each call the "model"
// thinks for a while; a user turn adds time that is not counted as agent
// time. Every answer is compared with the recording.
func replayRun(ctx context.Context, client *http.Client, target, runID string, c trace.Conversation, o Options) runResult {
	var r runResult
	scale := func(d time.Duration) time.Duration { return time.Duration(float64(d) * o.TimeScale) }
	for i, call := range c.Calls {
		if i > 0 && !call.B2B && o.UserTurn > 0 {
			sleep(ctx, scale(o.UserTurn))
		}
		think := o.Think.Draw(runID[strings.IndexByte(runID, '/')+1:] + fmt.Sprintf("#%d", i))
		sleep(ctx, scale(think))
		start := time.Now()
		text, early, err := callTool(ctx, client, target, runID, i, call)
		wait := time.Since(start)
		r.calls++
		r.agent += think + time.Duration(float64(wait)/o.TimeScale)
		r.tool += time.Duration(float64(wait) / o.TimeScale)
		if err != nil {
			r.errors++
			continue
		}
		if early {
			r.early++
		}
		if text != string(call.Result) {
			r.wrong++
		}
	}
	return r
}

func sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func callTool(ctx context.Context, client *http.Client, target, runID string, i int, call trace.Call) (string, bool, error) {
	id := fmt.Sprintf("%d", i+1)
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": "tools/call",
		"params": map[string]any{"name": call.Tool, "arguments": json.RawMessage(call.Args)}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Fetchahead-Conversation", runID)
	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", false, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	r, err := mcp.FindResponse(resp.Header.Get("Content-Type"), data, json.RawMessage(id))
	if err != nil {
		return "", false, err
	}
	var tr mcp.ToolResult
	if err := json.Unmarshal(r.Result, &tr); err != nil || len(tr.Content) == 0 {
		return "", false, errors.New("empty result")
	}
	return tr.Content[0].Text, resp.Header.Get("Fetchahead-Result") == "early", nil
}

// Percentile returns the p-th percentile of sorted durations.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

// Saving returns 1 - a/b.
func Saving(a, b time.Duration) float64 {
	if b <= 0 {
		return 0
	}
	return 1 - float64(a)/float64(b)
}

// Text renders a human-readable report.
func (r *Report) Text() string {
	var b strings.Builder
	d, f := r.Direct, r.Fetchahead
	o := r.Options
	fmt.Fprintf(&b, "Fetchahead replay benchmark: tau-bench %s\n", o.Domain)
	fmt.Fprintf(&b, "  test runs %d (trained on %d earlier runs; %d skipped as self-contradictory)\n", r.TestRuns, r.TrainRuns, r.Skipped)
	fmt.Fprintf(&b, "  assumptions: tool latency median %v, model think time median %v before each call, time scale %.2f\n",
		o.ToolLatency.Median, o.Think.Median, o.TimeScale)
	fmt.Fprintf(&b, "\n  %-28s %14s %14s %9s\n", "", "direct", "fetchahead", "change")
	row := func(name string, a, c time.Duration) {
		fmt.Fprintf(&b, "  %-28s %14s %14s %8.1f%%\n", name, round(a), round(c), -100*Saving(c, a))
	}
	row("agent time, all runs", d.AgentTime, f.AgentTime)
	row("waiting for tools", d.ToolWait, f.ToolWait)
	row("median run", Percentile(d.RunTimes, 50), Percentile(f.RunTimes, 50))
	row("p90 run", Percentile(d.RunTimes, 90), Percentile(f.RunTimes, 90))
	fmt.Fprintf(&b, "\n  tool calls answered early      %d of %d (%.1f%%)\n", f.EarlyAnswers, f.Calls, 100*ratio(f.EarlyAnswers, f.Calls))
	extra := float64(r.MockReal+r.MockEarly) - float64(r.DirectReal)
	fmt.Fprintf(&b, "  calls reaching the server      %d direct, %d with fetchahead (%+.1f%%)\n",
		r.DirectReal, r.MockReal+r.MockEarly, 100*extra/math.Max(1, float64(r.DirectReal)))
	fmt.Fprintf(&b, "  wrong answers                  %d direct, %d with fetchahead\n", d.WrongAnswers, f.WrongAnswers)
	fmt.Fprintf(&b, "  errors                         %d direct, %d with fetchahead\n", d.Errors, f.Errors)
	return b.String()
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func round(d time.Duration) string {
	if d > time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(10 * time.Millisecond).String()
}
