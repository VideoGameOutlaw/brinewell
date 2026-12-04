package promql

import (
	"math"
	"strings"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
)

// Edge cases from a review against Prometheus's documented semantics.

func scalarOf(t *testing.T, q string) float64 {
	t.Helper()
	got := instant(t, &storage.SliceStore{}, q, 0)
	v, ok := got["scalar"]
	if !ok {
		t.Fatalf("%s: no scalar in %v", q, got)
	}
	return v
}

func TestNumberLiterals(t *testing.T) {
	for q, want := range map[string]float64{
		"0x1f": 31, "0X10": 16, "0xff + 1": 256, "1e3": 1000, "1E-2": 0.01, ".5": 0.5, "5.": 5,
		"010": 8, "08": 8, "0": 0, "Inf": math.Inf(1), "-inf": math.Inf(-1), "+Inf": math.Inf(1),
		"2 ^ 3 ^ 2": 512, "-2 ^ 2": -4, "2 * 3 ^ 2": 18, "1 - 2 - 3": -4, "2 ^ -1": 0.5, "- 1 + 2": 1,
		"7 % 4 * 2": 6, "1 + 2 > bool 2": 1, "1 > bool 0 + 2": 0,
	} {
		got := scalarOf(t, q)
		if got != want {
			t.Errorf("%s = %v, want %v", q, got, want)
		}
	}
	if v := scalarOf(t, "NaN"); !math.IsNaN(v) {
		t.Errorf("NaN = %v", v)
	}
	for _, bad := range []string{"0x", "0xg", "1e", "0b101", "1_000", "0x1.8", "1.2.3"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%s should not parse", bad)
		}
	}
}

func TestStringLiteralsAndUTF8(t *testing.T) {
	st := &storage.SliceStore{}
	for _, v := range []string{"é", "it's", `a\nb`, "a\nb", "A", "Zürich", "a\nc"} {
		st.Add(labels.FromStrings("__name__", "s", "v", v), 0, 1)
	}
	for q, want := range map[string]string{
		`s{v="\u00e9"}`:  `s{v="é"}`,
		`s{v='it\'s'}`:   `s{v="it's"}`,
		"s{v=`a\\nb`}":   `s{v="a\\nb"}`, // raw string: backslash and n
		`s{v="a\nb"}`:    `s{v="a\nb"}`,
		`s{v="\x41"}`:    `s{v="A"}`,
		`s{v="Zürich"}`:  `s{v="Zürich"}`,
		`s{v=~"Z.rich"}`: `s{v="Zürich"}`, // . matches one code point
		`s{v=~"a.c"}`:    `s{v="a\nc"}`,   // . matches a newline, as Prometheus's (?s)
	} {
		got := instant(t, st, q, 0)
		if len(got) != 1 {
			t.Errorf("%s: got %v, want only %s", q, got, want)
			continue
		}
		if _, ok := got[want]; !ok {
			t.Errorf("%s: got %v, want %s", q, got, want)
		}
	}
	// UTF-8 label names need Prometheus 3's quoted syntax, which is not
	// supported: they must be rejected, not misread.
	if _, err := Parse(`s{café="x"}`); err == nil {
		t.Error("unquoted UTF-8 label name should not parse")
	}
}

func TestRegexAnchoringAndEmptyMatchers(t *testing.T) {
	st := &storage.SliceStore{}
	for _, v := range []string{"a", "b", "ab", "xa"} {
		st.Add(labels.FromStrings("__name__", "m", "k", v), 0, 1)
	}
	got := instant(t, st, `m{k=~"a|b"}`, 0)
	if len(got) != 2 || got[`m{k="a"}`] != 1 || got[`m{k="b"}`] != 1 {
		t.Errorf(`=~"a|b" must match exactly a and b: %v`, got)
	}
	got = instant(t, st, `m{k!~"a|b"}`, 0)
	if len(got) != 2 || got[`m{k="ab"}`] != 1 || got[`m{k="xa"}`] != 1 {
		t.Errorf(`!~"a|b": %v`, got)
	}
	for _, q := range []string{`{job=~".*"}`, `{job=""}`, `{job!="x"}`, `{job=~"x|"}`, `{}`, `{job!~".+"}`} {
		_, err := Parse(q)
		if err == nil || !strings.Contains(err.Error(), "at least one non-empty matcher") {
			t.Errorf("%s: want the empty-matcher error, got %v", q, err)
		}
	}
	for _, q := range []string{`m{job=~".*"}`, `{k=~".+"}`, `{k=~"a|", k!=""}`} {
		if _, err := Parse(q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestStalenessLookbackOffsetAt(t *testing.T) {
	st := &storage.SliceStore{}
	ls := labels.FromStrings("__name__", "g")
	for i := 0; i <= 4; i++ { // 0..60 s every 15 s, then the series stops
		st.Add(ls, int64(i)*15000, float64(i))
	}
	// A series that just stops is visible for 5 minutes after its last
	// sample (window (t-5m, t]), then gone.
	expect(t, st, `g`, 60000+5*minute-1, map[string]float64{`g{}`: 4})
	expect(t, st, `g`, 60000+5*minute, map[string]float64{})
	// An explicit staleness marker hides it at once.
	ls2 := labels.FromStrings("__name__", "h")
	st.Add(ls2, 0, 1)
	st.Add(ls2, 30000, storage.Stale())
	expect(t, st, `h`, 29999, map[string]float64{`h{}`: 1})
	expect(t, st, `h`, 30000, map[string]float64{})
	expect(t, st, `count_over_time(h[1m])`, 30000, map[string]float64{`{}`: 1}) // markers are not samples
	// Negative offset looks forward.
	expect(t, st, `g offset -1m`, 0, map[string]float64{`g{}`: 4})
	expect(t, st, `g offset -30s`, 0, map[string]float64{`g{}`: 2})
	// Range windows are (t-range, t]: a sample exactly at t-range is out.
	expect(t, st, `count_over_time(g[30s])`, 60000, map[string]float64{`{}`: 2})
	expect(t, st, `count_over_time(g[30001ms])`, 60000, map[string]float64{`{}`: 3})

	// @ start() / @ end() in a range query: every step reads the same time.
	e, _ := Parse(`g @ end()`)
	m, err := (&Engine{}).Range(st, e, 0, 45000, 15000)
	if err != nil || len(m) != 1 || len(m[0].Points) != 4 {
		t.Fatalf("g @ end(): %v %v", m, err)
	}
	for _, p := range m[0].Points {
		if p.V != 3 {
			t.Fatalf("g @ end() over [0, 45s]: %v", m[0].Points)
		}
	}
	e, _ = Parse(`g @ start()`)
	m, _ = (&Engine{}).Range(st, e, 15000, 60000, 15000)
	for _, p := range m[0].Points {
		if p.V != 1 {
			t.Fatalf("g @ start() over [15s, 60s]: %v", m[0].Points)
		}
	}
}

func TestRateEdgeCases(t *testing.T) {
	st := &storage.SliceStore{}
	one := labels.FromStrings("__name__", "one")
	st.Add(one, 10000, 5)
	expect(t, st, `rate(one[1m])`, 30000, map[string]float64{})
	expect(t, st, `irate(one[1m])`, 30000, map[string]float64{})
	expect(t, st, `increase(one[1m])`, 30000, map[string]float64{})
	// irate across a reset uses the post-reset value as the increase.
	c := labels.FromStrings("__name__", "c")
	for i, v := range []float64{10, 20, 5} {
		st.Add(c, int64(i)*15000, v)
	}
	expect(t, st, `irate(c[1m])`, 30000, map[string]float64{`{}`: 5.0 / 15})
	// A counter that starts inside the window, at a small value. Window
	// (0, 60s], samples at 20..60 s: 7, 17, 27, 37, 47 (increase 40 over
	// 40 s, average interval 10 s). The gap to the start (20 s) is beyond
	// 1.1 intervals, so Prometheus extrapolates half an interval (5 s),
	// and the zero point (7 s back) does not lengthen that: 40 * 45/40.
	z := labels.FromStrings("__name__", "z")
	for i, v := range []float64{7, 17, 27, 37, 47} {
		st.Add(z, 20000+int64(i)*10000, v)
	}
	expect(t, st, `increase(z[1m])`, 60000, map[string]float64{`{}`: 45})
	// The zero point does cut the extrapolation when it is closer than
	// half an interval: first value 2 -> zero point 2 s back.
	y := labels.FromStrings("__name__", "y")
	for i, v := range []float64{2, 12, 22, 32, 42} {
		st.Add(y, 20000+int64(i)*10000, v)
	}
	expect(t, st, `increase(y[1m])`, 60000, map[string]float64{`{}`: 40 * 42.0 / 40})
}

func TestTopkParameterErrors(t *testing.T) {
	st := &storage.SliceStore{}
	st.Add(labels.FromStrings("__name__", "x", "a", "1"), 0, 1)
	for _, q := range []string{`topk(NaN, x)`, `bottomk(2^70, x)`, `topk(-Inf, x)`} {
		e, _ := Parse(q)
		_, err := (&Engine{}).Instant(st, e, 0)
		if err == nil || !strings.Contains(err.Error(), "overflows int64") {
			t.Errorf("%s: want an overflow error as in Prometheus, got %v", q, err)
		}
	}
	expect(t, st, `topk(0, x)`, 0, map[string]float64{})
	expect(t, st, `topk(1.9, x)`, 0, map[string]float64{`x{a="1"}`: 1})
}

func TestVectorMatchingErrorText(t *testing.T) {
	st := &storage.SliceStore{}
	st.Add(labels.FromStrings("__name__", "a", "job", "x", "i", "1"), 0, 1)
	st.Add(labels.FromStrings("__name__", "b", "job", "x", "i", "1"), 0, 1)
	st.Add(labels.FromStrings("__name__", "b", "job", "x", "i", "2"), 0, 1)
	e, _ := Parse(`a * on (job) group_left b`)
	_, err := (&Engine{}).Instant(st, e, 0)
	if err == nil || !strings.Contains(err.Error(), `found duplicate series for the match group {job="x"} on the right-hand side`) ||
		!strings.Contains(err.Error(), "many-to-many matching not allowed") {
		t.Errorf("got %v", err)
	}
	// Comparisons filter before the one-to-one check, as in Prometheus.
	st.Add(labels.FromStrings("__name__", "a", "job", "x", "i", "3"), 0, 5)
	// (one-to-one matching with on keeps only the on labels).
	expect(t, st, `a > on (job) b{i="1"}`, 0, map[string]float64{`{job="x"}`: 5})
	// bool drops the metric name even when group_left copies __name__.
	expect(t, st, `a{i="1"} == bool on (job, i) group_left (__name__) b`, 0, map[string]float64{`{i="1", job="x"}`: 1})
}

func TestHistogramQuantileFloatNoise(t *testing.T) {
	st := &storage.SliceStore{}
	// The upper buckets exceed the le="1" bucket only by rounding noise,
	// as sum(rate(...)) produces: Prometheus treats them as equal, so the
	// 100th percentile is 1, not halfway into the next bucket.
	for _, b := range []struct {
		le string
		n  float64
	}{{"1", 10}, {"2", 10 * (1 + 1e-15)}, {"+Inf", 10 * (1 + 1e-15)}} {
		st.Add(labels.FromStrings("__name__", "h_bucket", "le", b.le), 0, b.n)
	}
	expect(t, st, `histogram_quantile(1, h_bucket)`, 0, map[string]float64{`{}`: 1})
}

func TestDurationOverflow(t *testing.T) {
	for _, q := range []string{`x[1000000000y]`, `x offset 300000000y`, `x[292471208y300d]`} {
		if _, err := Parse(q); err == nil {
			t.Errorf("%s: a duration beyond int64 milliseconds must not parse", q)
		}
	}
	if _, err := Parse(`x[292000000y]`); err != nil {
		t.Errorf("largest durations still parse: %v", err)
	}
}
