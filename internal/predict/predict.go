// Package predict guesses an agent's next tool call, including its exact
// arguments, from the calls the agent has already made.
//
// It is a Go port of the research predictor (research/tau_scored.py) and
// uses plain counting, learned per deployment:
//
//   - Next tool: interpolated back-off over the last two tools, then the
//     last tool.
//   - Argument provenance: for each (tool, argument), which field of an
//     earlier result or argument the value usually comes from, how often
//     that field is right when present, and which list position is chosen.
//     Values that recur often are also proposed as constants.
//   - Score of a guess = P(tool) x product of P(value) over its arguments.
//
// The model never sees a value it was not shown by the agent's own calls.
package predict

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/amansuri1995/Fetchahead/internal/canon"
)

const start = "<S>"

// Call is one completed tool call as the predictor sees it.
type Call struct {
	Tool string
	// ArgVals maps each scalar argument to its canonical JSON text.
	// Non-scalar arguments are listed in ArgNames but have no value here.
	ArgVals  map[string]string
	ArgNames []string // sorted, all argument names
	ArgFlat  []PathVal
	ResFlat  []PathVal
}

// NewCall prepares a call for the predictor. args is the JSON object of
// arguments; result is the tool's result payload (JSON or plain text).
func NewCall(tool string, args, result []byte) Call {
	c := Call{Tool: tool, ArgVals: map[string]string{}}
	args = bytes.TrimSpace(args)
	if len(args) > 0 && args[0] == '{' {
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.UseNumber()
		var m map[string]any
		if dec.Decode(&m) == nil {
			for k, v := range m {
				c.ArgNames = append(c.ArgNames, k)
				switch v.(type) {
				case map[string]any, []any:
					continue
				}
				if cv, err := canon.Value(v); err == nil {
					c.ArgVals[k] = string(cv)
				}
			}
			sort.Strings(c.ArgNames)
		}
		c.ArgFlat = Flatten(args)
	}
	c.ResFlat = Flatten(result)
	return c
}

// CanonicalArgs returns the canonical JSON of the call's scalar arguments,
// or nil if the call has a non-scalar argument (such calls are never
// guessed).
func (c Call) CanonicalArgs() []byte {
	if len(c.ArgVals) != len(c.ArgNames) {
		return nil
	}
	return canon.Object(c.ArgVals)
}

type argKey struct{ tool, arg string }
type posKey struct{ tool, arg, src string }

// Model holds the counts. It is safe for concurrent use.
type Model struct {
	mu      sync.Mutex
	t1      map[string]map[string]int
	t2      map[string]map[string]int
	keysets map[string]map[string]int
	hit     map[argKey]map[string]int
	avail   map[argKey]map[string]int
	pos     map[posKey]map[int]int
	consts  map[argKey]map[string]int
}

// NewModel returns an empty model.
func NewModel() *Model {
	return &Model{
		t1:      map[string]map[string]int{},
		t2:      map[string]map[string]int{},
		keysets: map[string]map[string]int{},
		hit:     map[argKey]map[string]int{},
		avail:   map[argKey]map[string]int{},
		pos:     map[posKey]map[int]int{},
		consts:  map[argKey]map[string]int{},
	}
}

func inc[K comparable](m map[K]int, k K) { m[k]++ }

func sub[K1, K2 comparable](m map[K1]map[K2]int, k K1) map[K2]int {
	s, ok := m[k]
	if !ok {
		s = map[K2]int{}
		m[k] = s
	}
	return s
}

func contexts(prev []Call) (l1, l2 string) {
	l1, p2 := start, start
	if n := len(prev); n > 0 {
		l1 = prev[n-1].Tool
		if n > 1 {
			p2 = prev[n-2].Tool
		}
	}
	return l1, p2 + ">" + l1
}

// maxConsts bounds the remembered constant values per argument.
const maxConsts = 2000

// Observe learns from call c, which followed the calls in prev.
func (m *Model) Observe(prev []Call, c Call) {
	srcs := latestSources(prev)
	m.mu.Lock()
	defer m.mu.Unlock()
	l1, l2 := contexts(prev)
	inc(sub(m.t1, l1), c.Tool)
	inc(sub(m.t2, l2), c.Tool)
	inc(sub(m.keysets, c.Tool), strings.Join(c.ArgNames, "\x00"))
	for _, a := range sortedKeys(c.ArgVals) {
		v := c.ArgVals[a]
		k := argKey{c.Tool, a}
		cc := sub(m.consts, k)
		cc[v]++
		if len(cc) > maxConsts {
			for val, n := range cc {
				if n <= 1 {
					delete(cc, val)
				}
			}
		}
		av, hi := sub(m.avail, k), sub(m.hit, k)
		for _, s := range srcs.order {
			av[s]++
			vals := srcs.vals[s]
			for j, x := range vals {
				if x == v {
					hi[s]++
					inc(sub(m.pos, posKey{c.Tool, a, s}), j)
					break
				}
			}
		}
	}
}

// ObserveRun learns from a whole run of calls in order.
func (m *Model) ObserveRun(calls []Call) {
	for i := range calls {
		m.Observe(calls[:i], calls[i])
	}
}

// ToolProb is a tool with its probability of being called next.
type ToolProb struct {
	Tool string
	P    float64
}

// NextTools ranks candidate next tools. If eligible is non-nil, tools it
// rejects are dropped.
func (m *Model) NextTools(prev []Call, eligible func(string) bool) []ToolProb {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextTools(prev, eligible)
}

func (m *Model) nextTools(prev []Call, eligible func(string) bool) []ToolProb {
	l1, l2 := contexts(prev)
	c1, c2 := m.t1[l1], m.t2[l2]
	n1, n2 := total(c1), total(c2)
	lam := 0.0
	if n2 > 0 {
		lam = float64(n2) / float64(n2+5)
	}
	seen := map[string]bool{}
	var out []ToolProb
	add := func(t string) {
		if seen[t] {
			return
		}
		seen[t] = true
		if eligible != nil && !eligible(t) {
			return
		}
		p1, p2 := 0.0, 0.0
		if n1 > 0 {
			p1 = float64(c1[t]) / float64(n1)
		}
		if n2 > 0 {
			p2 = float64(c2[t]) / float64(n2)
		}
		out = append(out, ToolProb{t, lam*p2 + (1-lam)*p1})
	}
	for t := range c1 {
		add(t)
	}
	for t := range c2 {
		add(t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].P != out[j].P {
			return out[i].P > out[j].P
		}
		return out[i].Tool < out[j].Tool
	})
	return out
}

type valProb struct {
	p float64
	v string
}

func (m *Model) argValues(tool, a string, srcs sources) []valProb {
	k := argKey{tool, a}
	type ranked struct {
		prec float64
		src  string
	}
	var rs []ranked
	for s, n := range m.avail[k] {
		h := m.hit[k][s]
		if _, ok := srcs.vals[s]; ok && h > 0 {
			rs = append(rs, ranked{float64(h+1) / float64(n+2), s})
		}
	}
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].prec != rs[j].prec {
			return rs[i].prec > rs[j].prec
		}
		return rs[i].src > rs[j].src
	})
	if len(rs) > 2 {
		rs = rs[:2]
	}
	var order []string
	cands := map[string]float64{}
	put := func(v string, p float64) {
		old, ok := cands[v]
		if !ok {
			order = append(order, v)
		}
		if !ok || p > old {
			cands[v] = p
		}
	}
	for _, r := range rs {
		vals := srcs.vals[r.src]
		if len(vals) > 5 {
			vals = vals[:5]
		}
		pc := m.pos[posKey{tool, a, r.src}]
		tot := total(pc)
		for j, v := range vals {
			pj := float64(pc[j]+1) / float64(tot+len(vals))
			put(v, r.prec*pj)
		}
	}
	cc := m.consts[k]
	if tot := total(cc); tot > 0 {
		for _, vc := range topN(cc, 2) {
			if vc.n >= 3 {
				put(vc.v, float64(vc.n)/float64(tot))
			}
		}
	}
	out := make([]valProb, 0, len(order))
	for _, v := range order {
		out = append(out, valProb{cands[v], v})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].p > out[j].p })
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

// ListFollow is a learned list-to-detail link: Tool's only argument Arg
// usually takes a value from the list at Pattern in SrcTool's result, as a
// fetch takes an id from a search result.
type ListFollow struct {
	Tool, Arg        string
	SrcTool, Pattern string
	Prec             float64
}

// ListFollows returns, for each eligible tool that takes one argument, its
// best learned source when that source is a list (a pattern with [*]) in a
// tool result, seen at least minHits times with precision at least minPrec.
// Best first.
func (m *Model) ListFollows(minHits int, minPrec float64, eligible func(string) bool) []ListFollow {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ListFollow
	for k, av := range m.avail {
		if !eligible(k.tool) || mostCommon(m.keysets[k.tool]) != k.arg {
			continue
		}
		var best ListFollow
		bestSrc := ""
		for src, n := range av {
			h := m.hit[k][src]
			if h < minHits {
				continue
			}
			parts := strings.SplitN(src, "\x00", 3)
			if len(parts) != 3 || parts[0] != "res" || !strings.Contains(parts[2], "[*]") {
				continue
			}
			prec := float64(h+1) / float64(n+2)
			if prec < minPrec || prec < best.Prec || (prec == best.Prec && bestSrc != "" && src > bestSrc) {
				continue
			}
			best = ListFollow{Tool: k.tool, Arg: k.arg, SrcTool: parts[1], Pattern: parts[2], Prec: prec}
			bestSrc = src
		}
		if bestSrc != "" {
			out = append(out, best)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Prec != out[j].Prec {
			return out[i].Prec > out[j].Prec
		}
		return out[i].Tool+"\x00"+out[i].Arg < out[j].Tool+"\x00"+out[j].Arg
	})
	return out
}

// ResultValues returns the distinct values found at pattern in the call's
// result, in document order, as canonical JSON text.
func (c Call) ResultValues(pattern string) []string {
	var out []string
	seen := map[string]bool{}
	for _, pv := range c.ResFlat {
		if pv.Pattern == pattern && !seen[pv.Value] {
			seen[pv.Value] = true
			out = append(out, pv.Value)
		}
	}
	return out
}

// Guess is a predicted call.
type Guess struct {
	Tool string
	// Args is the canonical JSON object of arguments.
	Args []byte
	P    float64
}

// Guesses returns up to k predicted next calls, best first. Only tools
// accepted by eligible are guessed.
func (m *Model) Guesses(prev []Call, k int, eligible func(string) bool) []Guess {
	srcs := latestSources(prev)
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Guess
	tools := m.nextTools(prev, eligible)
	if len(tools) > 3 {
		tools = tools[:3]
	}
	for _, tp := range tools {
		ks := m.keysets[tp.Tool]
		if len(ks) == 0 {
			continue
		}
		keys := mostCommon(ks)
		var names []string
		if keys != "" {
			names = strings.Split(keys, "\x00")
		}
		per := make([][]valProb, len(names))
		ok := true
		for i, a := range names {
			per[i] = m.argValues(tp.Tool, a, srcs)
			if len(per[i]) == 0 {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		// Cartesian product, first argument varying slowest, first 10.
		idx := make([]int, len(names))
		for n := 0; n < 10; n++ {
			p := tp.P
			fields := make(map[string]string, len(names))
			for i, a := range names {
				vp := per[i][idx[i]]
				p *= vp.p
				fields[a] = vp.v
			}
			out = append(out, Guess{Tool: tp.Tool, Args: canon.Object(fields), P: p})
			// advance odometer
			i := len(idx) - 1
			for i >= 0 {
				idx[i]++
				if idx[i] < len(per[i]) {
					break
				}
				idx[i] = 0
				i--
			}
			if i < 0 {
				break
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].P > out[j].P })
	if len(out) > k {
		out = out[:k]
	}
	return out
}

// sources maps a source id (kind, tool, pattern) to the distinct values seen
// there in the most recent call of each tool.
type sources struct {
	order []string
	vals  map[string][]string
}

func latestSources(prev []Call) sources {
	s := sources{vals: map[string][]string{}}
	seen := map[string]bool{}
	for i := len(prev) - 1; i >= 0; i-- {
		p := prev[i]
		if seen[p.Tool] {
			continue
		}
		seen[p.Tool] = true
		for _, kind := range [2]string{"res", "arg"} {
			flat := p.ResFlat
			if kind == "arg" {
				flat = p.ArgFlat
			}
			for _, pv := range flat {
				key := kind + "\x00" + p.Tool + "\x00" + pv.Pattern
				vals, ok := s.vals[key]
				if !ok {
					s.order = append(s.order, key)
				}
				dup := false
				for _, x := range vals {
					if x == pv.Value {
						dup = true
						break
					}
				}
				if !dup {
					s.vals[key] = append(vals, pv.Value)
				}
			}
		}
	}
	return s
}

func total[K comparable](m map[K]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func mostCommon(m map[string]int) string {
	best, bn := "", -1
	for k, n := range m {
		if n > bn || (n == bn && k < best) {
			best, bn = k, n
		}
	}
	return best
}

type valCount struct {
	v string
	n int
}

func topN(m map[string]int, n int) []valCount {
	all := make([]valCount, 0, len(m))
	for v, c := range m {
		all = append(all, valCount{v, c})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].n != all[j].n {
			return all[i].n > all[j].n
		}
		return all[i].v < all[j].v
	})
	if len(all) > n {
		all = all[:n]
	}
	return all
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
