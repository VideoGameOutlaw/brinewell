// Package ref is a deliberately naive PromQL evaluator used as the
// reference in differential tests. It keeps every series as a plain slice
// (storage.SliceStore: no index, no compression, no blocks), evaluates a
// range query one step at a time as independent instant queries, and
// finds every sample by scanning from the start of each series.
//
// It has its own selection, lookback, staleness, windowing, range
// functions (rate, irate, increase, delta, *_over_time) and the simple
// aggregations (sum, avg, min, max, count). By default it shares with the
// engine the per-step kernels for binary operators and vector matching,
// topk, bottomk, quantile, histogram_quantile and element-wise functions;
// set Kernels to replace them (the tests plug in independent versions).
package ref

import (
	"fmt"
	"math"
	"sort"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/storage"
)

// Evaluator holds the plain data.
type Evaluator struct {
	Data     []storage.Series
	Lookback int64
	Kernels  *Kernels // nil: use the engine's per-step kernels
}

// Kernels are replacements for the per-step operators the reference
// otherwise shares with the engine.
type Kernels struct {
	ScalarBinop       func(op string, l, r float64) float64
	VectorScalarBinop func(b *promql.Binary, v promql.Vector, s float64, scalarLeft bool) (promql.Vector, error)
	VectorBinop       func(b *promql.Binary, lhs, rhs promql.Vector) (promql.Vector, error)
	Aggregate         func(a *promql.Aggregate, in promql.Vector, param float64) (promql.Vector, error) // topk, bottomk, quantile
	HistogramQuantile func(q float64, in promql.Vector) (promql.Vector, error)
	Math              func(fn string, in promql.Vector, args []float64) (promql.Vector, error)
}

var shared = &Kernels{
	ScalarBinop:       promql.ScalarBinop,
	VectorScalarBinop: promql.VectorScalarBinop,
	VectorBinop:       promql.VectorBinop,
	Aggregate:         promql.AggregateStep,
	HistogramQuantile: promql.HistogramQuantileStep,
	Math:              promql.MathStep,
}

func (r *Evaluator) k() *Kernels {
	if r.Kernels != nil {
		return r.Kernels
	}
	return shared
}

type value struct {
	vec      promql.Vector
	scalar   float64
	isScalar bool
}

// Range evaluates expr at each step independently.
func (r *Evaluator) Range(expr promql.Expr, start, end, step int64) (promql.Matrix, error) {
	var steps []promql.Vector
	var times []int64
	for t := start; t <= end; t += step {
		v, err := r.eval(expr, t, start, end)
		if err != nil {
			return nil, err
		}
		if v.isScalar {
			v.vec = promql.Vector{{V: v.scalar}}
		}
		steps = append(steps, v.vec)
		times = append(times, t)
	}
	return promql.CollectSteps(steps, times), nil
}

func (r *Evaluator) lookback() int64 {
	if r.Lookback == 0 {
		return promql.DefaultLookback
	}
	return r.Lookback
}

func matches(ms []*labels.Matcher, ls labels.Labels) bool {
	for _, m := range ms {
		if !m.Matches(ls.Get(m.Name)) {
			return false
		}
	}
	return true
}

func evalTime(vs *promql.VectorSelector, t, start, end int64) int64 {
	switch {
	case vs.AtStart:
		t = start
	case vs.AtEnd:
		t = end
	case vs.At != nil:
		t = *vs.At
	}
	return t - vs.Offset
}

func sorted(v promql.Vector) (promql.Vector, error) { return promql.SortVector(v) }

func (r *Evaluator) eval(e promql.Expr, t, start, end int64) (value, error) {
	switch n := e.(type) {
	case *promql.NumberLiteral:
		return value{scalar: n.Val, isScalar: true}, nil
	case *promql.Paren:
		return r.eval(n.Expr, t, start, end)
	case *promql.Unary:
		v, err := r.eval(n.Expr, t, start, end)
		if err != nil {
			return v, err
		}
		if v.isScalar {
			return value{scalar: -v.scalar, isScalar: true}, nil
		}
		var out promql.Vector
		for _, s := range v.vec {
			out = append(out, promql.Sample{Metric: s.Metric.WithoutName(), V: -s.V})
		}
		out, err = sorted(out)
		return value{vec: out}, err
	case *promql.VectorSelector:
		te := evalTime(n, t, start, end)
		var out promql.Vector
		for _, s := range r.Data {
			if !matches(n.Matchers, s.Labels) {
				continue
			}
			found := -1
			for i, p := range s.Samples {
				if p.T <= te {
					found = i
				}
			}
			if found < 0 {
				continue
			}
			p := s.Samples[found]
			if te-p.T >= r.lookback() || storage.IsStale(p.V) {
				continue
			}
			out = append(out, promql.Sample{Metric: s.Labels, V: p.V})
		}
		out, err := sorted(out)
		return value{vec: out}, err
	case *promql.Aggregate:
		in, err := r.eval(n.Expr, t, start, end)
		if err != nil {
			return in, err
		}
		param := 0.0
		if n.Param != nil {
			p, err := r.eval(n.Param, t, start, end)
			if err != nil {
				return p, err
			}
			param = p.scalar
		}
		out, err := r.aggregate(n, in.vec, param)
		return value{vec: out}, err
	case *promql.Binary:
		l, err := r.eval(n.LHS, t, start, end)
		if err != nil {
			return l, err
		}
		rr, err := r.eval(n.RHS, t, start, end)
		if err != nil {
			return rr, err
		}
		var out promql.Vector
		switch {
		case l.isScalar && rr.isScalar:
			return value{scalar: r.k().ScalarBinop(n.Op, l.scalar, rr.scalar), isScalar: true}, nil
		case rr.isScalar:
			out, err = r.k().VectorScalarBinop(n, l.vec, rr.scalar, false)
		case l.isScalar:
			out, err = r.k().VectorScalarBinop(n, rr.vec, l.scalar, true)
		default:
			out, err = r.k().VectorBinop(n, l.vec, rr.vec)
		}
		return value{vec: out}, err
	case *promql.Call:
		return r.call(n, t, start, end)
	}
	return value{}, fmt.Errorf("ref: cannot evaluate %T", e)
}

func (r *Evaluator) call(c *promql.Call, t, start, end int64) (value, error) {
	args := make([]value, len(c.Args))
	for i, a := range c.Args {
		if a.Type() == promql.TypeMatrix {
			continue
		}
		v, err := r.eval(a, t, start, end)
		if err != nil {
			return v, err
		}
		args[i] = v
	}
	switch c.Func {
	case "time":
		return value{scalar: float64(t) / 1000, isScalar: true}, nil
	case "vector":
		return value{vec: promql.Vector{{V: args[0].scalar}}}, nil
	case "scalar":
		if len(args[0].vec) == 1 {
			return value{scalar: args[0].vec[0].V, isScalar: true}, nil
		}
		return value{scalar: math.NaN(), isScalar: true}, nil
	case "histogram_quantile":
		out, err := r.k().HistogramQuantile(args[0].scalar, args[1].vec)
		return value{vec: out}, err
	case "abs", "ceil", "floor", "sqrt", "clamp", "clamp_min", "clamp_max":
		var extra []float64
		for _, a := range args[1:] {
			extra = append(extra, a.scalar)
		}
		out, err := r.k().Math(c.Func, args[0].vec, extra)
		return value{vec: out}, err
	}
	last := c.Args[len(c.Args)-1]
	for {
		p, ok := last.(*promql.Paren)
		if !ok {
			break
		}
		last = p.Expr
	}
	ms := last.(*promql.MatrixSelector)
	param := 0.0
	if len(c.Args) == 2 {
		param = args[0].scalar
	}
	te := evalTime(ms.VS, t, start, end)
	var out promql.Vector
	for _, s := range r.Data {
		if !matches(ms.VS.Matchers, s.Labels) {
			continue
		}
		var win []storage.Sample
		for _, p := range s.Samples {
			if p.T > te-ms.Range && p.T <= te && !storage.IsStale(p.V) {
				win = append(win, p)
			}
		}
		v, ok := rangeFunc(c.Func, win, te-ms.Range, te, param)
		if !ok {
			continue
		}
		m := s.Labels
		if c.Func != "last_over_time" {
			m = m.WithoutName()
		}
		out = append(out, promql.Sample{Metric: m, V: v})
	}
	out, err := sorted(out)
	return value{vec: out}, err
}

// rangeFunc is written separately from the engine's on purpose.
func rangeFunc(name string, w []storage.Sample, from, to int64, param float64) (float64, bool) {
	n := len(w)
	switch name {
	case "rate", "increase", "delta":
		if n < 2 {
			return 0, false
		}
		counter := name != "delta"
		diff := w[n-1].V - w[0].V
		if counter {
			for i := 1; i < n; i++ {
				if w[i].V < w[i-1].V {
					diff += w[i-1].V
				}
			}
		}
		toStart := float64(w[0].T-from) / 1000
		toEnd := float64(to-w[n-1].T) / 1000
		covered := float64(w[n-1].T-w[0].T) / 1000
		avg := covered / float64(n-1)
		total := covered
		for i, gap := range []float64{toStart, toEnd} {
			if gap >= avg*1.1 {
				gap = avg / 2
			}
			if i == 0 && counter && diff > 0 && w[0].V >= 0 {
				gap = math.Min(gap, covered*(w[0].V/diff)) // not below zero
			}
			total += gap
		}
		f := total / covered
		if name == "rate" {
			f /= float64(to-from) / 1000
		}
		return diff * f, true
	case "irate":
		if n < 2 {
			return 0, false
		}
		a, b := w[n-2], w[n-1]
		d := b.V - a.V
		if b.V < a.V {
			d = b.V
		}
		return d / (float64(b.T-a.T) / 1000), true
	}
	if n == 0 {
		return 0, false
	}
	vals := make([]float64, n)
	for i, p := range w {
		vals[i] = p.V
	}
	switch name {
	case "count_over_time":
		return float64(n), true
	case "present_over_time":
		return 1, true
	case "last_over_time":
		return vals[n-1], true
	case "sum_over_time":
		return sum(vals), true
	case "avg_over_time":
		return sum(vals) / float64(n), true
	case "min_over_time":
		return extreme(vals, func(a, b float64) bool { return a < b }), true
	case "max_over_time":
		return extreme(vals, func(a, b float64) bool { return a > b }), true
	case "stdvar_over_time", "stddev_over_time":
		mean := sum(vals) / float64(n)
		dev := make([]float64, n)
		for i, v := range vals {
			dev[i] = (v - mean) * (v - mean)
		}
		v := sum(dev) / float64(n)
		if name == "stddev_over_time" {
			v = math.Sqrt(v)
		}
		return v, true
	case "quantile_over_time":
		return quantile(param, vals), true
	}
	return 0, false
}

// quantile interpolates linearly between the two closest ranks.
func quantile(q float64, vs []float64) float64 {
	switch {
	case len(vs) == 0 || math.IsNaN(q):
		return math.NaN()
	case q < 0:
		return math.Inf(-1)
	case q > 1:
		return math.Inf(1)
	}
	s := append([]float64(nil), vs...)
	sort.Float64s(s)                       // NaN first
	rank := float64(q * float64(len(s)-1)) // rounded here so arm64 cannot fuse it into a later subtraction
	i := int(rank)
	j := min(i+1, len(s)-1)
	w := rank - float64(i)
	return float64(s[i]*(1-w)) + float64(s[j]*w) // float64() blocks FMA fusion on arm64
}

func sum(vs []float64) float64 {
	s := 0.0
	for _, v := range vs {
		s += v
	}
	return s
}

// extreme picks the winner by better, treating NaN as losing to anything.
func extreme(vs []float64, better func(a, b float64) bool) float64 {
	cur := vs[0]
	for _, v := range vs[1:] {
		if math.IsNaN(cur) || better(v, cur) {
			cur = v
		}
	}
	return cur
}

func (r *Evaluator) aggregate(a *promql.Aggregate, in promql.Vector, param float64) (promql.Vector, error) {
	switch a.Op {
	case "topk", "bottomk", "quantile":
		return r.k().Aggregate(a, in, param)
	}
	groups := map[string][]float64{}
	metric := map[string]labels.Labels{}
	for _, s := range in {
		g := promql.GroupLabels(a, s.Metric)
		groups[g.Key()] = append(groups[g.Key()], s.V)
		metric[g.Key()] = g
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out promql.Vector
	for _, k := range keys {
		vs := groups[k]
		var v float64
		switch a.Op {
		case "sum":
			v = sum(vs)
		case "avg":
			v = sum(vs) / float64(len(vs))
		case "count":
			v = float64(len(vs))
		case "min":
			v = extreme(vs, func(a, b float64) bool { return a < b })
		case "max":
			v = extreme(vs, func(a, b float64) bool { return a > b })
		}
		out = append(out, promql.Sample{Metric: metric[k], V: v})
	}
	return promql.SortVector(out)
}
