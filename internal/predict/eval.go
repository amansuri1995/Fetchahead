package predict

import (
	"bytes"
	"math"
	"sort"
)

// EvalRun is one conversation prepared for offline evaluation.
type EvalRun struct {
	Calls []Call
	B2B   []bool // B2B[i]: call i followed call i-1 with no user turn between
}

// Row is the outcome of predicting one call from the calls before it.
type Row struct {
	B2B      bool
	Guesses  []Scored // in rank order
	NameTop1 bool
}

// Scored is one guess with whether it matched the real call exactly.
type Scored struct {
	P   float64
	Hit bool
}

// Evaluate predicts every call after the first of each run with a frozen
// model, using up to k guesses among eligible tools.
func Evaluate(m *Model, runs []EvalRun, k int, eligible func(string) bool) []Row {
	var rows []Row
	for _, r := range runs {
		for i := 1; i < len(r.Calls); i++ {
			prev, c := r.Calls[:i], r.Calls[i]
			want := c.CanonicalArgs()
			gs := m.Guesses(prev, k, eligible)
			row := Row{B2B: r.B2B[i]}
			for _, g := range gs {
				row.Guesses = append(row.Guesses, Scored{P: g.P, Hit: g.Tool == c.Tool && want != nil && bytes.Equal(g.Args, want)})
			}
			names := m.NextTools(prev, nil)
			row.NameTop1 = len(names) > 0 && names[0].Tool == c.Tool
			rows = append(rows, row)
		}
	}
	return rows
}

// Summary holds headline accuracy figures.
type Summary struct {
	N, B2BN           int
	Hit1, Hit3, Name1 float64 // over all predicted calls
	B2BHit1, B2BHit3  float64 // over back-to-back calls
	B2BName1          float64
}

// Summarize computes hit@1, hit@3 and tool-name accuracy.
func Summarize(rows []Row) Summary {
	var s Summary
	var h1, h3, n1, bh1, bh3, bn1 int
	for _, r := range rows {
		s.N++
		a, b := hits(r)
		h1 += a
		h3 += b
		if r.NameTop1 {
			n1++
		}
		if r.B2B {
			s.B2BN++
			bh1 += a
			bh3 += b
			if r.NameTop1 {
				bn1++
			}
		}
	}
	s.Hit1, s.Hit3, s.Name1 = ratio(h1, s.N), ratio(h3, s.N), ratio(n1, s.N)
	s.B2BHit1, s.B2BHit3, s.B2BName1 = ratio(bh1, s.B2BN), ratio(bh3, s.B2BN), ratio(bn1, s.B2BN)
	return s
}

func hits(r Row) (h1, h3 int) {
	if len(r.Guesses) > 0 && r.Guesses[0].Hit {
		h1 = 1
	}
	for i, g := range r.Guesses {
		if i < 3 && g.Hit {
			h3 = 1
			break
		}
	}
	return
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

// Threshold is the effect of launching only guesses with P >= Tau, over
// back-to-back calls.
type Threshold struct {
	Tau             float64
	Coverage        float64 // share of calls with a launched exact hit
	Precision       float64 // share of launched guesses that hit
	LaunchedPerStep float64
	WastedPerStep   float64
}

// Thresholds evaluates a set of probability bars.
func Thresholds(rows []Row, taus []float64) []Threshold {
	var out []Threshold
	n := 0
	for _, r := range rows {
		if r.B2B {
			n++
		}
	}
	for _, tau := range taus {
		launched, hitN, covered := 0, 0, 0
		for _, r := range rows {
			if !r.B2B {
				continue
			}
			hh := 0
			for _, g := range r.Guesses {
				if g.P >= tau {
					launched++
					if g.Hit {
						hh++
					}
				}
			}
			hitN += hh
			if hh > 0 {
				covered++
			}
		}
		t := Threshold{Tau: tau, Coverage: ratio(covered, n)}
		if launched > 0 {
			t.Precision = ratio(hitN, launched)
		} else {
			t.Precision = math.NaN()
		}
		if n > 0 {
			t.LaunchedPerStep = float64(launched) / float64(n)
			t.WastedPerStep = float64(launched-hitN) / float64(n)
		}
		out = append(out, t)
	}
	return out
}

// CalibrationBin compares predicted probability with observed hit rate.
type CalibrationBin struct {
	Lo, Hi         float64
	N              int
	MeanP, HitRate float64
}

// Calibration buckets guesses by probability and returns the bins and the
// expected calibration error.
func Calibration(rows []Row) ([]CalibrationBin, float64) {
	type acc struct {
		n, h int
		sum  float64
	}
	bins := map[int]*acc{}
	all := 0
	for _, r := range rows {
		for _, g := range r.Guesses {
			b := int(g.P * 10)
			if b > 9 {
				b = 9
			}
			a, ok := bins[b]
			if !ok {
				a = &acc{}
				bins[b] = a
			}
			a.n++
			a.sum += g.P
			if g.Hit {
				a.h++
			}
			all++
		}
	}
	var keys []int
	for k := range bins {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	var out []CalibrationBin
	ece := 0.0
	for _, k := range keys {
		a := bins[k]
		mp, hr := a.sum/float64(a.n), float64(a.h)/float64(a.n)
		out = append(out, CalibrationBin{Lo: float64(k) / 10, Hi: float64(k+1) / 10, N: a.n, MeanP: mp, HitRate: hr})
		ece += float64(a.n) / float64(all) * math.Abs(mp-hr)
	}
	return out, ece
}
