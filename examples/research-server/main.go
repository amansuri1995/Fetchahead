// Command research-server is a small MCP server with two read-only tools,
// search and fetch, over Wikipedia. It has the search-then-fetch shape that
// ChatGPT deep research and company knowledge expect, so ChatGPT, Claude,
// Cursor and our own test agent can all use it.
//
// It exists to measure Fetchahead on real agents. It is not part of the
// Fetchahead product and is not imported by it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "listen address")
	lang := flag.String("lang", "en", "Wikipedia language code")
	api := flag.String("api", "", "MediaWiki API URL (default https://<lang>.wikipedia.org/w/api.php)")
	results := flag.Int("results", 5, "search results per query, 1 to 10")
	maxChars := flag.Int("max-chars", 40000, "longest article text fetch returns, in characters")
	timeout := flag.Duration("timeout", 10*time.Second, "timeout for each Wikipedia request")
	extra := flag.Duration("extra-latency", 0, "fixed delay added to every tool call, to mimic slower sources")
	rankLog := flag.String("rank-log", "", "write one JSON line per search and fetch (ranks and timings, never queries or ids) to this file")
	flag.Parse()

	if !validLang(*lang) {
		log.Fatalf("invalid -lang %q", *lang)
	}
	if *api == "" {
		*api = fmt.Sprintf("https://%s.wikipedia.org/w/api.php", *lang)
	}
	if *results < 1 || *results > 10 {
		log.Fatal("-results must be between 1 and 10")
	}
	if *maxChars < 1000 {
		log.Fatal("-max-chars must be at least 1000")
	}

	s := newServer(&wiki{
		api:       *api,
		lang:      *lang,
		results:   *results,
		maxChars:  *maxChars,
		hc:        &http.Client{Timeout: *timeout},
		userAgent: "FetchaheadResearchServer/" + version + " (https://github.com/amansuri1995/Fetchahead)",
	})
	s.extraLatency = *extra
	if *rankLog != "" {
		f, err := os.OpenFile(*rankLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		s.track.out = f
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", s)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok\n"))
	})
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()

	log.Printf("research server %s: http://%s/mcp (Wikipedia, %s)", version, *addr, *lang)
	if *extra > 0 {
		log.Printf("adding %s to every tool call (-extra-latency)", *extra)
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// validLang accepts Wikipedia language codes such as en, de, pt-br or simple.
func validLang(s string) bool {
	if len(s) < 2 || len(s) > 12 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && c != '-' {
			return false
		}
	}
	return true
}
