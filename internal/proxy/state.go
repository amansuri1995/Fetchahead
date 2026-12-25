package proxy

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/amansuri1995/Fetchahead/internal/predict"
)

// entry is a tool result known to the proxy for one exact call: either an
// early call (launched before the agent asked) or a real result kept for a
// repeat of the identical call.
type entry struct {
	done    chan struct{}
	tool    string
	early   bool
	epoch   int
	p       float64
	started time.Time

	// Set before done is closed.
	ok      bool
	result  json.RawMessage
	latency time.Duration
	expires time.Time

	used bool // guarded by conv.mu
}

func (e *entry) finished() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// pendingGuess is a prediction recorded in shadow mode.
type pendingGuess struct {
	key  string
	tool string
	p    float64
	at   time.Time
}

// template is what an early call copies from the agent's latest real call:
// the address, the caller's headers (credentials included, kept in memory
// only while the conversation is active) and the request _meta.
type template struct {
	url    string
	header http.Header
	meta   json.RawMessage
}

// conv is the state of one conversation of one caller.
type conv struct {
	mu       sync.Mutex
	id       string // short hash, for the ledger
	calls    []predict.Call
	epoch    int // bumped by every call that may change data
	entries  map[string]*entry
	pending  []pendingGuess
	tmpl     *template
	lastSeen time.Time
	// learning is closed when the latest result has been learned from.
	// Learning runs after the response has gone back to the agent, and the
	// next call of the conversation waits for it so predictions stay in order.
	learning chan struct{}
}

func newConv(id string, now time.Time) *conv {
	return &conv{id: id, entries: map[string]*entry{}, lastSeen: now}
}

// lookup returns a usable entry for key: from the current epoch, not
// failed, not expired. Must be called with mu held.
func (c *conv) lookup(key string, now time.Time) *entry {
	e := c.entries[key]
	if e == nil {
		return nil
	}
	if e.epoch != c.epoch {
		delete(c.entries, key)
		return nil
	}
	if e.finished() && (!e.ok || now.After(e.expires)) {
		delete(c.entries, key)
		return nil
	}
	return e
}

// barrier records a call that may have changed data: every stored or
// in-flight result of this conversation becomes unusable. It returns how
// many early results are thrown away unused. Must be called with mu held.
func (c *conv) barrier() (wasted int) {
	c.epoch++
	for k, e := range c.entries {
		if e.early && !e.used {
			wasted++
		}
		delete(c.entries, k)
	}
	c.pending = nil
	return wasted
}

// takePending returns the shadow prediction matching key, if any, and
// clears the list. The second value counts predictions that missed.
func (c *conv) takePending(key string) (*pendingGuess, int) {
	var hit *pendingGuess
	missed := 0
	for i := range c.pending {
		if c.pending[i].key == key && hit == nil {
			g := c.pending[i]
			hit = &g
		} else {
			missed++
		}
	}
	c.pending = nil
	return hit, missed
}

// expire drops finished entries past their time limit and returns how many
// early results expired unused. Must be called with mu held.
func (c *conv) expire(now time.Time) (wasted int) {
	for k, e := range c.entries {
		if e.finished() && (!e.ok || now.After(e.expires)) {
			if e.early && e.ok && !e.used {
				wasted++
			}
			delete(c.entries, k)
		}
	}
	return wasted
}
