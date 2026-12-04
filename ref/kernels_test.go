package ref

// Independent versions of the per-step operators that the reference
// otherwise shares with the engine: binary operators with vector matching,
// topk, bottomk, quantile, histogram_quantile and the element-wise
// functions. They are written from Prometheus's documented semantics (and
// the structure of its engine code), not from promql/kernels.go, so the
// differential test below can catch bugs in those kernels.

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/promql"
)

func independentKernels() *Kernels {
	return &Kernels{
		ScalarBinop:       iScalarBinop,
		VectorScalarBinop: iVectorScalarBinop,
		VectorBinop:       iVectorBinop,
		Aggregate:         iAggregate,
		HistogramQuantile: iHistogramQuantile,
		Math:              iMath,
	}
}

func iIsComparison(op string) bool {
	switch op {
	case "==", "!=", ">", "<", ">=", "<=":
		return true
	}
	return false
}

// iElem is vectorElemBinop: the value and, for comparisons, whether the
// comparison holds (the value is then the left-hand side).
func iElem(op string, l, r float64) (float64, bool) {
	switch op {
	case "+":
		return l + r, true
	case "-":
		return l - r, true
	case "*":
		return l * r, true
	case "/":
		return l / r, true
	case "^":
		return math.Pow(l, r), true
	case "%":
		return math.Mod(l, r), true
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
	panic("operator " + op)
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func iScalarBinop(op string, l, r float64) float64 {
	v, keep := iElem(op, l, r)
	if iIsComparison(op) {
		return b2f(keep)
	}
	return v
}

// lmap converts a label set to a map; mlabels converts back.
func lmap(ls labels.Labels) map[string]string {
	m := map[string]string{}
	for _, l := range ls {
		m[l.Name] = l.Value
	}
	return m
}

func mlabels(m map[string]string) labels.Labels {
	var out []labels.Label
	for k, v := range m {
		out = append(out, labels.Label{Name: k, Value: v})
	}
	return labels.New(out...)
}

// iSorted sorts by label set and rejects duplicate label sets.
func iSorted(v promql.Vector) (promql.Vector, error) {
	out := append(promql.Vector(nil), v...)
	sort.SliceStable(out, func(i, j int) bool { return labels.Compare(out[i].Metric, out[j].Metric) < 0 })
	seen := map[string]bool{}
	for _, s := range out {
		k := s.Metric.String()
		if seen[k] {
			return nil, promql.ErrDuplicateLabelset
		}
		seen[k] = true
	}
	if out == nil {
		out = promql.Vector{}
	}
	return out, nil
}

func iVectorScalarBinop(b *promql.Binary, v promql.Vector, s float64, scalarLeft bool) (promql.Vector, error) {
	var out promql.Vector
	for _, smp := range v {
		lf, rf := smp.V, s
		if scalarLeft {
			lf, rf = rf, lf
		}
		f, keep := iElem(b.Op, lf, rf)
		if iIsComparison(b.Op) && scalarLeft {
			f = rf // a filter always returns the vector element's value
		}
		if b.Bool {
			f, keep = b2f(keep), true
		}
		if !keep {
			continue
		}
		m := lmap(smp.Metric)
		if !iIsComparison(b.Op) || b.Bool {
			delete(m, labels.MetricName)
		}
		out = append(out, promql.Sample{Metric: mlabels(m), V: f})
	}
	return iSorted(out)
}

// iMatchLabels is labels.MatchLabels: with on, the listed labels; with
// ignoring, everything except the listed labels and the metric name.
func iMatchLabels(ls labels.Labels, on bool, names []string) labels.Labels {
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	m := map[string]string{}
	for _, l := range ls {
		if set[l.Name] == on && (on || l.Name != labels.MetricName) {
			m[l.Name] = l.Value
		}
	}
	return mlabels(m)
}

func iVectorBinop(b *promql.Binary, lhs, rhs promql.Vector) (promql.Vector, error) {
	sig := func(ls labels.Labels) string { return iMatchLabels(ls, b.On, b.Labels).String() }
	switch b.Op {
	case "and", "unless":
		right := map[string]bool{}
		for _, s := range rhs {
			right[sig(s.Metric)] = true
		}
		var out promql.Vector
		for _, s := range lhs {
			if right[sig(s.Metric)] == (b.Op == "and") {
				out = append(out, s)
			}
		}
		return iSorted(out)
	case "or":
		left := map[string]bool{}
		for _, s := range lhs {
			left[sig(s.Metric)] = true
		}
		out := append(promql.Vector(nil), lhs...)
		for _, s := range rhs {
			if !left[sig(s.Metric)] {
				out = append(out, s)
			}
		}
		return iSorted(out)
	}
	oneToMany := b.Group == "right"
	if oneToMany {
		lhs, rhs = rhs, lhs
	}
	rightSigs := map[string]promql.Sample{}
	for _, rs := range rhs {
		k := sig(rs.Metric)
		if dup, found := rightSigs[k]; found {
			side := "right-hand side"
			if oneToMany {
				side = "left-hand side"
			}
			return nil, fmt.Errorf("found duplicate series for the match group %s on the %s of the operation: [%s, %s];%w",
				iMatchLabels(rs.Metric, b.On, b.Labels), side, rs.Metric, dup.Metric, promql.ErrManyToMany)
		}
		rightSigs[k] = rs
	}
	matched := map[string]map[string]bool{}
	var out promql.Vector
	for _, ls := range lhs {
		k := sig(ls.Metric)
		rs, found := rightSigs[k]
		if !found {
			continue
		}
		fl, fr := ls.V, rs.V
		if oneToMany {
			fl, fr = fr, fl
		}
		f, keep := iElem(b.Op, fl, fr)
		if b.Bool {
			f = b2f(keep)
		} else if !keep {
			continue
		}
		// resultMetric
		m := lmap(ls.Metric)
		if !iIsComparison(b.Op) {
			delete(m, labels.MetricName)
		}
		if b.Group == "" {
			if b.On {
				keepSet := map[string]bool{}
				for _, n := range b.Labels {
					keepSet[n] = true
				}
				for n := range m {
					if !keepSet[n] {
						delete(m, n)
					}
				}
			} else {
				for _, n := range b.Labels {
					delete(m, n)
				}
			}
		}
		for _, n := range b.Include {
			if v := rs.Metric.Get(n); v != "" {
				m[n] = v
			} else {
				delete(m, n)
			}
		}
		if b.Bool {
			delete(m, labels.MetricName)
		}
		metric := mlabels(m)
		ins, exists := matched[k]
		if b.Group == "" {
			if exists {
				return nil, promql.ErrNeedGroup
			}
			matched[k] = nil
		} else {
			if !exists {
				ins = map[string]bool{}
				matched[k] = ins
			} else if ins[metric.String()] {
				return nil, promql.ErrGroupNotUnique
			}
			ins[metric.String()] = true
		}
		out = append(out, promql.Sample{Metric: metric, V: f})
	}
	return iSorted(out)
}

// iGroup is the grouping key of an aggregation.
func iGroup(a *promql.Aggregate, ls labels.Labels) labels.Labels {
	if a.Without {
		return iMatchLabels(ls, false, a.Grouping)
	}
	return iMatchLabels(ls, true, a.Grouping)
}

func iQuantile(q float64, vals []float64) float64 {
	if len(vals) == 0 || math.IsNaN(q) {
		return math.NaN()
	}
	if q < 0 {
		return math.Inf(-1)
	}
	if q > 1 {
		return math.Inf(1)
	}
	v := append([]float64(nil), vals...)
	// NaN sorts first, as in Prometheus's vectorByValueHeap.Less.
	sort.SliceStable(v, func(i, j int) bool {
		if math.IsNaN(v[i]) {
			return !math.IsNaN(v[j])
		}
		return v[i] < v[j]
	})
	n := float64(len(v))
	rank := float64(q * (n - 1)) // rounded here so arm64 cannot fuse it into a later subtraction
	lo := math.Max(0, math.Floor(rank))
	hi := math.Min(n-1, lo+1)
	w := rank - math.Floor(rank)
	return float64(v[int(lo)]*(1-w)) + float64(v[int(hi)]*w)
}

func iAggregate(a *promql.Aggregate, in promql.Vector, param float64) (promql.Vector, error) {
	in, err := iSorted(in) // ties go to the lower label set
	if err != nil {
		return nil, err
	}
	if a.Op == "topk" || a.Op == "bottomk" {
		// convertibleToInt64 in Prometheus.
		if !(param <= 9223372036854774784 && param >= -9223372036854775808) {
			return nil, fmt.Errorf("Scalar value %v overflows int64", param)
		}
	}
	var keys []string
	groups := map[string][]promql.Sample{}
	glabels := map[string]labels.Labels{}
	for _, s := range in {
		g := iGroup(a, s.Metric)
		k := g.String()
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
			glabels[k] = g
		}
		groups[k] = append(groups[k], s)
	}
	var out promql.Vector
	for _, k := range keys {
		ms := groups[k]
		switch a.Op {
		case "quantile":
			vals := make([]float64, len(ms))
			for i, s := range ms {
				vals[i] = s.V
			}
			out = append(out, promql.Sample{Metric: glabels[k], V: iQuantile(param, vals)})
		case "topk", "bottomk":
			n := int64(param)
			if n > int64(len(ms)) {
				n = int64(len(ms))
			}
			better := func(x, y float64) bool {
				if math.IsNaN(x) {
					return false
				}
				if math.IsNaN(y) {
					return true
				}
				if a.Op == "topk" {
					return x > y
				}
				return x < y
			}
			used := make([]bool, len(ms))
			for c := int64(0); c < n; c++ {
				best := -1
				for i := range ms {
					if !used[i] && (best < 0 || better(ms[i].V, ms[best].V)) {
						best = i
					}
				}
				used[best] = true
				out = append(out, ms[best])
			}
		default:
			panic(a.Op)
		}
	}
	return iSorted(out)
}

type iBucket struct{ upper, count float64 }

// iAlmostEqual is Prometheus's util/almost.Equal.
func iAlmostEqual(a, b, eps float64) bool {
	if math.IsNaN(a) && math.IsNaN(b) {
		return true
	}
	if a == b {
		return true
	}
	minNormal := math.Float64frombits(0x0010000000000000)
	absSum := math.Abs(a) + math.Abs(b)
	diff := math.Abs(a - b)
	if a == 0 || b == 0 || absSum < minNormal {
		return diff < eps*minNormal
	}
	return diff/math.Min(absSum, math.MaxFloat64) < eps
}

// iBucketQuantile is Prometheus's BucketQuantile for classic buckets.
func iBucketQuantile(q float64, bs []iBucket) float64 {
	if math.IsNaN(q) {
		return math.NaN()
	}
	if q < 0 {
		return math.Inf(-1)
	}
	if q > 1 {
		return math.Inf(1)
	}
	bs = append([]iBucket(nil), bs...)
	sort.SliceStable(bs, func(i, j int) bool { return bs[i].upper < bs[j].upper })
	if !math.IsInf(bs[len(bs)-1].upper, 1) {
		return math.NaN()
	}
	// coalesceBuckets
	var co []iBucket
	for _, b := range bs {
		if len(co) > 0 && co[len(co)-1].upper == b.upper {
			co[len(co)-1].count += b.count
		} else {
			co = append(co, b)
		}
	}
	bs = co
	// ensureMonotonicAndIgnoreSmallDeltas with tolerance 1e-12
	prev := bs[0].count
	for i := 1; i < len(bs); i++ {
		cur := bs[i].count
		if cur == prev {
			continue
		}
		if iAlmostEqual(prev, cur, 1e-12) {
			bs[i].count = prev
			continue
		}
		if cur < prev {
			bs[i].count = prev
			continue
		}
		prev = cur
	}
	if len(bs) < 2 {
		return math.NaN()
	}
	obs := bs[len(bs)-1].count
	if obs == 0 {
		return math.NaN()
	}
	rank := float64(q * obs)
	// Binary search as in Prometheus (sort.Search), which matters when a
	// NaN count breaks monotonicity.
	b, hi := 0, len(bs)-1
	for b < hi {
		h := int(uint(b+hi) >> 1)
		if !(bs[h].count >= rank) {
			b = h + 1
		} else {
			hi = h
		}
	}
	if b == len(bs)-1 {
		return bs[len(bs)-2].upper
	}
	if b == 0 && bs[0].upper <= 0 {
		return bs[0].upper
	}
	start, end, count := 0.0, bs[b].upper, bs[b].count
	if b > 0 {
		start = bs[b-1].upper
		count -= bs[b-1].count
		rank -= bs[b-1].count
	}
	return start + float64((end-start)*(rank/count))
}

func iHistogramQuantile(q float64, in promql.Vector) (promql.Vector, error) {
	var keys []string
	groups := map[string][]iBucket{}
	glabels := map[string]labels.Labels{}
	for _, s := range in {
		ub, err := strconv.ParseFloat(s.Metric.Get("le"), 64)
		if err != nil {
			continue
		}
		m := lmap(s.Metric)
		delete(m, "le")
		delete(m, labels.MetricName)
		g := mlabels(m)
		k := g.String()
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
			glabels[k] = g
		}
		groups[k] = append(groups[k], iBucket{ub, s.V})
	}
	var out promql.Vector
	for _, k := range keys {
		out = append(out, promql.Sample{Metric: glabels[k], V: iBucketQuantile(q, groups[k])})
	}
	return iSorted(out)
}

func iMath(fn string, in promql.Vector, args []float64) (promql.Vector, error) {
	if fn == "clamp" && args[1] < args[0] {
		return promql.Vector{}, nil
	}
	var out promql.Vector
	for _, s := range in {
		var v float64
		switch fn {
		case "abs":
			v = math.Abs(s.V)
		case "ceil":
			v = math.Ceil(s.V)
		case "floor":
			v = math.Floor(s.V)
		case "sqrt":
			v = math.Sqrt(s.V)
		case "clamp_min":
			v = math.Max(args[0], s.V)
		case "clamp_max":
			v = math.Min(args[0], s.V)
		case "clamp":
			v = math.Max(args[0], math.Min(args[1], s.V))
		}
		m := lmap(s.Metric)
		delete(m, labels.MetricName)
		out = append(out, promql.Sample{Metric: mlabels(m), V: v})
	}
	return iSorted(out)
}

// kernelQuery adds the shapes the kernels need to Query's: vector
// matching with on/ignoring and group modifiers (including the error
// cases), filters and bool, topk/bottomk/quantile with odd parameters,
// and histogram_quantile over broken bucket sets.
func kernelQuery(r *rand.Rand, depth int) string {
	pick := func(xs ...string) string { return xs[r.Intn(len(xs))] }
	sub := func() string { return Query(r, depth-1) }
	if depth <= 0 {
		return Query(r, 0)
	}
	switch r.Intn(9) {
	case 0:
		return Query(r, depth)
	case 1: // vector matching
		lhs := pick("requests_total", "temperature", "latency_bucket", "rate(requests_total[5m])",
			"sum by (job) (requests_total)", `{__name__=~"requests_total|temperature"}`, "("+sub()+")")
		rhs := pick("requests_total", "temperature", "latency_bucket", "max by (job, inst) (temperature)",
			"sum by (job) (requests_total)", "count by (job, inst, le) (latency_bucket)", "("+sub()+")")
		op := pick("+", "-", "*", "/", "%", "^", ">", "<", "==", "!=", ">=", "<=", "> bool", "== bool", "and", "or", "unless")
		mod := pick("", " on (job, inst)", " on (job)", " on ()", " ignoring (inst)", " ignoring (le)", " on (job, inst, le)")
		grp := ""
		setOp := op == "and" || op == "or" || op == "unless"
		if !setOp && mod != "" && r.Intn(2) == 0 {
			grp = pick(" group_left", " group_right", " group_left (le)", " group_right (le)", " group_left (job)", " group_left (__name__)")
			if strings.Contains(mod, "on (") && strings.Contains(grp, "(") {
				for _, l := range []string{"le", "job", "__name__"} {
					if strings.Contains(mod, l) && strings.Contains(grp, "("+l+")") {
						grp = strings.Replace(grp, " ("+l+")", "", 1)
					}
				}
			}
		}
		return lhs + " " + op + mod + grp + " " + rhs
	case 2: // topk/bottomk with ties, NaN and odd k
		op := pick("topk", "bottomk")
		k := pick("0", "1", "1.5", "2", "3", "100", "-1", "NaN", "2^70", "scalar(count(temperature) - 4)")
		in := pick("requests_total % 3", "temperature", "floor(temperature / 10)", "requests_total % 0",
			"latency_bucket", "temperature / 0 * 0 or requests_total", "("+sub()+")")
		g := pick("", " by (job)", " without (inst)", " by (le)")
		return op + g + " (" + k + ", " + in + ")"
	case 3: // quantile with odd phi
		q := pick("-0.5", "0", "0.25", "0.5", "1", "1.5", "NaN", "scalar(min(temperature)) / 100")
		in := pick("temperature", "requests_total % 0", "temperature / 0", "latency_bucket", "("+sub()+")")
		g := pick("", " by (job)", " without (inst, le)", " by (le)")
		return "quantile" + g + " (" + q + ", " + in + ")"
	case 4: // histogram_quantile on broken bucket sets
		q := pick("-1", "0", "0.25", "0.5", "0.99", "1", "2", "NaN")
		in := pick(`latency_bucket{le!="+Inf"}`, "latency_bucket % 7", "latency_bucket * 0",
			`latency_bucket{le="+Inf"}`, "latency_bucket / 0", `latency_bucket{le=~"0.1|\\+Inf"}`,
			"rate(latency_bucket[1m])", "irate(latency_bucket[2m])", "sum by (le) (latency_bucket)",
			"latency_bucket - on (job, inst) group_left max by (job, inst) (latency_bucket) / 2",
			"-latency_bucket", "latency_bucket")
		return "histogram_quantile(" + q + ", " + in + ")"
	case 5: // scalar/vector and scalar/scalar
		op := pick("+", "-", "*", "/", "%", "^", "> bool", "< bool", "== bool", "!= bool", ">", "<", "==", ">=")
		if r.Intn(3) == 0 {
			return "vector(" + pick("1", "time()", "NaN", "-0") + " " + strings.Replace(op, ">", "> bool", 1) + " " + pick("2", "Inf", "time() % 3") + ")"
		}
		if r.Intn(2) == 0 {
			return pick("0", "1", "3", "NaN", "Inf", "-Inf") + " " + op + " (" + sub() + ")"
		}
		return "(" + sub() + ") " + op + " " + pick("0", "1", "3", "NaN", "Inf", "-Inf")
	case 6:
		f := pick("abs(%s)", "ceil(%s)", "floor(%s)", "sqrt(%s)", "clamp(%s, 10, 5)", "clamp(%s, -Inf, 40)",
			"clamp_max(%s, NaN)", "clamp_min(%s, 45)", "-(%s)")
		return fmt.Sprintf(f, sub())
	case 7: // label set collisions after dropping the metric name
		return pick(`{__name__=~"requests_total|temperature"} * 2`, `{__name__=~"requests_total|temperature"} > 2`,
			`abs({__name__=~"requests_total|temperature"})`, `{__name__=~"requests_total|temperature"} > bool 2`,
			`-{__name__=~"requests_total|temperature"}`, `{__name__=~"requests_total|temperature"} * on (job, inst) group_left temperature`)
	default:
		return kernelQuery(r, depth-1)
	}
}

// TestDifferentialIndependentKernels compares the engine with the
// reference using independent kernels, over the generator of
// TestDifferential and over kernelQuery's shapes.
func TestDifferentialIndependentKernels(t *testing.T) {
	queries := 2000
	if testing.Short() {
		queries = 400
	}
	db, plain := load(t, 7, 700)
	refEval := &Evaluator{Data: plain.Series, Kernels: independentKernels()}
	eng := &promql.Engine{}
	t0 := plain.Series[0].Samples[0].T
	span := int64(700 * 15000)
	r := rand.New(rand.NewSource(23))
	nonEmpty, errs, skipped := 0, 0, 0
	for i := 0; i < queries; i++ {
		var q string
		if i%3 == 0 {
			q = Query(r, r.Intn(3))
		} else {
			q = kernelQuery(r, 1+r.Intn(2))
		}
		expr, err := promql.Parse(q)
		if err != nil {
			skipped++ // a few generated shapes are invalid on purpose (e.g. on/group label overlap)
			continue
		}
		start := t0 - 600000 + r.Int63n(span)
		end := start + r.Int63n(2*3600*1000)
		step := []int64{15000, 60000, 97000, 300000}[r.Intn(4)]
		got, gerr := eng.Range(db, expr, start, end, step)
		want, werr := refEval.Range(expr, start, end, step)
		if (gerr != nil) != (werr != nil) || (gerr != nil && gerr.Error() != werr.Error()) {
			t.Fatalf("%s [%d..%d step %d]: engine error %v, reference error %v", q, start, end, step, gerr, werr)
		}
		if gerr != nil {
			errs++
			continue
		}
		if msg := sameMatrix(got, want); msg != "" {
			t.Fatalf("%s [%d..%d step %d]: %s", q, start, end, step, msg)
		}
		if len(got) > 0 {
			nonEmpty++
		}
	}
	t.Logf("%d queries: %d rejected by the parser, %d with results, %d errors in both", queries, skipped, nonEmpty, errs)
	if nonEmpty < queries/3 {
		t.Fatalf("too few queries returned data (%d)", nonEmpty)
	}
}

// Hand-checked cases for the independent kernels themselves, so the
// differential test does not compare two copies of one mistake.
func TestIndependentKernelsKnownValues(t *testing.T) {
	bq := func(q float64, bs ...float64) float64 {
		var b []iBucket
		for i := 0; i < len(bs); i += 2 {
			b = append(b, iBucket{bs[i], bs[i+1]})
		}
		return iBucketQuantile(q, b)
	}
	inf := math.Inf(1)
	cases := []struct {
		name      string
		got, want float64
	}{
		{"median inside first bucket", bq(0.5, 1, 10, 2, 20, inf, 20), 1},
		{"interpolated", bq(0.75, 1, 10, 2, 20, inf, 20), 1.5},
		{"rank in +Inf bucket gives the highest finite bound", bq(0.99, 1, 10, 2, 20, inf, 30), 2},
		{"no +Inf bucket", bq(0.5, 1, 10, 2, 20), math.NaN()},
		{"only +Inf", bq(0.5, inf, 10), math.NaN()},
		{"zero observations", bq(0.5, 1, 0, inf, 0), math.NaN()},
		{"negative first bound", bq(0.1, -1, 10, 2, 20, inf, 20), -1},
		{"non-monotonic forced up", bq(0.75, 1, 10, 2, 5, 4, 20, inf, 20), 3},
		{"phi below zero", bq(-0.1, 1, 1, inf, 1), math.Inf(-1)},
		{"phi above one", bq(1.1, 1, 1, inf, 1), inf},
		{"tiny float noise ignored", bq(1, 1, 10, 2, 10*(1+1e-15), inf, 10*(1+1e-15)), 1},
		{"quantile of 1..4 at 0.5", iQuantile(0.5, []float64{4, 1, 3, 2}), 2.5},
		{"quantile with NaN sorts NaN first", iQuantile(1, []float64{math.NaN(), 1}), 1},
	}
	for _, c := range cases {
		if !(c.got == c.want || (math.IsNaN(c.got) && math.IsNaN(c.want))) {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
}

// TestKernelsRandomized feeds random vectors (NaN, ±Inf, ties, float
// noise, odd le values, missing labels) straight into the engine's kernels
// and the independent ones and requires identical results or errors.
func TestKernelsRandomized(t *testing.T) {
	r := rand.New(rand.NewSource(99))
	pick := func(xs ...string) string { return xs[r.Intn(len(xs))] }
	value := func() float64 {
		switch r.Intn(12) {
		case 0:
			return math.NaN()
		case 1:
			return math.Inf(1)
		case 2:
			return math.Inf(-1)
		case 3:
			return 0
		case 4:
			return 1 + 1e-15
		case 5:
			return -1
		default:
			return float64(r.Intn(6))
		}
	}
	vector := func(withLe bool) promql.Vector {
		seen := map[string]bool{}
		var v promql.Vector
		for i := r.Intn(9); i > 0; i-- {
			kv := []string{"__name__", pick("a", "b", ""), "job", pick("x", "y", ""), "inst", pick("1", "2", "")}
			if withLe {
				kv = append(kv, "le", pick("0.1", "1", "1.0", "2", "+Inf", "+Inf", "-1", "bad", ""))
			}
			ls := labels.FromStrings(kv...)
			if len(ls) == 0 || seen[ls.String()] {
				continue
			}
			seen[ls.String()] = true
			v = append(v, promql.Sample{Metric: ls, V: value()})
		}
		s, _ := promql.SortVector(v)
		return s
	}
	same := func(what string, a promql.Vector, aerr error, b promql.Vector, berr error) {
		t.Helper()
		if (aerr != nil) != (berr != nil) || (aerr != nil && aerr.Error() != berr.Error()) {
			t.Fatalf("%s: engine error %v, independent error %v", what, aerr, berr)
		}
		if len(a) != len(b) {
			t.Fatalf("%s: engine %v, independent %v", what, a, b)
		}
		for i := range a {
			if !labels.Equal(a[i].Metric, b[i].Metric) ||
				(math.Float64bits(a[i].V) != math.Float64bits(b[i].V) && !(math.IsNaN(a[i].V) && math.IsNaN(b[i].V))) {
				t.Fatalf("%s: engine %v, independent %v", what, a, b)
			}
		}
	}
	names := []string{"__name__", "job", "inst", "le"}
	subset := func() []string {
		var out []string
		for _, n := range names {
			if r.Intn(3) == 0 {
				out = append(out, n)
			}
		}
		if out == nil {
			out = []string{}
		}
		return out
	}
	n := 200000
	if testing.Short() {
		n = 40000
	}
	for i := 0; i < n; i++ {
		switch r.Intn(3) {
		case 0:
			q := []float64{math.NaN(), -0.5, 0, 0.1, 0.5, 0.9, 1, 1.5}[r.Intn(8)]
			in := vector(true)
			a, aerr := promql.HistogramQuantileStep(q, append(promql.Vector(nil), in...))
			b, berr := iHistogramQuantile(q, in)
			same(fmt.Sprintf("histogram_quantile(%v, %v)", q, in), a, aerr, b, berr)
		case 1:
			agg := &promql.Aggregate{Op: pick("topk", "bottomk", "quantile"), Grouping: subset()}
			if r.Intn(2) == 0 {
				agg.Without = true
			} else {
				agg.By = true
			}
			p := []float64{math.NaN(), math.Inf(1), -1, 0, 0.5, 1, 1.5, 2, 3, 1e300}[r.Intn(10)]
			in := vector(r.Intn(2) == 0)
			a, aerr := promql.AggregateStep(agg, append(promql.Vector(nil), in...), p)
			b, berr := iAggregate(agg, in, p)
			same(fmt.Sprintf("%s(%v, %v) %v", agg, p, in, agg.Grouping), a, aerr, b, berr)
		default:
			b := &promql.Binary{Op: pick("+", "-", "*", "/", "%", "^", "==", "!=", ">", "<", ">=", "<=", "and", "or", "unless")}
			if iIsComparison(b.Op) && r.Intn(2) == 0 {
				b.Bool = true
			}
			if r.Intn(3) > 0 {
				b.On = r.Intn(2) == 0
				b.Ignoring = !b.On
				b.Labels = subset()
				set := b.Op == "and" || b.Op == "or" || b.Op == "unless"
				if !set && r.Intn(2) == 0 {
					b.Group = pick("left", "right")
					for _, n := range subset() {
						clash := false
						for _, m := range b.Labels {
							clash = clash || (b.On && m == n)
						}
						if !clash {
							b.Include = append(b.Include, n)
						}
					}
				}
			}
			l, rr := vector(r.Intn(2) == 0), vector(r.Intn(2) == 0)
			a, aerr := promql.VectorBinop(b, append(promql.Vector(nil), l...), append(promql.Vector(nil), rr...))
			c, cerr := iVectorBinop(b, l, rr)
			same(fmt.Sprintf("%v %s %+v %v", l, b.Op, *b, rr), a, aerr, c, cerr)
			if b.Op != "and" && b.Op != "or" && b.Op != "unless" && !b.On && !b.Ignoring {
				s := value()
				left := r.Intn(2) == 0
				a, aerr = promql.VectorScalarBinop(b, append(promql.Vector(nil), l...), s, left)
				c, cerr = iVectorScalarBinop(b, l, s, left)
				same(fmt.Sprintf("%v %s %v (scalar left %v)", l, b.Op, s, left), a, aerr, c, cerr)
			}
		}
	}
}
