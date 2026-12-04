package promql

import (
	"errors"
	"fmt"
	"math"

	"github.com/VideoGameOutlaw/brinewell/storage"
)

// DefaultLookback is how far back an instant selector looks for a sample.
const DefaultLookback = 5 * 60 * 1000

// Engine evaluates queries against a storage.Queryable. It evaluates a
// whole range query at once: each selector reads its series a single time
// for the full range, and per-step values come from cursors that slide
// forward over the samples.
type Engine struct {
	Lookback int64 // ms; 0 means DefaultLookback
	MaxSteps int   // 0 means 11000, as in Prometheus
}

type evaluator struct {
	q          storage.Queryable
	times      []int64
	start, end int64
	lookback   int64
}

// stepped is the value of an expression at every step: either a scalar
// per step or a vector per step.
type stepped struct {
	scal []float64
	vecs []Vector
}

// Instant evaluates expr at time t (ms).
func (e *Engine) Instant(q storage.Queryable, expr Expr, t int64) (Value, error) {
	ev := e.evaluator(q, []int64{t}, t, t)
	if ms, ok := unwrapParen(expr).(*MatrixSelector); ok {
		return ev.matrixAt(ms, t)
	}
	v, err := ev.eval(expr)
	if err != nil {
		return nil, err
	}
	if v.scal != nil {
		return Scalar{T: t, V: v.scal[0]}, nil
	}
	out := v.vecs[0]
	for i := range out {
		out[i].T = t
	}
	if out == nil {
		out = Vector{}
	}
	return out, nil
}

// Range evaluates expr at start, start+step, ... up to end (all in ms).
func (e *Engine) Range(q storage.Queryable, expr Expr, start, end, step int64) (Matrix, error) {
	if expr.Type() != TypeVector && expr.Type() != TypeScalar {
		return nil, fmt.Errorf("invalid expression type %q for range query, must be scalar or instant vector", expr.Type())
	}
	if step <= 0 || end < start {
		return nil, errors.New("range query needs step > 0 and end >= start")
	}
	maxSteps := e.MaxSteps
	if maxSteps == 0 {
		maxSteps = 11000
	}
	// end-start is computed unsigned: as int64 it can overflow and wrap
	// negative, and t += step can wrap past the end of int64.
	n := (uint64(end)-uint64(start))/uint64(step) + 1
	if n > uint64(maxSteps) {
		return nil, fmt.Errorf("exceeded maximum resolution of %d points per series", maxSteps)
	}
	times := make([]int64, n)
	for i := range times {
		times[i] = start + int64(i)*step
	}
	ev := e.evaluator(q, times, start, end)
	v, err := ev.eval(expr)
	if err != nil {
		return nil, err
	}
	if v.scal != nil {
		s := Series{Metric: nil}
		for i, t := range times {
			s.Points = append(s.Points, Point{t, v.scal[i]})
		}
		return Matrix{s}, nil
	}
	return CollectSteps(v.vecs, times), nil
}

func (e *Engine) evaluator(q storage.Queryable, times []int64, start, end int64) *evaluator {
	lb := e.Lookback
	if lb == 0 {
		lb = DefaultLookback
	}
	return &evaluator{q: q, times: times, start: start, end: end, lookback: lb}
}

func unwrapParen(e Expr) Expr {
	for {
		p, ok := e.(*Paren)
		if !ok {
			return e
		}
		e = p.Expr
	}
}

// evalTimes gives the time each step reads at, after @ and offset.
func (ev *evaluator) evalTimes(vs *VectorSelector) []int64 {
	out := make([]int64, len(ev.times))
	for i, t := range ev.times {
		switch {
		case vs.AtStart:
			t = ev.start
		case vs.AtEnd:
			t = ev.end
		case vs.At != nil:
			t = *vs.At
		}
		out[i] = t - vs.Offset
	}
	return out
}

func (ev *evaluator) scalars(f func(i int) float64) stepped {
	s := make([]float64, len(ev.times))
	for i := range s {
		s[i] = f(i)
	}
	return stepped{scal: s}
}

func (ev *evaluator) perStep(f func(i int) (Vector, error)) (stepped, error) {
	vecs := make([]Vector, len(ev.times))
	for i := range vecs {
		v, err := f(i)
		if err != nil {
			return stepped{}, err
		}
		vecs[i] = v
	}
	return stepped{vecs: vecs}, nil
}

func (ev *evaluator) eval(e Expr) (stepped, error) {
	switch n := e.(type) {
	case *NumberLiteral:
		return ev.scalars(func(int) float64 { return n.Val }), nil
	case *Paren:
		return ev.eval(n.Expr)
	case *Unary:
		v, err := ev.eval(n.Expr)
		if err != nil || v.scal != nil {
			for i := range v.scal {
				v.scal[i] = -v.scal[i]
			}
			return v, err
		}
		return ev.perStep(func(i int) (Vector, error) {
			out := make(Vector, len(v.vecs[i]))
			for j, s := range v.vecs[i] {
				out[j] = Sample{Metric: s.Metric.WithoutName(), V: -s.V}
			}
			return SortVector(out)
		})
	case *VectorSelector:
		return ev.selectInstant(n)
	case *MatrixSelector:
		return stepped{}, errors.New("range vector cannot be evaluated here")
	case *Call:
		return ev.call(n)
	case *Aggregate:
		in, err := ev.eval(n.Expr)
		if err != nil {
			return stepped{}, err
		}
		param := ev.scalars(func(int) float64 { return 0 })
		if n.Param != nil {
			if param, err = ev.eval(n.Param); err != nil {
				return stepped{}, err
			}
		}
		return ev.perStep(func(i int) (Vector, error) { return AggregateStep(n, in.vecs[i], param.scal[i]) })
	case *Binary:
		l, err := ev.eval(n.LHS)
		if err != nil {
			return stepped{}, err
		}
		r, err := ev.eval(n.RHS)
		if err != nil {
			return stepped{}, err
		}
		switch {
		case l.scal != nil && r.scal != nil:
			return ev.scalars(func(i int) float64 { return ScalarBinop(n.Op, l.scal[i], r.scal[i]) }), nil
		case r.scal != nil:
			return ev.perStep(func(i int) (Vector, error) { return VectorScalarBinop(n, l.vecs[i], r.scal[i], false) })
		case l.scal != nil:
			return ev.perStep(func(i int) (Vector, error) { return VectorScalarBinop(n, r.vecs[i], l.scal[i], true) })
		default:
			return ev.perStep(func(i int) (Vector, error) { return VectorBinop(n, l.vecs[i], r.vecs[i]) })
		}
	}
	return stepped{}, fmt.Errorf("cannot evaluate %T", e)
}

// selectInstant reads the selector's series once and walks a cursor per
// series across the steps, taking the newest sample within the lookback
// window (t - lookback, t]. A staleness marker hides the series.
func (ev *evaluator) selectInstant(vs *VectorSelector) (stepped, error) {
	times := ev.evalTimes(vs)
	lo, hi := minMax(times)
	series, err := ev.q.Select(lo-ev.lookback+1, hi, vs.Matchers...)
	if err != nil {
		return stepped{}, err
	}
	vecs := make([]Vector, len(times))
	for _, s := range series {
		j := 0
		for i, te := range times {
			for j < len(s.Samples) && s.Samples[j].T <= te {
				j++
			}
			if j == 0 {
				continue
			}
			p := s.Samples[j-1]
			if p.T <= te-ev.lookback || storage.IsStale(p.V) {
				continue
			}
			vecs[i] = append(vecs[i], Sample{Metric: s.Labels, V: p.V})
		}
	}
	return stepped{vecs: vecs}, nil
}

func minMax(ts []int64) (int64, int64) {
	lo, hi := ts[0], ts[0]
	for _, t := range ts {
		lo, hi = min(lo, t), max(hi, t)
	}
	return lo, hi
}

// rangeEval slides a (t - range, t] window over each series' samples
// (staleness markers removed) and applies f at every step.
func (ev *evaluator) rangeEval(ms *MatrixSelector, keepName bool, f func(pts []storage.Sample, start, end int64, step int) (float64, bool)) (stepped, error) {
	times := ev.evalTimes(ms.VS)
	lo, hi := minMax(times)
	series, err := ev.q.Select(lo-ms.Range+1, hi, ms.VS.Matchers...)
	if err != nil {
		return stepped{}, err
	}
	vecs := make([]Vector, len(times))
	for _, s := range series {
		pts := make([]storage.Sample, 0, len(s.Samples))
		for _, p := range s.Samples {
			if !storage.IsStale(p.V) {
				pts = append(pts, p)
			}
		}
		metric := s.Labels
		if !keepName {
			metric = metric.WithoutName()
		}
		a, b := 0, 0
		for i, te := range times {
			for b < len(pts) && pts[b].T <= te {
				b++
			}
			for a < b && pts[a].T <= te-ms.Range {
				a++
			}
			if v, ok := f(pts[a:b], te-ms.Range, te, i); ok {
				vecs[i] = append(vecs[i], Sample{Metric: metric, V: v})
			}
		}
	}
	for i := range vecs {
		v, err := SortVector(vecs[i])
		if err != nil {
			return stepped{}, err
		}
		vecs[i] = v
	}
	return stepped{vecs: vecs}, nil
}

func (ev *evaluator) matrixAt(ms *MatrixSelector, t int64) (Matrix, error) {
	te := ev.evalTimes(ms.VS)[0]
	series, err := ev.q.Select(te-ms.Range+1, te, ms.VS.Matchers...)
	if err != nil {
		return nil, err
	}
	out := Matrix{}
	for _, s := range series {
		var pts []Point
		for _, p := range s.Samples {
			if !storage.IsStale(p.V) {
				pts = append(pts, Point{p.T, p.V})
			}
		}
		if len(pts) > 0 {
			out = append(out, Series{Metric: s.Labels, Points: pts})
		}
	}
	return out, nil
}

func (ev *evaluator) call(c *Call) (stepped, error) {
	switch c.Func {
	case "time":
		return ev.scalars(func(i int) float64 { return float64(ev.times[i]) / 1000 }), nil
	case "vector":
		s, err := ev.eval(c.Args[0])
		if err != nil {
			return stepped{}, err
		}
		return ev.perStep(func(i int) (Vector, error) { return Vector{{V: s.scal[i]}}, nil })
	case "scalar":
		v, err := ev.eval(c.Args[0])
		if err != nil {
			return stepped{}, err
		}
		return ev.scalars(func(i int) float64 {
			if len(v.vecs[i]) != 1 {
				return math.NaN()
			}
			return v.vecs[i][0].V
		}), nil
	case "histogram_quantile":
		q, err := ev.eval(c.Args[0])
		if err != nil {
			return stepped{}, err
		}
		v, err := ev.eval(c.Args[1])
		if err != nil {
			return stepped{}, err
		}
		return ev.perStep(func(i int) (Vector, error) { return HistogramQuantileStep(q.scal[i], v.vecs[i]) })
	case "abs", "ceil", "floor", "sqrt", "clamp", "clamp_min", "clamp_max":
		v, err := ev.eval(c.Args[0])
		if err != nil {
			return stepped{}, err
		}
		var args []stepped
		for _, a := range c.Args[1:] {
			s, err := ev.eval(a)
			if err != nil {
				return stepped{}, err
			}
			args = append(args, s)
		}
		return ev.perStep(func(i int) (Vector, error) {
			vals := make([]float64, len(args))
			for k := range args {
				vals[k] = args[k].scal[i]
			}
			return MathStep(c.Func, v.vecs[i], vals)
		})
	}
	// Range-vector functions.
	var param stepped
	ms := c.Args[len(c.Args)-1]
	if len(c.Args) == 2 {
		var err error
		if param, err = ev.eval(c.Args[0]); err != nil {
			return stepped{}, err
		}
	}
	m, ok := unwrapParen(ms).(*MatrixSelector)
	if !ok {
		return stepped{}, fmt.Errorf("%s needs a range selector", c.Func)
	}
	return ev.rangeEval(m, c.Func == "last_over_time", func(pts []storage.Sample, start, end int64, i int) (float64, bool) {
		p := 0.0
		if param.scal != nil {
			p = param.scal[i]
		}
		return RangeFunc(c.Func, pts, start, end, p)
	})
}
