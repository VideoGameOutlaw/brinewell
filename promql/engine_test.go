package promql

import (
	"math"
	"strings"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
)

const minute = 60 * 1000

// load adds samples start, start+inc, ... every interval from t=0, like
// the "a+bxN" notation of Prometheus's test files.
func load(st *storage.SliceStore, series string, interval int64, start, inc float64, n int, t0 int64) {
	e, err := Parse(series)
	if err != nil {
		panic(err)
	}
	var ls []labels.Label
	for _, m := range e.(*VectorSelector).Matchers {
		ls = append(ls, labels.Label{Name: m.Name, Value: m.Value})
	}
	for i := 0; i <= n; i++ {
		st.Add(labels.New(ls...), t0+int64(i)*interval, start+inc*float64(i))
	}
}

func instant(t *testing.T, st storage.Queryable, q string, at int64) map[string]float64 {
	t.Helper()
	e, err := Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	v, err := (&Engine{}).Instant(st, e, at)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	out := map[string]float64{}
	switch v := v.(type) {
	case Vector:
		for _, s := range v {
			out[s.Metric.String()] = s.V
		}
	case Scalar:
		out["scalar"] = v.V
	}
	return out
}

func expect(t *testing.T, st storage.Queryable, q string, at int64, want map[string]float64) {
	t.Helper()
	got := instant(t, st, q, at)
	if len(got) != len(want) {
		t.Errorf("%s @%d: got %v want %v", q, at, got, want)
		return
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok || (g != w && !(math.IsNaN(g) && math.IsNaN(w)) && math.Abs(g-w) > 1e-12*math.Abs(w)) {
			t.Errorf("%s @%d: %s = %v, want %v (all: %v)", q, at, k, g, w, got)
		}
	}
}

// The counter cases follow Prometheus's functions.test, with the
// left-open (t - range, t] windows of Prometheus 3.
func TestRateIncrease(t *testing.T) {
	st := &storage.SliceStore{}
	load(st, `http_requests{path="/foo"}`, 5*minute, 0, 10, 10, 0)
	for i, v := range []float64{0, 10, 20, 30, 40, 50, 0, 10, 20, 30, 40} {
		st.Add(labels.FromStrings("__name__", "http_requests", "path", "/bar"), int64(i)*5*minute, v)
	}
	load(st, `http_requests{path="/dings"}`, 5*minute, 10, 10, 10, 0)
	// foo: 10..100 in (0, 50m]: 90 over 45m, the start gap of 5m is under
	// 1.1 x 5m so it extrapolates fully: 90 * 50/45 = 100.
	// bar: 50-10 = 40... resets add 50: (40-10)+50 = 80, * 50/45.
	expect(t, st, `increase(http_requests[50m])`, 50*minute, map[string]float64{
		`{path="/foo"}`: 100, `{path="/bar"}`: 80 * 50.0 / 45, `{path="/dings"}`: 100,
	})
	expect(t, st, `rate(http_requests{path="/foo"}[50m])`, 50*minute, map[string]float64{`{path="/foo"}`: 100.0 / 3000})
	// A window that starts long before the first sample extrapolates by
	// half an interval only, and never below zero for counters:
	// foo in (−50m, 10m]: samples 0,10,20 at 0,5,10m. Zero point is at the
	// first sample, so nothing is added at the start.
	expect(t, st, `increase(http_requests{path="/foo"}[60m])`, 10*minute, map[string]float64{`{path="/foo"}`: 20})
	expect(t, st, `irate(http_requests[50m])`, 50*minute, map[string]float64{
		`{path="/foo"}`: 10.0 / 300, `{path="/bar"}`: 10.0 / 300, `{path="/dings"}`: 10.0 / 300,
	})
	expect(t, st, `irate(http_requests{path="/bar"}[50m])`, 30*minute, map[string]float64{`{path="/bar"}`: 0})
	// delta on a gauge: no counter handling, may be negative.
	g := &storage.SliceStore{}
	load(g, `temp`, minute, 10, -1, 10, 0)
	expect(t, g, `delta(temp[10m])`, 10*minute, map[string]float64{`{}`: -10})
}

func TestOverTimeAndStaleness(t *testing.T) {
	st := &storage.SliceStore{}
	ls := labels.FromStrings("__name__", "g")
	for i, v := range []float64{1, 4, 2, 8} {
		st.Add(ls, int64(i)*minute, v)
	}
	st.Add(ls, 4*minute, storage.Stale())
	st.Add(ls, 20*minute, 5)
	expect(t, st, `g`, 3*minute, map[string]float64{`g{}`: 8})
	expect(t, st, `g`, 4*minute, map[string]float64{}) // stale marker
	expect(t, st, `g`, 19*minute, map[string]float64{})
	expect(t, st, `g`, 25*minute-1, map[string]float64{`g{}`: 5})
	expect(t, st, `g`, 25*minute, map[string]float64{}) // 5m lookback is left-open
	expect(t, st, `avg_over_time(g[5m])`, 4*minute, map[string]float64{`{}`: 15.0 / 4})
	expect(t, st, `max_over_time(g[3m])`, 4*minute, map[string]float64{`{}`: 8})
	expect(t, st, `min_over_time(g[3m])`, 4*minute, map[string]float64{`{}`: 2})
	expect(t, st, `count_over_time(g[30m])`, 25*minute, map[string]float64{`{}`: 5})
	expect(t, st, `last_over_time(g[30m])`, 10*minute, map[string]float64{`g{}`: 8})
	expect(t, st, `quantile_over_time(0.5, g[5m])`, 4*minute, map[string]float64{`{}`: 3})
	expect(t, st, `stdvar_over_time(g[5m])`, 4*minute, map[string]float64{`{}`: 28.75 / 4})
	expect(t, st, `g offset 22m`, 25*minute, map[string]float64{`g{}`: 8})
	expect(t, st, `g @ 60`, 25*minute, map[string]float64{`g{}`: 4})
	expect(t, st, `sum_over_time(g[2m] @ 180 offset 1m)`, 25*minute, map[string]float64{`{}`: 6})
}

func TestAggregationAndMatching(t *testing.T) {
	st := &storage.SliceStore{}
	add := func(v float64, kv ...string) { st.Add(labels.FromStrings(kv...), 0, v) }
	add(1, "__name__", "req", "job", "api", "inst", "a")
	add(3, "__name__", "req", "job", "api", "inst", "b")
	add(10, "__name__", "req", "job", "db", "inst", "c")
	add(2, "__name__", "cap", "job", "api", "team", "red")
	add(5, "__name__", "cap", "job", "db", "team", "blue")
	expect(t, st, `sum by (job) (req)`, 0, map[string]float64{`{job="api"}`: 4, `{job="db"}`: 10})
	expect(t, st, `sum without (inst) (req)`, 0, map[string]float64{`{job="api"}`: 4, `{job="db"}`: 10})
	expect(t, st, `avg(req)`, 0, map[string]float64{`{}`: 14.0 / 3})
	expect(t, st, `count(req) by (job)`, 0, map[string]float64{`{job="api"}`: 2, `{job="db"}`: 1})
	expect(t, st, `max by (job) (req)`, 0, map[string]float64{`{job="api"}`: 3, `{job="db"}`: 10})
	expect(t, st, `topk(2, req)`, 0, map[string]float64{`req{inst="b", job="api"}`: 3, `req{inst="c", job="db"}`: 10})
	expect(t, st, `bottomk by (job) (1, req)`, 0, map[string]float64{`req{inst="a", job="api"}`: 1, `req{inst="c", job="db"}`: 10})
	expect(t, st, `quantile(0.5, req)`, 0, map[string]float64{`{}`: 3})
	expect(t, st, `req / on (job) group_left (team) cap`, 0, map[string]float64{
		`{inst="a", job="api", team="red"}`: 0.5, `{inst="b", job="api", team="red"}`: 1.5, `{inst="c", job="db", team="blue"}`: 2,
	})
	expect(t, st, `cap * on (job) group_right req`, 0, map[string]float64{
		`{inst="a", job="api"}`: 2, `{inst="b", job="api"}`: 6, `{inst="c", job="db"}`: 50,
	})
	expect(t, st, `sum by (job) (req) > on (job) cap`, 0, map[string]float64{`{job="api"}`: 4, `{job="db"}`: 10})
	expect(t, st, `sum by (job) (req) > bool on (job) cap`, 0, map[string]float64{`{job="api"}`: 1, `{job="db"}`: 1})
	expect(t, st, `req > 2`, 0, map[string]float64{`req{inst="b", job="api"}`: 3, `req{inst="c", job="db"}`: 10})
	expect(t, st, `2 < req`, 0, map[string]float64{`req{inst="b", job="api"}`: 3, `req{inst="c", job="db"}`: 10})
	expect(t, st, `req and on (job) cap > 3`, 0, map[string]float64{`req{inst="c", job="db"}`: 10})
	expect(t, st, `req unless on (job) cap > 3`, 0, map[string]float64{`req{inst="a", job="api"}`: 1, `req{inst="b", job="api"}`: 3})
	expect(t, st, `req{job="db"} or cap`, 0, map[string]float64{`req{inst="c", job="db"}`: 10, `cap{job="api", team="red"}`: 2, `cap{job="db", team="blue"}`: 5})
	expect(t, st, `req{job=~"ap"}`, 0, map[string]float64{})
	expect(t, st, `req{job=~"ap.*"}`, 0, map[string]float64{`req{inst="a", job="api"}`: 1, `req{inst="b", job="api"}`: 3})
	expect(t, st, `scalar(sum(req)) * 2 + time()`, 0, map[string]float64{"scalar": 28})
	for _, q := range []string{`req / on (job) cap`, `req + ignoring (inst, team) cap`} {
		e, _ := Parse(q)
		if _, err := (&Engine{}).Instant(st, e, 0); err == nil || !strings.Contains(err.Error(), "matching") {
			t.Errorf("%s: want a matching error, got %v", q, err)
		}
	}
	e, _ := Parse(`abs(req)`)
	if _, err := (&Engine{}).Instant(st, e, 0); err != nil {
		t.Errorf("abs keeps distinct labels apart: %v", err)
	}
	e, _ = Parse(`abs({__name__=~"req|cap", job="api", inst=""})`)
	if _, err := (&Engine{}).Instant(st, e, 0); err != nil {
		t.Errorf("unexpected: %v", err)
	}
}

func TestHistogramQuantile(t *testing.T) {
	st := &storage.SliceStore{}
	for _, b := range []struct {
		le string
		n  float64
	}{{"0.1", 10}, {"0.5", 20}, {"1", 30}, {"+Inf", 40}} {
		st.Add(labels.FromStrings("__name__", "h_bucket", "le", b.le, "job", "x"), 0, b.n)
	}
	for q, want := range map[string]float64{"0.25": 0.1, "0.5": 0.5, "0.6": 0.7, "0.9": 1, "0": 0, "1.5": math.Inf(1), "-1": math.Inf(-1)} {
		expect(t, st, `histogram_quantile(`+q+`, h_bucket)`, 0, map[string]float64{`{job="x"}`: want})
	}
}

func TestRangeQueryMatchesInstants(t *testing.T) {
	st := &storage.SliceStore{}
	load(st, `c{a="1"}`, 15000, 0, 7, 200, 0)
	load(st, `c{a="2"}`, 20000, 100, 3, 150, 5000)
	for _, q := range []string{`rate(c[1m])`, `sum(c)`, `c offset 1m`, `max_over_time(c[90s] @ 600)`, `c > 500`} {
		e, _ := Parse(q)
		m, err := (&Engine{}).Range(st, e, 0, 3000000, 37000)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range m {
			for _, p := range s.Points {
				got := instant(t, st, q, p.T)[s.Metric.String()]
				if math.Float64bits(got) != math.Float64bits(p.V) {
					t.Fatalf("%s at %d: range %v instant %v", q, p.T, p.V, got)
				}
			}
		}
	}
}
