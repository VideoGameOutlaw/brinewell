package promql

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// The per-step operators below are shared by the engine and the
// reference evaluator: binary operators with vector matching, topk,
// bottomk, quantile, histogram_quantile and the element-wise functions.

// arith applies op. For comparisons it returns the left value and whether
// the comparison holds.
func arith(op string, l, r float64) (float64, bool) {
	switch op {
	case "+":
		return l + r, true
	case "-":
		return l - r, true
	case "*":
		return l * r, true
	case "/":
		return l / r, true
	case "%":
		return math.Mod(l, r), true
	case "^":
		return math.Pow(l, r), true
	case "==":
		return l, l == r
	case "!=":
		return l, l != r
	case ">":
		return l, l > r
	case "<":
		return l, l < r
	case ">=":
		return l, l >= r
	case "<=":
		return l, l <= r
	}
	panic("unknown operator " + op)
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ScalarBinop evaluates op between two scalars (comparisons need bool and
// give 0 or 1).
func ScalarBinop(op string, l, r float64) float64 {
	v, keep := arith(op, l, r)
	if isComparison(op) {
		return boolValue(keep)
	}
	return v
}

// VectorScalarBinop applies op between each sample and a scalar.
func VectorScalarBinop(b *Binary, v Vector, s float64, scalarLeft bool) (Vector, error) {
	out := make(Vector, 0, len(v))
	for _, smp := range v {
		l, r := smp.V, s
		if scalarLeft {
			l, r = s, smp.V
		}
		val, keep := arith(b.Op, l, r)
		cmp := isComparison(b.Op)
		if cmp && scalarLeft {
			val = smp.V // filters always return the vector's value
		}
		if b.Bool {
			val, keep = boolValue(keep), true
		}
		if !keep {
			continue
		}
		m := smp.Metric
		if !cmp || b.Bool {
			m = m.WithoutName()
		}
		out = append(out, Sample{Metric: m, V: val})
	}
	return SortVector(out)
}

func signature(b *Binary) func(labels.Labels) string {
	if b.On {
		return func(ls labels.Labels) string { return ls.Keep(b.Labels...).Key() }
	}
	drop := append(append([]string(nil), b.Labels...), labels.MetricName)
	return func(ls labels.Labels) string { return ls.Drop(drop...).Key() }
}

// Errors raised by vector matching, worded as in Prometheus.
var (
	ErrManyToMany     = errors.New("many-to-many matching not allowed: matching labels must be unique on one side")
	ErrNeedGroup      = errors.New("multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)")
	ErrGroupNotUnique = errors.New("multiple matches for labels: grouping labels must ensure unique matches")
)

// VectorBinop applies op between two vectors with vector matching.
func VectorBinop(b *Binary, lhs, rhs Vector) (Vector, error) {
	sig := signature(b)
	switch b.Op {
	case "and", "unless":
		right := map[string]bool{}
		for _, s := range rhs {
			right[sig(s.Metric)] = true
		}
		var out Vector
		for _, s := range lhs {
			if right[sig(s.Metric)] == (b.Op == "and") {
				out = append(out, s)
			}
		}
		return SortVector(out)
	case "or":
		left := map[string]bool{}
		out := append(Vector(nil), lhs...)
		for _, s := range lhs {
			left[sig(s.Metric)] = true
		}
		for _, s := range rhs {
			if !left[sig(s.Metric)] {
				out = append(out, s)
			}
		}
		return SortVector(out)
	}
	if b.Group == "right" {
		lhs, rhs = rhs, lhs
	}
	one := map[string]Sample{}
	for _, s := range rhs {
		k := sig(s.Metric)
		if dup, found := one[k]; found {
			side := "right-hand side"
			if b.Group == "right" {
				side = "left-hand side"
			}
			group := s.Metric.Keep(b.Labels...)
			if !b.On {
				group = s.Metric.Drop(append(append([]string(nil), b.Labels...), labels.MetricName)...)
			}
			return nil, fmt.Errorf("found duplicate series for the match group %s on the %s of the operation: [%s, %s];%w",
				group, side, s.Metric, dup.Metric, ErrManyToMany)
		}
		one[k] = s
	}
	matched := map[string]map[string]bool{}
	var out Vector
	for _, s := range lhs {
		k := sig(s.Metric)
		r, ok := one[k]
		if !ok {
			continue
		}
		vl, vr := s.V, r.V
		if b.Group == "right" {
			vl, vr = vr, vl
		}
		val, keep := arith(b.Op, vl, vr)
		if b.Bool {
			val, keep = boolValue(keep), true
		}
		if !keep {
			continue
		}
		m := resultMetric(s.Metric, r.Metric, b)
		if b.Group == "" {
			if matched[k] != nil {
				return nil, ErrNeedGroup
			}
			matched[k] = map[string]bool{}
		} else {
			if matched[k] == nil {
				matched[k] = map[string]bool{}
			}
			if matched[k][m.Key()] {
				return nil, ErrGroupNotUnique
			}
			matched[k][m.Key()] = true
		}
		out = append(out, Sample{Metric: m, V: val})
	}
	return SortVector(out)
}

func resultMetric(many, one labels.Labels, b *Binary) labels.Labels {
	m := many
	if !isComparison(b.Op) {
		m = m.WithoutName()
	}
	if b.Group == "" {
		if b.On {
			m = m.Keep(b.Labels...)
		} else {
			m = m.Drop(b.Labels...)
		}
	}
	for _, l := range b.Include {
		m = m.Set(l, one.Get(l))
	}
	if b.Bool { // after the group labels, as in Prometheus: bool never keeps a name
		m = m.WithoutName()
	}
	return m
}

// Quantile is the φ-quantile of values by linear interpolation, as in
// Prometheus. It sorts values in place.
func Quantile(q float64, values []float64) float64 {
	if len(values) == 0 || math.IsNaN(q) {
		return math.NaN()
	}
	if q < 0 {
		return math.Inf(-1)
	}
	if q > 1 {
		return math.Inf(1)
	}
	sort.Float64s(values)
	n := float64(len(values))
	rank := float64(q * (n - 1)) // rounded here so arm64 cannot fuse it into a later subtraction
	lower := math.Max(0, math.Floor(rank))
	upper := math.Min(n-1, lower+1)
	weight := rank - math.Floor(rank)
	return float64(values[int(lower)]*(1-weight)) + float64(values[int(upper)]*weight) // float64() blocks FMA fusion on arm64
}

// maxInt64Float is the largest float64 that converts to int64 exactly.
const maxInt64Float = 9223372036854774784

// GroupLabels returns the labels an aggregation groups a series by.
func GroupLabels(a *Aggregate, ls labels.Labels) labels.Labels {
	if a.Without {
		return ls.Drop(append(append([]string(nil), a.Grouping...), labels.MetricName)...)
	}
	return ls.Keep(a.Grouping...)
}

// AggregateStep evaluates one aggregation over one step's vector. param is the
// value of topk/bottomk/quantile's first argument at this step.
func AggregateStep(a *Aggregate, in Vector, param float64) (Vector, error) {
	if (a.Op == "topk" || a.Op == "bottomk") && !(param >= math.MinInt64 && param <= maxInt64Float) {
		// As in Prometheus: NaN or a k beyond int64 is an error.
		return nil, fmt.Errorf("Scalar value %v overflows int64", param)
	}
	type group struct {
		ls      labels.Labels
		members Vector
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, s := range in {
		gl := GroupLabels(a, s.Metric)
		k := gl.Key()
		g := byKey[k]
		if g == nil {
			g = &group{ls: gl}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.members = append(g.members, s)
	}
	var out Vector
	for _, g := range groups {
		switch a.Op {
		case "topk", "bottomk":
			if param < 1 {
				continue
			}
			k := int(math.Min(param, float64(len(g.members))))
			ms := append(Vector(nil), g.members...)
			top := a.Op == "topk"
			sort.SliceStable(ms, func(i, j int) bool {
				x, y := ms[i].V, ms[j].V
				if math.IsNaN(x) || math.IsNaN(y) {
					return !math.IsNaN(x) && math.IsNaN(y)
				}
				if top {
					return x > y
				}
				return x < y
			})
			out = append(out, ms[:k]...)
			continue
		case "quantile":
			vals := make([]float64, len(g.members))
			for i, s := range g.members {
				vals[i] = s.V
			}
			out = append(out, Sample{Metric: g.ls, V: Quantile(param, vals)})
			continue
		}
		var v float64
		switch a.Op {
		case "sum", "avg":
			for _, s := range g.members {
				v += s.V
			}
			if a.Op == "avg" {
				v /= float64(len(g.members))
			}
		case "count":
			v = float64(len(g.members))
		case "min", "max":
			v = g.members[0].V
			for _, s := range g.members[1:] {
				if (a.Op == "min" && s.V < v) || (a.Op == "max" && s.V > v) || math.IsNaN(v) {
					v = s.V
				}
			}
		}
		out = append(out, Sample{Metric: g.ls, V: v})
	}
	return SortVector(out)
}

// MathStep applies an element-wise function (abs, ceil, floor, sqrt,
// clamp, clamp_min, clamp_max) to one step's vector.
func MathStep(fn string, in Vector, args []float64) (Vector, error) {
	out := make(Vector, 0, len(in))
	for _, s := range in {
		v := s.V
		switch fn {
		case "abs":
			v = math.Abs(v)
		case "ceil":
			v = math.Ceil(v)
		case "floor":
			v = math.Floor(v)
		case "sqrt":
			v = math.Sqrt(v)
		case "clamp_min":
			v = math.Max(v, args[0])
		case "clamp_max":
			v = math.Min(v, args[0])
		case "clamp":
			if args[1] < args[0] {
				return Vector{}, nil
			}
			v = math.Max(args[0], math.Min(args[1], v))
		}
		out = append(out, Sample{Metric: s.Metric.WithoutName(), V: v})
	}
	return SortVector(out)
}

type bucket struct {
	upper float64
	count float64
}

// HistogramQuantileStep computes histogram_quantile over classic buckets
// (series with an "le" label) for one step, following Prometheus's
// bucketQuantile: buckets are sorted, equal bounds merged, counts forced
// monotonic (ignoring float noise), and the rank is interpolated linearly
// inside its bucket.
func HistogramQuantileStep(q float64, in Vector) (Vector, error) {
	type group struct {
		ls      labels.Labels
		buckets []bucket
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, s := range in {
		le := s.Metric.Get("le")
		if le == "" {
			continue
		}
		ub, err := strconv.ParseFloat(le, 64)
		if err != nil {
			continue
		}
		ls := s.Metric.Drop("le", labels.MetricName)
		k := ls.Key()
		g := byKey[k]
		if g == nil {
			g = &group{ls: ls}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.buckets = append(g.buckets, bucket{ub, s.V})
	}
	out := make(Vector, 0, len(groups))
	for _, g := range groups {
		out = append(out, Sample{Metric: g.ls, V: bucketQuantile(q, g.buckets)})
	}
	return SortVector(out)
}

// almostEqual is Prometheus's relative float comparison (util/almost).
func almostEqual(a, b, epsilon float64) bool {
	if math.IsNaN(a) && math.IsNaN(b) {
		return true
	}
	if a == b {
		return true
	}
	const minNormal = 0x1p-1022 // smallest normal float64
	absSum := math.Abs(a) + math.Abs(b)
	diff := math.Abs(a - b)
	if a == 0 || b == 0 || absSum < minNormal {
		return diff < epsilon*minNormal
	}
	return diff/math.Min(absSum, math.MaxFloat64) < epsilon
}

func bucketQuantile(q float64, buckets []bucket) float64 {
	if math.IsNaN(q) {
		return math.NaN()
	}
	if q < 0 {
		return math.Inf(-1)
	}
	if q > 1 {
		return math.Inf(1)
	}
	sort.SliceStable(buckets, func(i, j int) bool { return buckets[i].upper < buckets[j].upper })
	if !math.IsInf(buckets[len(buckets)-1].upper, 1) {
		return math.NaN()
	}
	merged := buckets[:1:1]
	for _, b := range buckets[1:] {
		if b.upper == merged[len(merged)-1].upper {
			merged[len(merged)-1].count += b.count
		} else {
			merged = append(merged, b)
		}
	}
	buckets = merged
	// Prometheus's ensureMonotonicAndIgnoreSmallDeltas: a count that
	// differs from the previous one only by float noise (relative 1e-12)
	// is set equal to it, and a decrease is raised to the previous count.
	prev := buckets[0].count
	for i := 1; i < len(buckets); i++ {
		cur := buckets[i].count
		if cur == prev {
			continue
		}
		if almostEqual(prev, cur, 1e-12) || cur < prev {
			buckets[i].count = prev
			continue
		}
		prev = cur
	}
	if len(buckets) < 2 {
		return math.NaN()
	}
	observations := buckets[len(buckets)-1].count
	if observations == 0 {
		return math.NaN()
	}
	rank := float64(q * observations) // rounded here so arm64 cannot fuse it into a later subtraction
	b := sort.Search(len(buckets)-1, func(i int) bool { return buckets[i].count >= rank })
	if b == len(buckets)-1 {
		return buckets[len(buckets)-2].upper
	}
	if b == 0 && buckets[0].upper <= 0 {
		return buckets[0].upper
	}
	start, end, count := 0.0, buckets[b].upper, buckets[b].count
	if b > 0 {
		start = buckets[b-1].upper
		count -= buckets[b-1].count
		rank -= buckets[b-1].count
	}
	return start + float64((end-start)*(rank/count)) // float64() blocks FMA fusion on arm64
}
