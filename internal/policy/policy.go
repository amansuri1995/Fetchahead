// Package policy decides which tools Fetchahead may call early and how.
//
// The default is deny: a tool is only ever called early if the operator
// lists it (stating that it is read-only and safe to call ahead of time), or
// if the operator turns on trust_annotations and the MCP server marks the
// tool readOnlyHint=true.
package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Mode is how the proxy behaves.
type Mode string

// Modes.
const (
	// ModeOff passes every request through untouched.
	ModeOff Mode = "off"
	// ModeShadow predicts and records what it would have done, but never
	// makes an extra call and never changes a response.
	ModeShadow Mode = "shadow"
	// ModeAccelerate calls approved tools early and serves exact matches.
	ModeAccelerate Mode = "accelerate"
)

// Duration is a time.Duration that reads "30s" style strings from JSON.
type Duration time.Duration

// UnmarshalJSON accepts a duration string or a number of seconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := time.ParseDuration(s)
		if err != nil {
			return err
		}
		*d = Duration(v)
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return fmt.Errorf("policy: bad duration %s", b)
	}
	*d = Duration(time.Duration(secs * float64(time.Second)))
	return nil
}

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// Tool holds per-tool settings. Listing a tool states that it is read-only;
// unless Early is false, it also approves early calls to it.
type Tool struct {
	// TTL is how long an early result stays valid. Zero uses the default.
	TTL Duration `json:"ttl,omitempty"`
	// Early set to false lists a read-only tool (so calling it does not
	// clear early results) without approving early calls to it.
	Early *bool `json:"early,omitempty"`
}

// Policy is the full configuration of what may be called early.
type Policy struct {
	Mode Mode `json:"mode"`
	// Threshold is the minimum predicted probability for an early call.
	Threshold float64 `json:"threshold"`
	// MaxPerStep caps early calls launched after one tool result.
	MaxPerStep int `json:"max_per_step"`
	// Budget is the allowed net extra calls per real call (0.2 = +20%).
	Budget float64 `json:"budget"`
	// FollowLists, above zero, keeps that many items of a result list
	// requested ahead once Fetchahead has learned that an approved tool
	// takes its one argument from that list, as a fetch takes an id from a
	// search result. These calls skip the budget and stop at this many
	// unrequested items per list. Zero turns it off.
	FollowLists int `json:"follow_lists"`
	// TTL is the default validity of an early result.
	TTL Duration `json:"ttl"`
	// EarlyTimeout bounds one early call.
	EarlyTimeout Duration `json:"early_timeout"`
	// TrustAnnotations allows early calls to tools the server marks
	// readOnlyHint=true even if they are not listed.
	TrustAnnotations bool `json:"trust_annotations"`
	// VerifyRate is the share of served early results that are checked
	// against a fresh real call in the background (0 to 1).
	VerifyRate float64 `json:"verify_rate"`
	// Tools approved for early calls.
	Tools map[string]Tool `json:"tools"`
}

// Default returns the default policy: shadow mode, no tools approved.
func Default() *Policy {
	return &Policy{
		Mode:         ModeShadow,
		Threshold:    0.3,
		MaxPerStep:   2,
		Budget:       0.2,
		TTL:          Duration(30 * time.Second),
		EarlyTimeout: Duration(10 * time.Second),
		Tools:        map[string]Tool{},
	}
}

// Load reads a JSON policy file over the defaults.
func Load(path string) (*Policy, error) {
	p := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(p); err != nil {
		return nil, fmt.Errorf("policy %s: %w", path, err)
	}
	if p.Tools == nil {
		p.Tools = map[string]Tool{}
	}
	return p, p.Validate()
}

// Validate checks that values are in range.
func (p *Policy) Validate() error {
	switch p.Mode {
	case ModeOff, ModeShadow, ModeAccelerate:
	default:
		return fmt.Errorf("policy: mode must be off, shadow or accelerate, not %q", p.Mode)
	}
	if p.Threshold < 0 || p.Threshold > 1 {
		return errors.New("policy: threshold must be between 0 and 1")
	}
	if p.MaxPerStep < 0 || p.MaxPerStep > 10 {
		return errors.New("policy: max_per_step must be between 0 and 10")
	}
	if p.Budget < 0 || p.Budget > 5 {
		return errors.New("policy: budget must be between 0 and 5")
	}
	if p.FollowLists < 0 || p.FollowLists > 10 {
		return errors.New("policy: follow_lists must be between 0 and 10")
	}
	if p.VerifyRate < 0 || p.VerifyRate > 1 {
		return errors.New("policy: verify_rate must be between 0 and 1")
	}
	if p.TTL <= 0 || p.EarlyTimeout <= 0 {
		return errors.New("policy: ttl and early_timeout must be positive")
	}
	return nil
}

// Listed reports whether the operator declared the tool read-only.
func (p *Policy) Listed(tool string) bool {
	_, ok := p.Tools[tool]
	return ok
}

// Approved reports whether the tool may be called early.
func (p *Policy) Approved(tool string) bool {
	t, ok := p.Tools[tool]
	return ok && (t.Early == nil || *t.Early)
}

// TTLFor returns the validity window for a tool's results.
func (p *Policy) TTLFor(tool string) time.Duration {
	if t, ok := p.Tools[tool]; ok && t.TTL > 0 {
		return time.Duration(t.TTL)
	}
	return time.Duration(p.TTL)
}

// AddTools approves a comma-separated list of tools with the default TTL.
func (p *Policy) AddTools(list string) {
	for _, t := range strings.Split(list, ",") {
		if t = strings.TrimSpace(t); t != "" {
			if _, ok := p.Tools[t]; !ok {
				p.Tools[t] = Tool{}
			}
		}
	}
}

// ToolNames returns the approved tools, sorted.
func (p *Policy) ToolNames() []string {
	out := make([]string, 0, len(p.Tools))
	for t := range p.Tools {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
