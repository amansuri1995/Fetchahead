// Package proxy is Fetchahead's MCP proxy. It sits between an agent and one
// MCP server (Streamable HTTP transport) and passes every message through,
// except tools/call, which it may answer from an exact early result.
//
// Safety rules enforced here:
//   - Default deny: only approved, read-only tools are ever called early.
//   - Exact match: a result is served only for the identical tool and
//     canonical arguments, in the same conversation, for the same caller.
//   - Freshness: early results expire after the tool's TTL.
//   - Write barrier: any call to a tool not known to be read-only discards
//     every stored and in-flight result of that conversation.
//   - Errors, error results and input-required results are never served.
//   - Budget: net extra calls are capped at a share of real calls.
//   - Back-off: a tool whose early calls fail is paused, with growing delay;
//     429 or 5xx from the server pauses all early calls.
//   - Fail open: any internal problem sends the call to the server untouched.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/canon"
	"github.com/amansuri1995/Fetchahead/internal/mcp"
	"github.com/amansuri1995/Fetchahead/internal/policy"
	"github.com/amansuri1995/Fetchahead/internal/predict"
)

// Header names.
const (
	// HeaderConversation lets an agent name its conversation explicitly.
	HeaderConversation = "Fetchahead-Conversation"
	// HeaderEarly marks calls Fetchahead makes ahead of the agent.
	HeaderEarly = "Fetchahead-Early"
	// HeaderResult on a response says how Fetchahead answered.
	HeaderResult = "Fetchahead-Result"
)

// Config configures a Server.
type Config struct {
	Upstream   *url.URL
	Policy     *policy.Policy
	Secret     []byte
	Ledger     io.Writer
	Logger     *slog.Logger
	Transport  http.RoundTripper
	MaxBody    int64
	ConvIdle   time.Duration
	MaxConvs   int
	MaxHistory int
}

// Server is the proxy. Create it with New.
type Server struct {
	cfg    Config
	pol    *policy.Policy
	mode   atomic.Value // policy.Mode
	hasher *canon.Hasher
	model  *predict.Model
	rp     *httputil.ReverseProxy
	client *http.Client
	log    *slog.Logger
	ledger *ledger
	stats  Stats
	start  time.Time

	mu       sync.Mutex
	convs    map[string]*conv
	readOnly map[string]bool // from tools/list annotations
	disabled map[string]bool // turned off after a mismatch
	backoff  map[string]*backoffState
	pauseAll time.Time
	tokens   float64

	seq       atomic.Uint64
	processed atomic.Int64 // calls fully learned from (for tests and stats)
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

type backoffState struct {
	until time.Time
	delay time.Duration
}

type ctxKey struct{}

// capture receives a forwarded response once its body has been read.
type capture func(status int, header http.Header, body []byte, complete bool)

// New builds a Server.
func New(cfg Config) (*Server, error) {
	if cfg.Upstream == nil || cfg.Upstream.Host == "" {
		return nil, errors.New("proxy: upstream URL required")
	}
	if cfg.Policy == nil {
		cfg.Policy = policy.Default()
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, err
	}
	h, err := canon.NewHasher(cfg.Secret)
	if err != nil {
		return nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Transport == nil {
		cfg.Transport = &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 8 << 20
	}
	if cfg.ConvIdle <= 0 {
		cfg.ConvIdle = 10 * time.Minute
	}
	if cfg.MaxConvs <= 0 {
		cfg.MaxConvs = 50000
	}
	if cfg.MaxHistory <= 0 {
		cfg.MaxHistory = 64
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg: cfg, pol: cfg.Policy, hasher: h, model: predict.NewModel(),
		client:   &http.Client{Transport: cfg.Transport},
		log:      cfg.Logger,
		ledger:   newLedger(cfg.Ledger),
		start:    time.Now(),
		convs:    map[string]*conv{},
		readOnly: map[string]bool{},
		disabled: map[string]bool{},
		backoff:  map[string]*backoffState{},
		tokens:   tokenCap(cfg.Policy),
		ctx:      ctx, cancel: cancel,
	}
	s.mode.Store(cfg.Policy.Mode)
	up := cfg.Upstream
	s.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = up.Scheme
			pr.Out.URL.Host = up.Host
			pr.Out.Host = up.Host
		},
		Transport:     cfg.Transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if c, ok := resp.Request.Context().Value(ctxKey{}).(capture); ok {
				resp.Body = &teeBody{rc: resp.Body, limit: cfg.MaxBody, onDone: func(body []byte, complete bool) {
					c(resp.StatusCode, resp.Header, body, complete)
				}}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.stats.UpstreamErrors.Add(1)
			s.log.Warn("upstream request failed", "err", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	s.wg.Add(1)
	go s.janitor()
	return s, nil
}

// Close stops background work and waits for in-flight early calls.
func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
}

// Mode returns the current mode.
func (s *Server) Mode() policy.Mode { return s.mode.Load().(policy.Mode) }

// SetMode switches mode at run time (the off switch).
func (s *Server) SetMode(m policy.Mode) {
	s.mode.Store(m)
	s.log.Info("mode changed", "mode", m)
}

// Model exposes the predictor (used by tests and warm-up).
func (s *Server) Model() *predict.Model { return s.model }

// ServeHTTP proxies one request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Mode() == policy.ModeOff || r.Method != http.MethodPost {
		s.rp.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, s.cfg.MaxBody+1))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if int64(len(body)) > s.cfg.MaxBody {
		// Too large to inspect: stream it through unchanged.
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		s.rp.ServeHTTP(w, r)
		return
	}
	setBody(r, body)
	req, err := mcp.ParseRequest(body)
	if err != nil {
		s.rp.ServeHTTP(w, r)
		return
	}
	switch req.Method {
	case mcp.MethodToolsCall:
		s.toolCall(w, r, body, req)
	case mcp.MethodToolsList:
		s.forward(w, r, body, func(status int, h http.Header, data []byte, complete bool) {
			s.learnToolsList(status, h, data, complete, req.ID)
		})
	default:
		s.rp.ServeHTTP(w, r)
	}
}

func setBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
}

// forward sends the request upstream, streams the answer back and calls
// done with the captured response.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, body []byte, done capture) {
	setBody(r, body)
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, done))
	s.rp.ServeHTTP(w, r)
}

func (s *Server) learnToolsList(status int, h http.Header, data []byte, complete bool, id json.RawMessage) {
	if status != http.StatusOK || !complete {
		return
	}
	resp, err := mcp.FindResponse(h.Get("Content-Type"), data, id)
	if err != nil || resp.Error != nil {
		return
	}
	tools, err := mcp.ParseToolsList(resp.Result)
	if err != nil {
		return
	}
	s.mu.Lock()
	for _, t := range tools {
		if ro, ok := t.ReadOnlyHint(); ok {
			s.readOnly[t.Name] = ro
		}
	}
	s.mu.Unlock()
}

// knownReadOnly: approved by the operator, or annotated read-only by the
// server when the operator chose to trust annotations. Everything else is
// treated as a possible write.
func (s *Server) knownReadOnly(tool string) bool {
	if s.pol.Listed(tool) {
		return true
	}
	if !s.pol.TrustAnnotations {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnly[tool]
}

// eligible: may be called early and served.
func (s *Server) eligible(tool string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disabled[tool] {
		return false
	}
	if t, ok := s.pol.Tools[tool]; ok {
		return t.Early == nil || *t.Early
	}
	return s.pol.TrustAnnotations && s.readOnly[tool]
}

// conversationID finds the conversation a call belongs to.
func conversationID(r *http.Request, meta json.RawMessage) string {
	if v := r.Header.Get(HeaderConversation); v != "" {
		return "h:" + v
	}
	if t := mcp.TraceID(meta); t != "" {
		return "t:" + t
	}
	if v := r.Header.Get("Mcp-Session-Id"); v != "" {
		return "s:" + v
	}
	return ""
}

func (s *Server) getConv(scope string, now time.Time) *conv {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.convs[scope]
	if c == nil {
		if len(s.convs) >= s.cfg.MaxConvs {
			return nil
		}
		c = newConv(canon.Short(scope), now)
		s.convs[scope] = c
	}
	return c
}

func (s *Server) toolCall(w http.ResponseWriter, r *http.Request, body []byte, req *mcp.Request) {
	arrival := time.Now()
	s.stats.ToolCalls.Add(1)
	tc, err := req.ToolCall()
	if err != nil {
		s.rp.ServeHTTP(w, r)
		return
	}
	args, err := canon.Canonical(tc.Arguments)
	if err != nil {
		s.rp.ServeHTTP(w, r)
		return
	}
	convID := conversationID(r, tc.Meta)
	if convID == "" {
		s.stats.NoConversation.Add(1)
		s.rp.ServeHTTP(w, r)
		return
	}
	scope := s.hasher.Sum([]byte("scope"), []byte(convID),
		[]byte(r.Header.Get("Authorization")), []byte(r.Header.Get("Cookie")))
	cv := s.getConv(scope, arrival)
	if cv == nil {
		s.stats.NoConversation.Add(1)
		s.rp.ServeHTTP(w, r)
		return
	}

	// From here on any panic falls back to forwarding the call untouched.
	wrote := false
	rw := &trackWriter{ResponseWriter: w, wrote: &wrote}
	defer func() {
		if v := recover(); v != nil {
			s.stats.FailOpen.Add(1)
			s.log.Error("internal error, forwarding call untouched", "panic", fmt.Sprint(v))
			if !wrote {
				setBody(r, body)
				s.rp.ServeHTTP(w, r)
			}
		}
	}()

	key := s.hasher.CallKey(scope, tc.Name, args)
	mode := s.Mode()
	readOnly := s.knownReadOnly(tc.Name)
	eligible := s.eligible(tc.Name)
	s.addTokens()

	cv.mu.Lock()
	learning := cv.learning
	cv.mu.Unlock()
	if learning != nil {
		select {
		case <-learning:
		case <-time.After(100 * time.Millisecond):
		}
	}

	cv.mu.Lock()
	cv.lastSeen = arrival
	cv.tmpl = s.newTemplate(r, tc.Meta)
	if !readOnly {
		if wasted := cv.barrier(); wasted > 0 {
			s.stats.EarlyWasted.Add(int64(wasted))
		}
		s.stats.WriteBarriers.Add(1)
	}
	shadow, missed := cv.takePending(key, arrival, s.pol.TTLFor)
	var hit *entry
	if mode == policy.ModeAccelerate && eligible {
		hit = cv.lookup(key, arrival)
	}
	cv.mu.Unlock()
	if missed > 0 {
		s.stats.ShadowWasted.Add(int64(missed))
	}

	if hit != nil {
		if res, saved, joined, ok := s.await(r.Context(), cv, hit, arrival); ok {
			s.serve(rw, req.ID, res)
			if joined {
				s.stats.Joined.Add(1)
			} else {
				s.stats.Served.Add(1)
			}
			s.stats.SavedMicros.Add(saved.Microseconds())
			outcome := "served"
			if joined {
				outcome = "joined"
			}
			s.ledger.write(event{Event: "call", Conv: cv.id, Tool: tc.Name, Key: canon.Short(key),
				Outcome: outcome, SavedMS: ms(saved), LatencyMS: ms(time.Since(arrival)), P: hit.p, Mode: string(mode),
				Kind: kindOf(hit.follow)})
			s.afterResult(cv, scope, tc.Name, args, mcp.ResultPayload(res))
			s.maybeVerify(r, body, req.ID, tc.Name, res)
			return
		}
	}

	start := time.Now()
	s.forward(rw, r, body, func(status int, h http.Header, data []byte, complete bool) {
		lat := time.Since(start)
		s.stats.Forwarded.Add(1)
		if status == http.StatusTooManyRequests || status >= 500 {
			s.pause(30 * time.Second)
		}
		var resp *mcp.Response
		if status == http.StatusOK && complete {
			resp, _ = mcp.FindResponse(h.Get("Content-Type"), data, req.ID)
		}
		ev := event{Event: "call", Conv: cv.id, Tool: tc.Name, Key: canon.Short(key), Outcome: "forwarded",
			LatencyMS: ms(lat), Mode: string(mode)}
		if shadow != nil {
			saved := arrival.Sub(shadow.at)
			if saved > lat {
				saved = lat
			}
			s.stats.ShadowHits.Add(1)
			s.stats.ShadowSavedMicros.Add(saved.Microseconds())
			if !shadow.follow {
				s.refund()
			}
			ev.Outcome, ev.SavedMS, ev.P, ev.Kind = "shadow_hit", ms(saved), shadow.p, kindOf(shadow.follow)
		}
		s.ledger.write(ev)
		var payload []byte
		if resp != nil && resp.Error == nil {
			payload = mcp.ResultPayload(resp.Result)
		}
		if mode == policy.ModeAccelerate && eligible && mcp.Cacheable(resp) {
			s.store(cv, key, tc.Name, resp.Result, lat)
		}
		s.afterResult(cv, scope, tc.Name, args, payload)
	})
}

// await waits for an entry to finish and re-checks that it is still valid.
func (s *Server) await(ctx context.Context, cv *conv, e *entry, arrival time.Time) (json.RawMessage, time.Duration, bool, bool) {
	joined := !e.finished()
	if joined {
		t := time.NewTimer(time.Duration(s.pol.EarlyTimeout))
		defer t.Stop()
		select {
		case <-e.done:
		case <-ctx.Done():
			return nil, 0, false, false
		case <-t.C:
			return nil, 0, false, false
		}
	}
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if !e.ok || e.epoch != cv.epoch || time.Now().After(e.expires) {
		return nil, 0, false, false
	}
	if e.early && !e.used && !e.follow {
		s.refund()
	}
	e.used = true
	saved := e.latency
	if joined {
		saved = arrival.Sub(e.started)
		if saved > e.latency {
			saved = e.latency
		}
	}
	return e.result, saved, joined, true
}

func (s *Server) serve(w http.ResponseWriter, id, result json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(HeaderResult, "early")
	w.WriteHeader(http.StatusOK)
	w.Write(mcp.EncodeResponse(id, result))
}

// store keeps a real result for an identical repeat of the call.
func (s *Server) store(cv *conv, key, tool string, result json.RawMessage, lat time.Duration) {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if _, ok := cv.entries[key]; ok {
		return
	}
	e := &entry{done: make(chan struct{}), tool: tool, epoch: cv.epoch, started: time.Now(),
		ok: true, result: result, latency: lat, expires: time.Now().Add(s.pol.TTLFor(tool))}
	close(e.done)
	cv.entries[key] = e
}

// afterResult learns from a finished call and starts (or, in shadow mode,
// records) the predicted next calls. It runs in the background so the
// agent's connection is free at once.
func (s *Server) afterResult(cv *conv, scope, tool string, args, payload []byte) {
	done := make(chan struct{})
	cv.mu.Lock()
	cv.learning = done
	cv.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(done)
		defer func() {
			if v := recover(); v != nil {
				s.stats.FailOpen.Add(1)
				s.log.Error("internal error while learning", "panic", fmt.Sprint(v))
			}
		}()
		s.learn(cv, scope, tool, args, payload)
	}()
}

func (s *Server) learn(cv *conv, scope, tool string, args, payload []byte) {
	call := predict.NewCall(tool, args, payload)
	cv.mu.Lock()
	prev := append([]predict.Call(nil), cv.calls...)
	cv.calls = append(cv.calls, call)
	if len(cv.calls) > s.cfg.MaxHistory {
		cv.calls = cv.calls[len(cv.calls)-s.cfg.MaxHistory:]
	}
	history := append([]predict.Call(nil), cv.calls...)
	epoch, tmpl := cv.epoch, cv.tmpl
	cv.mu.Unlock()

	s.model.Observe(prev, call)
	defer s.processed.Add(1)
	mode := s.Mode()
	if mode == policy.ModeOff {
		return
	}
	now := time.Now()
	if s.pol.FollowLists > 0 {
		defer s.followLists(cv, scope, tool, history, mode, tmpl, epoch, now)
	}
	if s.pol.MaxPerStep == 0 {
		return
	}
	for _, g := range s.model.Guesses(history, s.pol.MaxPerStep, s.eligible) {
		if g.P < s.pol.Threshold {
			break
		}
		gkey := s.hasher.CallKey(scope, g.Tool, g.Args)
		cv.mu.Lock()
		exists := cv.lookup(gkey, now) != nil
		cv.mu.Unlock()
		if exists || !s.allowLaunch(g.Tool, now) {
			continue
		}
		if mode == policy.ModeShadow {
			cv.mu.Lock()
			cv.pending = append(cv.pending, pendingGuess{key: gkey, tool: g.Tool, p: g.P, at: now})
			cv.mu.Unlock()
			s.stats.ShadowPredicted.Add(1)
			continue
		}
		s.launch(cv, gkey, g, tmpl, epoch, false)
	}
}

// List following: once the model has learned that an approved tool takes
// its one argument from a list in another tool's result (a fetch taking an
// id from a search result), Fetchahead keeps the next FollowLists items of
// the latest such list requested ahead. It runs after the list arrives and
// after each item the agent asks for. These calls skip the budget but obey
// pauses, back-off and every other rule of early calls.
const (
	followMinHits = 3
	followMinPrec = 0.6
	maxPending    = 64
)

func (s *Server) followLists(cv *conv, scope, tool string, history []predict.Call, mode policy.Mode, tmpl *template, epoch int, now time.Time) {
	for _, lf := range s.model.ListFollows(followMinHits, followMinPrec, s.eligible) {
		if tool != lf.SrcTool && tool != lf.Tool {
			continue
		}
		var list []string
		used := map[string]bool{}
		for i := len(history) - 1; i >= 0; i-- {
			c := history[i]
			if c.Tool == lf.Tool {
				if v, ok := c.ArgVals[lf.Arg]; ok {
					used[v] = true
				}
			}
			if list == nil && c.Tool == lf.SrcTool {
				list = c.ResultValues(lf.Pattern)
			}
		}
		ahead := 0
		for _, v := range list {
			if ahead >= s.pol.FollowLists {
				break
			}
			if used[v] {
				continue
			}
			ahead++
			args := canon.Object(map[string]string{lf.Arg: v})
			gkey := s.hasher.CallKey(scope, lf.Tool, args)
			cv.mu.Lock()
			waiting := cv.lookup(gkey, now) != nil || cv.hasPending(gkey)
			full := len(cv.pending) >= maxPending
			cv.mu.Unlock()
			if waiting {
				continue
			}
			if !s.allowFollow(lf.Tool, now) {
				return
			}
			g := predict.Guess{Tool: lf.Tool, Args: args, P: lf.Prec}
			if mode == policy.ModeShadow {
				if full {
					return
				}
				cv.mu.Lock()
				cv.pending = append(cv.pending, pendingGuess{key: gkey, tool: lf.Tool, p: lf.Prec, at: now, follow: true})
				cv.mu.Unlock()
				s.stats.ShadowPredicted.Add(1)
				continue
			}
			s.launch(cv, gkey, g, tmpl, epoch, true)
		}
	}
}

// allowFollow checks pauses and back-off for list following, which has no
// budget of its own beyond FollowLists items per list.
func (s *Server) allowFollow(tool string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.pauseAll) {
		s.stats.Throttled.Add(1)
		return false
	}
	if b := s.backoff[tool]; b != nil && now.Before(b.until) {
		s.stats.Throttled.Add(1)
		return false
	}
	return true
}

func kindOf(follow bool) string {
	if follow {
		return "follow"
	}
	return ""
}

// launch starts one early call in the background. follow marks calls from
// list following, which took no budget token and so give none back.
func (s *Server) launch(cv *conv, key string, g predict.Guess, tmpl *template, epoch int, follow bool) {
	if tmpl == nil {
		if !follow {
			s.refund()
		}
		return
	}
	e := &entry{done: make(chan struct{}), tool: g.Tool, early: true, follow: follow, epoch: epoch, p: g.P, started: time.Now()}
	cv.mu.Lock()
	if cv.epoch != epoch {
		cv.mu.Unlock()
		if !follow {
			s.refund()
		}
		return
	}
	cv.entries[key] = e
	cv.mu.Unlock()
	s.stats.EarlyLaunched.Add(1)
	if follow {
		s.stats.FollowLaunched.Add(1)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, time.Duration(s.pol.EarlyTimeout))
		defer cancel()
		res, transient, err := s.callEarly(ctx, tmpl, g)
		lat := time.Since(e.started)
		cv.mu.Lock()
		valid := err == nil && cv.epoch == e.epoch && cv.entries[key] == e
		if valid {
			e.ok, e.result, e.latency = true, res, lat
			e.expires = time.Now().Add(s.pol.TTLFor(g.Tool))
		} else if cv.entries[key] == e {
			delete(cv.entries, key)
		}
		close(e.done)
		cv.mu.Unlock()
		outcome := "early_ok"
		switch {
		case err == nil && !valid:
			outcome = "early_discarded"
			s.stats.EarlyWasted.Add(1)
		case err != nil:
			outcome = "early_failed"
			s.stats.EarlyFailed.Add(1)
			s.stats.EarlyWasted.Add(1)
		default:
			s.stats.EarlyOK.Add(1)
		}
		s.noteResult(g.Tool, transient)
		s.ledger.write(event{Event: "early", Conv: cv.id, Tool: g.Tool, Outcome: outcome, LatencyMS: ms(lat), P: g.P, Kind: kindOf(follow)})
	}()
}

// callEarly performs one early tools/call. transient reports failures that
// should slow early calls down (network errors, timeouts, 429, 5xx).
func (s *Server) callEarly(ctx context.Context, tmpl *template, g predict.Guess) (json.RawMessage, bool, error) {
	id := fmt.Sprintf(`"fetchahead-%d"`, s.seq.Add(1))
	params := map[string]json.RawMessage{"name": mustJSON(g.Tool), "arguments": g.Args}
	if len(tmpl.meta) > 0 {
		params["_meta"] = tmpl.meta
	}
	pb, _ := json.Marshal(params)
	body, _ := json.Marshal(mcp.Request{JSONRPC: "2.0", ID: json.RawMessage(id), Method: mcp.MethodToolsCall, Params: pb})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tmpl.url, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	for k, vs := range tmpl.header {
		req.Header[k] = append([]string(nil), vs...)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(HeaderEarly, "1")
	if req.Header.Get("Mcp-Method") != "" {
		req.Header.Set("Mcp-Method", mcp.MethodToolsCall)
		req.Header.Set("Mcp-Name", g.Tool)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBody+1))
	if err != nil {
		return nil, true, err
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, true, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || int64(len(data)) > s.cfg.MaxBody {
		return nil, false, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	r, err := mcp.FindResponse(resp.Header.Get("Content-Type"), data, json.RawMessage(id))
	if err != nil {
		return nil, false, err
	}
	if !mcp.Cacheable(r) {
		return nil, false, errors.New("result not cacheable")
	}
	return r.Result, false, nil
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length", "Accept-Encoding"}

func (s *Server) newTemplate(r *http.Request, meta json.RawMessage) *template {
	h := r.Header.Clone()
	for _, k := range hopHeaders {
		h.Del(k)
	}
	u := *s.cfg.Upstream
	u.Path, u.RawPath, u.RawQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery
	return &template{url: u.String(), header: h, meta: stripProgress(meta)}
}

// stripProgress removes progressToken from _meta: progress belongs to the
// agent's own request, not to a call it has not made yet.
func stripProgress(meta json.RawMessage) json.RawMessage {
	if len(meta) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(meta, &m) != nil {
		return nil
	}
	delete(m, "progressToken")
	if len(m) == 0 {
		return nil
	}
	b, _ := json.Marshal(m)
	return b
}

// ------------------------------------------------------------ budget, back-off

func tokenCap(p *policy.Policy) float64 {
	c := float64(2 * p.MaxPerStep)
	if c < 2 {
		c = 2
	}
	return c
}

func (s *Server) addTokens() {
	s.mu.Lock()
	s.tokens += s.pol.Budget
	if c := tokenCap(s.pol); s.tokens > c {
		s.tokens = c
	}
	s.mu.Unlock()
}

func (s *Server) refund() {
	s.mu.Lock()
	s.tokens++
	if c := tokenCap(s.pol); s.tokens > c {
		s.tokens = c
	}
	s.mu.Unlock()
}

// allowLaunch checks pause, back-off and budget, and takes a token.
func (s *Server) allowLaunch(tool string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.pauseAll) {
		s.stats.Throttled.Add(1)
		return false
	}
	if b := s.backoff[tool]; b != nil && now.Before(b.until) {
		s.stats.Throttled.Add(1)
		return false
	}
	if s.tokens < 1 {
		s.stats.Throttled.Add(1)
		return false
	}
	s.tokens--
	return true
}

func (s *Server) noteResult(tool string, transient bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.backoff[tool]
	if !transient {
		if b != nil {
			b.delay = 0
		}
		return
	}
	if b == nil {
		b = &backoffState{}
		s.backoff[tool] = b
	}
	b.delay *= 2
	if b.delay < time.Second {
		b.delay = time.Second
	}
	if b.delay > 5*time.Minute {
		b.delay = 5 * time.Minute
	}
	b.until = time.Now().Add(b.delay)
}

func (s *Server) pause(d time.Duration) {
	s.mu.Lock()
	if t := time.Now().Add(d); t.After(s.pauseAll) {
		s.pauseAll = t
	}
	s.mu.Unlock()
}

// ------------------------------------------------------------ verification

// maybeVerify re-runs a served call for real, in the background, for a
// share of served results, and switches the tool off on any difference.
func (s *Server) maybeVerify(r *http.Request, body []byte, id json.RawMessage, tool string, served json.RawMessage) {
	if s.pol.VerifyRate <= 0 || rand.Float64() >= s.pol.VerifyRate {
		return
	}
	h := r.Header.Clone()
	for _, k := range hopHeaders {
		h.Del(k)
	}
	u := *s.cfg.Upstream
	u.Path, u.RawPath, u.RawQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery
	target := u.String()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, time.Duration(s.pol.EarlyTimeout))
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header = h
		req.Header.Set(HeaderEarly, "verify")
		resp, err := s.client.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBody))
		if err != nil || resp.StatusCode != http.StatusOK {
			return
		}
		real, err := mcp.FindResponse(resp.Header.Get("Content-Type"), data, id)
		if err != nil || real.Error != nil {
			return
		}
		a, err1 := canon.Canonical(real.Result)
		b, err2 := canon.Canonical(served)
		s.stats.Verified.Add(1)
		if err1 != nil || err2 != nil || !bytes.Equal(a, b) {
			s.stats.Mismatches.Add(1)
			s.mu.Lock()
			s.disabled[tool] = true
			s.mu.Unlock()
			s.log.Warn("served result differed from a fresh call; tool switched off", "tool", tool)
			s.ledger.write(event{Event: "mismatch", Tool: tool})
		}
	}()
}

// ------------------------------------------------------------ housekeeping

func (s *Server) janitor() {
	defer s.wg.Done()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-t.C:
			s.sweep(now)
		}
	}
}

func (s *Server) sweep(now time.Time) {
	s.mu.Lock()
	convs := make(map[string]*conv, len(s.convs))
	for k, c := range s.convs {
		convs[k] = c
	}
	s.mu.Unlock()
	var drop []string
	for k, c := range convs {
		c.mu.Lock()
		wasted := c.expire(now)
		if now.Sub(c.lastSeen) > s.cfg.ConvIdle {
			wasted += c.barrier()
			c.tmpl = nil // forget borrowed credentials
			drop = append(drop, k)
		}
		c.mu.Unlock()
		if wasted > 0 {
			s.stats.EarlyWasted.Add(int64(wasted))
		}
	}
	if len(drop) > 0 {
		s.mu.Lock()
		for _, k := range drop {
			delete(s.convs, k)
		}
		s.mu.Unlock()
	}
}

// Conversations returns how many conversations are tracked.
func (s *Server) Conversations() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.convs)
}

// ------------------------------------------------------------ plumbing

type trackWriter struct {
	http.ResponseWriter
	wrote *bool
}

func (t *trackWriter) WriteHeader(code int) {
	*t.wrote = true
	t.ResponseWriter.WriteHeader(code)
}

func (t *trackWriter) Write(b []byte) (int, error) {
	*t.wrote = true
	return t.ResponseWriter.Write(b)
}

func (t *trackWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		*t.wrote = true
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (t *trackWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// teeBody copies a response body as it streams to the client.
// The callback runs on Close, after the proxy has written the whole body
// to the client, so capturing never delays the agent.
type teeBody struct {
	rc     io.ReadCloser
	limit  int64
	buf    bytes.Buffer
	over   bool
	eof    bool
	once   sync.Once
	onDone func(body []byte, complete bool)
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 && !t.over {
		if int64(t.buf.Len()+n) > t.limit {
			t.over = true
		} else {
			t.buf.Write(p[:n])
		}
	}
	if err == io.EOF {
		t.eof = true
	}
	return n, err
}

func (t *teeBody) Close() error {
	err := t.rc.Close()
	t.finish(t.eof)
	return err
}

func (t *teeBody) finish(eof bool) {
	t.once.Do(func() {
		if t.over {
			t.onDone(nil, false)
			return
		}
		t.onDone(t.buf.Bytes(), eof)
	})
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// ApprovedTools lists the tools early calls may target.
func (s *Server) ApprovedTools() []string {
	var out []string
	for _, t := range s.pol.ToolNames() {
		if s.pol.Approved(t) {
			out = append(out, t)
		}
	}
	if s.pol.TrustAnnotations {
		s.mu.Lock()
		for t, ro := range s.readOnly {
			if ro && !s.pol.Listed(t) {
				out = append(out, t+" (annotation)")
			}
		}
		s.mu.Unlock()
	}
	return out
}
