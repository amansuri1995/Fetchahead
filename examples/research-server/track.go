package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// tracker writes the measures that decide Fetchahead's first use case: how
// many fetches follow each search, which result position each fetch opens,
// how long the agent took between a search answer and the next fetch, and
// how long each lookup took. It never writes queries, ids, titles or text.
type tracker struct {
	mu    sync.Mutex
	out   io.Writer
	convs map[string]*convState
	now   func() time.Time
}

type convState struct {
	last    []string        // ids of the latest search, in order
	lastAt  time.Time       // when the latest search answered
	seen    map[string]bool // ids any search returned in this conversation
	touched time.Time
}

const (
	maxConvs  = 10000
	maxSeen   = 5000
	idleAfter = time.Hour
)

func newTracker() *tracker {
	return &tracker{convs: map[string]*convState{}, now: time.Now}
}

type rankEvent struct {
	Time    string `json:"ts"`
	Event   string `json:"event"`
	Conv    string `json:"conv,omitempty"`
	Results int    `json:"results,omitempty"`
	// Rank is the fetched id's 1-based position in the conversation's
	// latest search; 0 means it was not in that search.
	Rank *int `json:"rank,omitempty"`
	// SeenBefore says whether any search in the conversation returned it.
	SeenBefore *bool `json:"seen_before,omitempty"`
	// SinceSearchMS runs from the latest search's answer to this fetch's
	// arrival: the agent's thinking time plus the network.
	SinceSearchMS float64 `json:"since_search_ms,omitempty"`
	BackendMS     float64 `json:"backend_ms"`
	// Early marks a call Fetchahead made ahead of the agent. It carries no
	// rank and does not change what the agent is known to have seen.
	Early bool `json:"early,omitempty"`
}

func (t *tracker) search(conv string, rs []SearchResult, early bool, took time.Duration) {
	if t.out == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	e := rankEvent{Event: "search", Conv: short(conv), Results: len(rs), BackendMS: ms(took), Early: early}
	if conv != "" && !early {
		c := t.get(conv, now)
		c.last = c.last[:0]
		for _, r := range rs {
			c.last = append(c.last, r.ID)
			if len(c.seen) < maxSeen {
				c.seen[r.ID] = true
			}
		}
		c.lastAt = now
	}
	t.write(e, now)
}

func (t *tracker) fetch(conv, id string, early bool, arrived time.Time, took time.Duration) {
	if t.out == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	e := rankEvent{Event: "fetch", Conv: short(conv), BackendMS: ms(took), Early: early}
	if c, ok := t.convs[conv]; ok && conv != "" && !early && !c.lastAt.IsZero() {
		rank := 0
		for i, x := range c.last {
			if x == id {
				rank = i + 1
				break
			}
		}
		seen := c.seen[id]
		e.Rank, e.SeenBefore = &rank, &seen
		if d := arrived.Sub(c.lastAt); d > 0 {
			e.SinceSearchMS = ms(d)
		}
		c.touched = now
	}
	t.write(e, now)
}

func (t *tracker) get(conv string, now time.Time) *convState {
	c, ok := t.convs[conv]
	if !ok {
		if len(t.convs) >= maxConvs {
			t.evict(now)
		}
		c = &convState{seen: map[string]bool{}}
		t.convs[conv] = c
	}
	c.touched = now
	return c
}

func (t *tracker) evict(now time.Time) {
	for k, c := range t.convs {
		if now.Sub(c.touched) > idleAfter {
			delete(t.convs, k)
		}
	}
	for k := range t.convs {
		if len(t.convs) < maxConvs/2 {
			break
		}
		delete(t.convs, k)
	}
}

func (t *tracker) write(e rankEvent, now time.Time) {
	e.Time = now.UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	t.out.Write(append(b, '\n'))
}

// short hashes a conversation key so the log never holds the raw value.
func short(conv string) string {
	if conv == "" {
		return ""
	}
	h := sha256.Sum256([]byte(conv))
	return hex.EncodeToString(h[:6])
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}
