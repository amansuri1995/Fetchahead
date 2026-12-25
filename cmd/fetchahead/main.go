// Command fetchahead makes AI agents faster by calling their next read-only
// tool before they ask for it.
//
//	fetchahead analyze  traces...          where does agent time go, how much could be saved
//	fetchahead proxy    --upstream URL     MCP proxy in shadow or accelerate mode
//	fetchahead report   ledger.jsonl       summarise what the proxy did
//	fetchahead bench    replay|predict     free benchmark on public tau-bench runs
//	fetchahead version
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/analyze"
	"github.com/amansuri1995/Fetchahead/internal/bench"
	"github.com/amansuri1995/Fetchahead/internal/policy"
	"github.com/amansuri1995/Fetchahead/internal/predict"
	"github.com/amansuri1995/Fetchahead/internal/proxy"
	"github.com/amansuri1995/Fetchahead/internal/trace"
)

// Set by the release build.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

const usage = `Fetchahead calls an AI agent's next read-only tool before the agent asks,
so the answer is ready when it does.

Usage:
  fetchahead analyze [flags] TRACE...    report where agent time goes and what could be saved
  fetchahead proxy --upstream URL [flags] run the MCP proxy (shadow or accelerate mode)
  fetchahead report LEDGER               summarise a proxy ledger
  fetchahead bench replay --data DIR     replay public tau-bench runs, direct vs Fetchahead
  fetchahead bench predict --data DIR    measure prediction accuracy on tau-bench runs
  fetchahead version

Run "fetchahead COMMAND -h" for the flags of a command.
Docs: https://github.com/amansuri1995/Fetchahead
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "analyze":
		err = cmdAnalyze(os.Args[2:])
	case "proxy":
		err = cmdProxy(os.Args[2:])
	case "report":
		err = cmdReport(os.Args[2:])
	case "bench":
		err = cmdBench(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("fetchahead %s (commit %s, built %s, %s/%s)\n", version, commit, date, runtime.GOOS, runtime.GOARCH)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "fetchahead: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "fetchahead: %v\n", err)
		os.Exit(1)
	}
}

// parseInterspersed parses flags that may appear before, between or after
// positional arguments, and returns the positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func splitList(s string) map[string]bool {
	m := map[string]bool{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			m[x] = true
		}
	}
	return m
}

// ------------------------------------------------------------------ analyze

func cmdAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	format := fs.String("format", "", "trace format: tau-bench, claude-code or jsonl (default: detect)")
	readOnly := fs.String("read-only", "", "comma-separated tools that are read-only (default: built-in list for tau-bench and Claude Code)")
	threshold := fs.Float64("threshold", 0.3, "minimum predicted probability for an early call")
	jsonOut := fs.String("json", "", "also write the report as JSON to this file")
	htmlOut := fs.String("html", "", "also write the report as an HTML page to this file")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fetchahead analyze [flags] TRACE...\n\nTRACE is a file or folder of traces. Claude Code sessions live in ~/.claude/projects.\n\n")
		fs.PrintDefaults()
	}
	paths, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		fs.Usage()
		return errors.New("no traces given")
	}
	files, err := trace.Expand(paths)
	if err != nil {
		return err
	}
	var convs []trace.Conversation
	for _, f := range files {
		cs, err := trace.ReadFile(f, *format)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skipping %s: %v\n", f, err)
			continue
		}
		convs = append(convs, cs...)
	}
	if len(convs) == 0 {
		return trace.ErrNoCalls
	}
	opts := analyze.Options{Threshold: *threshold}
	if *readOnly != "" {
		ro := splitList(*readOnly)
		opts.ReadOnly = func(t string) bool { return ro[t] }
	} else {
		opts.ReadOnly = builtinReadOnly(convs)
	}
	rep := analyze.Run(convs, opts)
	fmt.Print(rep.Text())
	if *jsonOut != "" {
		if err := os.WriteFile(*jsonOut, rep.JSON(), 0o644); err != nil {
			return err
		}
	}
	if *htmlOut != "" {
		if err := os.WriteFile(*htmlOut, rep.HTML(), 0o644); err != nil {
			return err
		}
		fmt.Printf("\nHTML report written to %s\n", *htmlOut)
	}
	return nil
}

// builtinReadOnly returns the known read-only tools for the formats found,
// or nil when the traces are in a format without a built-in list.
func builtinReadOnly(convs []trace.Conversation) func(string) bool {
	known := map[string]bool{}
	for _, c := range convs {
		switch c.Format {
		case trace.FormatTauBench:
			for t := range trace.TauReadOnly[c.Domain] {
				known[t] = true
			}
		case trace.FormatClaudeCode:
			for t := range trace.ClaudeCodeReadOnly {
				known[t] = true
			}
		default:
			return nil
		}
	}
	return func(t string) bool { return known[t] }
}

// ------------------------------------------------------------------ proxy

func cmdProxy(args []string) error {
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	upstream := fs.String("upstream", "", "MCP server base URL, e.g. http://localhost:8000 (required)")
	listen := fs.String("listen", "127.0.0.1:7070", "address agents connect to")
	admin := fs.String("admin", "127.0.0.1:7071", "private address for /healthz, /stats, /metrics, /off and /on (empty to disable)")
	policyFile := fs.String("policy", "", "JSON policy file (see docs/POLICY.md)")
	mode := fs.String("mode", "", "shadow, accelerate or off (overrides the policy file; default shadow)")
	tools := fs.String("tools", "", "comma-separated read-only tools approved for early calls")
	threshold := fs.Float64("threshold", -1, "minimum predicted probability for an early call (default 0.3)")
	budget := fs.Float64("budget", -1, "net extra calls allowed per real call (default 0.2)")
	follow := fs.Int("follow-lists", -1, "keep this many items of a learned result list requested ahead, such as the top search results (0 = off, the default)")
	ttl := fs.Duration("ttl", 0, "how long an early result stays valid (default 30s)")
	trust := fs.Bool("trust-annotations", false, "also approve tools the server marks readOnlyHint=true")
	verify := fs.Float64("verify-rate", -1, "share of served results re-checked against a fresh call (0 to 1)")
	ledgerPath := fs.String("ledger", "", "append one JSON line per call to this file (no argument values)")
	quiet := fs.Bool("quiet", false, "log warnings and errors only")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fetchahead proxy --upstream URL [flags]\n\nPoint your agent at http://LISTEN with the same path it used for the server.\nSet FETCHAHEAD_SECRET (16+ characters) to keep ledger keys stable across restarts.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *upstream == "" {
		fs.Usage()
		return errors.New("--upstream is required")
	}
	up, err := url.Parse(*upstream)
	if err != nil || up.Scheme == "" || up.Host == "" {
		return fmt.Errorf("bad --upstream %q", *upstream)
	}
	pol := policy.Default()
	if *policyFile != "" {
		if pol, err = policy.Load(*policyFile); err != nil {
			return err
		}
	}
	if *mode != "" {
		pol.Mode = policy.Mode(*mode)
	}
	if *tools != "" {
		pol.AddTools(*tools)
	}
	if *threshold >= 0 {
		pol.Threshold = *threshold
	}
	if *budget >= 0 {
		pol.Budget = *budget
	}
	if *follow >= 0 {
		pol.FollowLists = *follow
	}
	if *ttl > 0 {
		pol.TTL = policy.Duration(*ttl)
	}
	if *trust {
		pol.TrustAnnotations = true
	}
	if *verify >= 0 {
		pol.VerifyRate = *verify
	}
	if err := pol.Validate(); err != nil {
		return err
	}
	level := slog.LevelInfo
	if *quiet {
		level = slog.LevelWarn
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	secret := []byte(os.Getenv("FETCHAHEAD_SECRET"))
	if len(secret) == 0 {
		secret = make([]byte, 32)
		rand.Read(secret)
		log.Info("no FETCHAHEAD_SECRET set; using a random key for this run")
	}
	var ledger io.Writer
	if *ledgerPath != "" {
		f, err := os.OpenFile(*ledgerPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		ledger = f
	}
	px, err := proxy.New(proxy.Config{Upstream: up, Policy: pol, Secret: secret, Ledger: ledger, Logger: log})
	if err != nil {
		return err
	}
	defer px.Close()
	if pol.Mode == policy.ModeAccelerate && len(pol.Tools) == 0 && !pol.TrustAnnotations {
		log.Warn("accelerate mode with no approved tools: nothing will be called early (use --tools)")
	}
	srv := &http.Server{Addr: *listen, Handler: px, ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	var adminSrv *http.Server
	if *admin != "" {
		adminSrv = &http.Server{Addr: *admin, Handler: px.AdminHandler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { errc <- adminSrv.ListenAndServe() }()
	}
	log.Info("fetchahead proxy started", "version", version, "listen", *listen, "upstream", up.Redacted(),
		"mode", pol.Mode, "approved_tools", strings.Join(pol.ToolNames(), ","), "admin", *admin)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case s := <-sig:
		log.Info("shutting down", "signal", s.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	if adminSrv != nil {
		adminSrv.Shutdown(ctx)
	}
	return nil
}

// ------------------------------------------------------------------ report

func cmdReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: fetchahead report LEDGER.jsonl")
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close()
	rep, err := analyze.ReadLedger(f)
	if err != nil {
		return err
	}
	fmt.Print(rep.Text())
	return nil
}

// ------------------------------------------------------------------ bench

func cmdBench(args []string) error {
	if len(args) == 0 || (args[0] != "replay" && args[0] != "predict") {
		return errors.New("usage: fetchahead bench replay|predict --data DIR (see -h)")
	}
	sub := args[0]
	fs := flag.NewFlagSet("bench "+sub, flag.ContinueOnError)
	data := fs.String("data", "", "tau-bench historical_trajectories folder (required)")
	domain := fs.String("domain", "retail", "retail or airline")
	split := fs.String("split", "", "train/test split file (default: research/tau_split.json if present)")
	toolLat := fs.Duration("tool-latency", 500*time.Millisecond, "median latency of one tool call")
	think := fs.Duration("think", 1500*time.Millisecond, "median model time before each tool call")
	userTurn := fs.Duration("user-turn", 4*time.Second, "time a user takes to reply (not counted as agent time)")
	scale := fs.Float64("scale", 0.1, "run this much faster than real time (results are reported in real time)")
	conc := fs.Int("concurrency", 64, "conversations replayed at once")
	threshold := fs.Float64("threshold", 0.3, "minimum predicted probability for an early call")
	budget := fs.Float64("budget", 0.2, "net extra calls allowed per real call")
	maxRuns := fs.Int("max-runs", 0, "limit the number of test runs (0 = all)")
	jsonOut := fs.String("json", "", "write the report as JSON to this file")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fetchahead bench %s --data DIR [flags]\n\nGet the data with:\n  git clone --depth 1 --filter=blob:none --sparse https://github.com/sierra-research/tau-bench.git\n  git -C tau-bench sparse-checkout set historical_trajectories\n\n", sub)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *data == "" {
		fs.Usage()
		return errors.New("--data is required")
	}
	if *split == "" {
		if _, err := os.Stat(filepath.Join("research", "tau_split.json")); err == nil {
			*split = filepath.Join("research", "tau_split.json")
		}
	}
	if sub == "predict" {
		return benchPredict(*data, *split, *threshold)
	}
	pol := policy.Default()
	pol.Threshold, pol.Budget = *threshold, *budget
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	rep, err := bench.Run(ctx, bench.Options{
		DataDir: *data, SplitFile: *split, Domain: *domain,
		ToolLatency: bench.Latency{Median: *toolLat, Sigma: 0.5},
		Think:       bench.Latency{Median: *think, Sigma: 0.5},
		UserTurn:    *userTurn, TimeScale: *scale, Concurrency: *conc, Policy: pol, MaxRuns: *maxRuns,
		Progress: os.Stderr,
	})
	if err != nil {
		return err
	}
	fmt.Print(rep.Text())
	if *jsonOut != "" {
		b, err := jsonIndent(rep)
		if err != nil {
			return err
		}
		return os.WriteFile(*jsonOut, b, 0o644)
	}
	return nil
}

func benchPredict(dir, split string, threshold float64) error {
	for _, domain := range []string{"retail", "airline"} {
		convs, err := bench.LoadTau(dir, domain)
		if err != nil {
			return err
		}
		train, test, err := bench.Split(convs, domain, split)
		if err != nil {
			return err
		}
		m := predict.NewModel()
		for _, c := range train {
			m.ObserveRun(evalRun(c).Calls)
		}
		var runs []predict.EvalRun
		for _, c := range test {
			runs = append(runs, evalRun(c))
		}
		ro := trace.TauReadOnly[domain]
		rows := predict.Evaluate(m, runs, 3, func(t string) bool { return ro[t] })
		s := predict.Summarize(rows)
		_, ece := predict.Calibration(rows)
		fmt.Printf("%s: %d train runs, %d test runs\n", domain, len(train), len(test))
		fmt.Printf("  back-to-back calls %d: exact hit@1 %.1f%%  hit@3 %.1f%%  tool name@1 %.1f%%\n", s.B2BN, 100*s.B2BHit1, 100*s.B2BHit3, 100*s.B2BName1)
		fmt.Printf("  all calls %d:          exact hit@1 %.1f%%  hit@3 %.1f%%\n", s.N, 100*s.Hit1, 100*s.Hit3)
		fmt.Printf("  calibration error (ECE) %.3f\n", ece)
		for _, t := range predict.Thresholds(rows, []float64{0.1, 0.2, threshold, 0.5}) {
			fmt.Printf("  threshold %.2f: ready early %.1f%%, precision %.0f%%, launched %.2f and wasted %.2f per call\n",
				t.Tau, 100*t.Coverage, 100*t.Precision, t.LaunchedPerStep, t.WastedPerStep)
		}
	}
	return nil
}

func evalRun(c trace.Conversation) predict.EvalRun {
	var r predict.EvalRun
	for _, call := range c.Calls {
		r.Calls = append(r.Calls, predict.NewCall(call.Tool, call.Args, call.Result))
		r.B2B = append(r.B2B, call.B2B)
	}
	return r
}
