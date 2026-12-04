package tsdb

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/vfs"
)

func all() *labels.Matcher { return labels.MustMatcher(labels.MatchRegexp, "__name__", ".+") }

func dump(t *testing.T, db *DB) map[string][]storage.Sample {
	t.Helper()
	ss, err := db.Select(math.MinInt64, math.MaxInt64, all())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]storage.Sample{}
	for _, s := range ss {
		out[s.Labels.String()] = s.Samples
	}
	return out
}

func sameData(a, b map[string][]storage.Sample) error {
	if len(a) != len(b) {
		return fmt.Errorf("%d series vs %d", len(a), len(b))
	}
	for k, x := range a {
		y := b[k]
		if len(x) != len(y) {
			return fmt.Errorf("%s: %d samples vs %d", k, len(x), len(y))
		}
		for i := range x {
			if x[i].T != y[i].T || math.Float64bits(x[i].V) != math.Float64bits(y[i].V) {
				return fmt.Errorf("%s sample %d: %v vs %v", k, i, x[i], y[i])
			}
		}
	}
	return nil
}

// workload builds deterministic batches: several series, regular steps,
// a new series appearing part-way.
func workload(n int) [][]pendingSample {
	var out [][]pendingSample
	for i := 0; i < n; i++ {
		var b []pendingSample
		for s := 0; s < 3+i/8; s++ {
			ls := labels.FromStrings("__name__", "m", "s", fmt.Sprint(s))
			b = append(b, pendingSample{ls, int64(i)*170 + int64(s), float64(i*s) + 0.5})
		}
		out = append(out, b)
	}
	return out
}

func expected(batches [][]pendingSample) map[string][]storage.Sample {
	out := map[string][]storage.Sample{}
	for _, b := range batches {
		for _, p := range b {
			out[p.ls.String()] = append(out[p.ls.String()], storage.Sample{T: p.t, V: p.v})
		}
	}
	return out
}

func smallOpts(fs vfs.FS) Options { return Options{FS: fs, BlockRange: 1000, Levels: 3} }

// runWorkload commits batches, compacting every fourth, and returns how
// many commits were acknowledged.
func runWorkload(fs vfs.FS, batches [][]pendingSample) int {
	db, err := Open("db", smallOpts(fs))
	if err != nil {
		return 0
	}
	acked := 0
	for i, b := range batches {
		a := db.Appender()
		for _, p := range b {
			a.Add(p.ls, p.t, p.v)
		}
		if a.Commit() != nil {
			return acked
		}
		acked++
		if i%4 == 3 && db.Compact() != nil {
			return acked
		}
	}
	return acked
}

func TestRestartAndCompaction(t *testing.T) {
	fs := vfs.NewMem()
	batches := workload(80)
	if n := runWorkload(fs, batches); n != len(batches) {
		t.Fatalf("acked %d", n)
	}
	db, err := Open("db", smallOpts(fs))
	if err != nil {
		t.Fatal(err)
	}
	if err := sameData(dump(t, db), expected(batches)); err != nil {
		t.Fatal(err)
	}
	st := db.Stats()
	levels := map[int]int{}
	for _, b := range st.Blocks {
		levels[b.Level]++
	}
	if levels[2] == 0 || levels[3] == 0 {
		t.Fatalf("expected level-2 and level-3 blocks, got %v", levels)
	}
	// Blocks never overlap.
	for i := 1; i < len(st.Blocks); i++ {
		if st.Blocks[i].MinT < st.Blocks[i-1].MaxT {
			t.Fatalf("blocks overlap: %+v %+v", st.Blocks[i-1], st.Blocks[i])
		}
	}
	segs, _ := fs.ReadDir("db/wal")
	if len(segs) != 1 {
		t.Fatalf("checkpoint should leave one segment, got %v", segs)
	}
}

func TestCommitValidation(t *testing.T) {
	db, _ := Open("db", smallOpts(vfs.NewMem()))
	ls := labels.FromStrings("__name__", "x")
	a := db.Appender()
	a.Add(ls, 10, 1)
	a.Add(ls, 20, 2)
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
	a.Add(ls, 30, 3)
	a.Add(ls, 20, 9)
	if err := a.Commit(); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("got %v", err)
	}
	if got := dump(t, db)[ls.String()]; len(got) != 2 {
		t.Fatalf("rejected batch must leave nothing behind: %v", got)
	}
}

func TestDeleteAndRetention(t *testing.T) {
	fs := vfs.NewMem()
	batches := workload(40)
	runWorkload(fs, batches)
	db, _ := Open("db", smallOpts(fs))
	m := labels.MustMatcher(labels.MatchEqual, "s", "1")
	if err := db.Delete(1000, 5000, m); err != nil {
		t.Fatal(err)
	}
	want := expected(batches)
	k := labels.FromStrings("__name__", "m", "s", "1").String()
	var kept []storage.Sample
	for _, p := range want[k] {
		if p.T < 1000 || p.T > 5000 {
			kept = append(kept, p)
		}
	}
	want[k] = kept
	// A second delete falls in the head: new samples at 7000 and 7100,
	// of which the first is deleted.
	k2s := labels.FromStrings("__name__", "m", "s", "2")
	app := db.Appender()
	app.Add(k2s, 7000, 1)
	app.Add(k2s, 7100, 2)
	if err := app.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(6990, 7050, labels.MustMatcher(labels.MatchEqual, "s", "2")); err != nil {
		t.Fatal(err)
	}
	want[k2s.String()] = append(want[k2s.String()], storage.Sample{T: 7100, V: 2})
	if err := sameData(dump(t, db), want); err != nil {
		t.Fatal("after delete:", err)
	}
	db.Close()
	db, _ = Open("db", smallOpts(fs))
	if err := sameData(dump(t, db), want); err != nil {
		t.Fatal("after reopen:", err)
	}
	// Compaction makes the deletion physical; results do not change.
	a := db.Appender()
	a.Add(labels.FromStrings("__name__", "m", "s", "0"), 20000, 1)
	_ = a.Commit()
	want[labels.FromStrings("__name__", "m", "s", "0").String()] = append(want[labels.FromStrings("__name__", "m", "s", "0").String()], storage.Sample{T: 20000, V: 1})
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := sameData(dump(t, db), want); err != nil {
		t.Fatal("after compaction:", err)
	}
	// Retention of 3 s behind the newest sample removes whole old blocks.
	db.Close()
	o := smallOpts(fs)
	o.Retention = 3000
	db, _ = Open("db", o)
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	for _, s := range dump(t, db) {
		for _, p := range s {
			if p.T < 20000-3000-3*3*1000 {
				t.Fatalf("sample at %d survived retention", p.T)
			}
		}
	}
	for _, b := range db.Stats().Blocks {
		if b.MaxT <= 20000-3000 {
			t.Fatalf("block %s should be gone", b.ID)
		}
	}
}

func TestMatchersOnDisk(t *testing.T) {
	fs := vfs.NewMem()
	runWorkload(fs, workload(40))
	db, _ := Open("db", smallOpts(fs))
	cases := []struct {
		ms   []*labels.Matcher
		want int
	}{
		{[]*labels.Matcher{labels.MustMatcher(labels.MatchEqual, "s", "1")}, 1},
		{[]*labels.Matcher{labels.MustMatcher(labels.MatchRegexp, "s", "1|2")}, 2},
		{[]*labels.Matcher{labels.MustMatcher(labels.MatchRegexp, "s", "1.*")}, 1},
		{[]*labels.Matcher{all(), labels.MustMatcher(labels.MatchNotEqual, "s", "0")}, 6},
		{[]*labels.Matcher{all(), labels.MustMatcher(labels.MatchNotRegexp, "s", "[0-3]")}, 3},
		{[]*labels.Matcher{labels.MustMatcher(labels.MatchEqual, "nope", "")}, 7},
	}
	for _, c := range cases {
		ss, err := db.Select(math.MinInt64, math.MaxInt64, c.ms...)
		if err != nil || len(ss) != c.want {
			t.Errorf("%v: %d series, want %d (%v)", c.ms, len(ss), c.want, err)
		}
	}
}

// TestCrashAtEveryByte stops the disk after every possible number of
// written bytes and metadata operations during a workload with commits,
// head cuts, checkpoints and level compactions, then reboots with unsynced
// data kept, dropped or scrambled. The recovered database must open, hold
// exactly the first K batches for K equal to the acknowledged count or
// one more (the batch in flight), and accept new writes.
func TestCrashAtEveryByte(t *testing.T) {
	batches := workload(26)
	probe := vfs.NewMem()
	runWorkload(probe, batches)
	total := probe.Used()
	if pdb, err := Open("db", smallOpts(probe)); err != nil || len(pdb.Stats().Blocks) == 0 || pdb.Stats().Blocks[0].Level != 2 {
		t.Fatal("the workload must reach a level-2 compaction")
	}
	stride := int64(1)
	if testing.Short() {
		stride = 13
	}
	runs := 0
	for _, mode := range []vfs.CrashMode{vfs.KeepUnsynced, vfs.DropUnsynced, vfs.GarbageUnsynced} {
		for budget := int64(0); budget <= total; budget += stride {
			fs := vfs.NewMem()
			fs.SetBudget(budget)
			acked := runWorkload(fs, batches)
			after := fs.AfterCrash(mode)
			db, err := Open("db", smallOpts(after))
			if err != nil {
				t.Fatalf("mode %d budget %d/%d: reopen: %v", mode, budget, total, err)
			}
			got := dump(t, db)
			okA := sameData(got, expected(batches[:acked]))
			if okA != nil && acked < len(batches) {
				if okB := sameData(got, expected(batches[:acked+1])); okB != nil {
					t.Fatalf("mode %d budget %d/%d: acked %d: %v / %v", mode, budget, total, acked, okA, okB)
				}
			} else if okA != nil {
				t.Fatalf("mode %d budget %d/%d: %v", mode, budget, total, okA)
			}
			a := db.Appender()
			a.Add(labels.FromStrings("__name__", "after"), 1<<40, 1)
			if err := a.Commit(); err != nil {
				t.Fatalf("mode %d budget %d: append after recovery: %v", mode, budget, err)
			}
			if err := db.Compact(); err != nil {
				t.Fatalf("mode %d budget %d: compact after recovery: %v", mode, budget, err)
			}
			runs++
		}
	}
	t.Logf("%d crash points over %d units of work", runs, total)
}
