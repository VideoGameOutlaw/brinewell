package ref

import (
	"math"
	"math/rand"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/tsdb"
	"github.com/VideoGameOutlaw/brinewell/vfs"
)

// load writes the workload into a database (with WAL, head cuts, level
// compaction, a delete and a restart) and into the plain reference store.
func load(t *testing.T, seed int64, scrapes int) (*tsdb.DB, *storage.SliceStore) {
	t.Helper()
	fs := vfs.NewMem()
	opts := tsdb.Options{FS: fs, BlockRange: 20 * 60 * 1000}
	db, err := tsdb.Open("db", opts)
	if err != nil {
		t.Fatal(err)
	}
	plain := &storage.SliceStore{}
	work := Workload(seed, scrapes)
	for i, sc := range work {
		a := db.Appender()
		for _, s := range sc.Samples {
			a.Add(s.Labels, s.T, s.V)
			plain.Add(s.Labels, s.T, s.V)
		}
		if err := a.Commit(); err != nil {
			t.Fatal(err)
		}
		if i%40 == 39 {
			if err := db.Compact(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Delete part of one series in both.
	mint, maxt := work[len(work)/3].T, work[len(work)/3+30].T
	m := labels.MustMatcher(labels.MatchEqual, "inst", "2")
	if err := db.Delete(mint, maxt, labels.MustMatcher(labels.MatchEqual, "__name__", "temperature"), m); err != nil {
		t.Fatal(err)
	}
	for i, s := range plain.Series {
		if s.Labels.Get("__name__") == "temperature" && m.MatchesLabels(s.Labels) {
			var kept []storage.Sample
			for _, p := range s.Samples {
				if p.T < mint || p.T > maxt {
					kept = append(kept, p)
				}
			}
			plain.Series[i].Samples = kept
		}
	}
	db.Close()
	if db, err = tsdb.Open("db", opts); err != nil {
		t.Fatal(err)
	}
	if len(db.Stats().Blocks) == 0 {
		t.Fatalf("workload should produce several blocks: %+v", db.Stats())
	}
	return db, plain
}

func sameMatrix(a, b promql.Matrix) string {
	if len(a) != len(b) {
		return "series count differs"
	}
	for i := range a {
		if !labels.Equal(a[i].Metric, b[i].Metric) {
			return "labels differ: " + a[i].Metric.String() + " vs " + b[i].Metric.String()
		}
		if len(a[i].Points) != len(b[i].Points) {
			return a[i].Metric.String() + ": point count differs"
		}
		for j, p := range a[i].Points {
			q := b[i].Points[j]
			if p.T != q.T {
				return a[i].Metric.String() + ": timestamps differ"
			}
			if math.Float64bits(p.V) != math.Float64bits(q.V) && !(math.IsNaN(p.V) && math.IsNaN(q.V)) {
				return a[i].Metric.String() + ": values differ"
			}
		}
	}
	return ""
}

// TestDifferential runs random range queries through the engine over the
// real storage and through the naive evaluator over plain slices, and
// requires bit-identical results (or the same error).
func TestDifferential(t *testing.T) {
	queries := 1500
	if testing.Short() {
		queries = 300
	}
	db, plain := load(t, 7, 700)
	r := rand.New(rand.NewSource(11))
	refEval := &Evaluator{Data: plain.Series}
	eng := &promql.Engine{}
	t0 := plain.Series[0].Samples[0].T
	span := int64(700 * 15000)
	nonEmpty, errs := 0, 0
	for i := 0; i < queries; i++ {
		q := Query(r, r.Intn(3))
		expr, err := promql.Parse(q)
		if err != nil {
			t.Fatalf("generated query does not parse: %s: %v", q, err)
		}
		start := t0 - 600000 + r.Int63n(span)
		end := start + r.Int63n(3*3600*1000)
		step := []int64{15000, 30000, 60000, 97000, 300000}[r.Intn(5)]
		got, gerr := eng.Range(db, expr, start, end, step)
		want, werr := refEval.Range(expr, start, end, step)
		if (gerr != nil) != (werr != nil) || (gerr != nil && gerr.Error() != werr.Error()) {
			t.Fatalf("%s: engine error %v, reference error %v", q, gerr, werr)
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
	t.Logf("%d queries: %d with results, %d errors in both", queries, nonEmpty, errs)
	if nonEmpty < queries/2 {
		t.Fatalf("too few queries returned data (%d)", nonEmpty)
	}
}

// The engine over plain slices must agree too: this isolates the storage
// layer when the test above fails.
func TestDifferentialPlainStorage(t *testing.T) {
	_, plain := load(t, 3, 300)
	r := rand.New(rand.NewSource(5))
	refEval := &Evaluator{Data: plain.Series}
	t0 := plain.Series[0].Samples[0].T
	for i := 0; i < 200; i++ {
		expr, _ := promql.Parse(Query(r, 2))
		start := t0 + r.Int63n(300*15000)
		got, gerr := (&promql.Engine{}).Range(plain, expr, start, start+3600*1000, 60000)
		want, werr := refEval.Range(expr, start, start+3600*1000, 60000)
		if (gerr == nil) != (werr == nil) {
			t.Fatalf("%s: %v vs %v", expr, gerr, werr)
		}
		if msg := sameMatrix(got, want); gerr == nil && msg != "" {
			t.Fatalf("%s: %s", expr, msg)
		}
	}
}
