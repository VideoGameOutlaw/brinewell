package tsdb

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/vfs"
	"github.com/VideoGameOutlaw/brinewell/wal"
)

func commit(t *testing.T, db *DB, ls labels.Labels, ts []int64, vs []float64) {
	t.Helper()
	a := db.Appender()
	for i := range ts {
		a.Add(ls, ts[i], vs[i])
	}
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
}

func lowerMaxRecord(t *testing.T, n int) {
	old := wal.MaxRecord
	wal.MaxRecord = n
	t.Cleanup(func() { wal.MaxRecord = old })
}

// A batch too large for one log record is refused before anything is
// written, and must not leave the database refusing every later write.
func TestOversizedBatchIsRefusedCleanly(t *testing.T) {
	lowerMaxRecord(t, 4096)
	db, err := Open("db", Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	ls := labels.FromStrings("__name__", "x")
	a := db.Appender()
	for i := 0; i < 1000; i++ { // about 11 KB in the log
		a.Add(ls, int64(i), 1)
	}
	if err := a.Commit(); !errors.Is(err, wal.ErrRecordSize) {
		t.Fatalf("want ErrRecordSize, got %v", err)
	}
	commit(t, db, ls, []int64{1}, []float64{2})
	if got := dump(t, db)[`x{}`]; len(got) != 1 || got[0].V != 2 {
		t.Fatalf("got %v", got)
	}
}

// The checkpoint rewrites the whole head into the log; a head larger than
// one record (about 3.5 million samples at the real limit) must still
// checkpoint, and everything must survive a restart.
func TestCheckpointLargerThanOneRecord(t *testing.T) {
	lowerMaxRecord(t, 4096)
	fs := vfs.NewMem()
	opts := Options{FS: fs, BlockRange: 100_000}
	db, err := Open("db", opts)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]storage.Sample{}
	for i := 0; i < 400; i++ { // 40 series x 400 samples, one small batch per step
		a := db.Appender()
		for s := 0; s < 40; s++ {
			ls := labels.FromStrings("__name__", "m", "series", fmt.Sprintf("%02d-with-a-longer-label-value", s))
			ts, v := int64(i)*1000, float64(i*s)
			a.Add(ls, ts, v)
			want[ls.String()] = append(want[ls.String()], storage.Sample{T: ts, V: v})
		}
		if err := a.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Compact(); err != nil {
		t.Fatalf("compaction with a head larger than one log record: %v", err)
	}
	if len(db.Stats().Blocks) == 0 || db.Stats().HeadSamples < 4000 {
		t.Fatalf("test needs a cut that leaves a large head: %+v", db.Stats())
	}
	db.Close()
	if db, err = Open("db", opts); err != nil {
		t.Fatal(err)
	}
	if err := sameData(dump(t, db), want); err != nil {
		t.Fatal(err)
	}
}

// Gorilla edge values survive the head, a block and a restart bit for bit.
func TestEdgeValuesThroughBlocks(t *testing.T) {
	fs := vfs.NewMem()
	opts := Options{FS: fs, BlockRange: 1 << 40}
	db, err := Open("db", opts)
	if err != nil {
		t.Fatal(err)
	}
	vals := []float64{
		math.Float64frombits(0x7ff8000000000001), math.Float64frombits(0xfff8dead00000000), storage.Stale(),
		math.Inf(1), math.Inf(-1), math.Copysign(0, -1), 0, 0, 0, 1, -1,
		math.MaxFloat64, math.SmallestNonzeroFloat64, -math.MaxFloat64, 1e-300, 1e300, 0.1, 0.2, 0.3,
	}
	ts := []int64{-1 << 50, -1, 0, 1, 2, 3, 1 << 31, 1<<31 + 1, 1<<32 + 7, 1 << 40, 1<<40 + 1, 1<<40 + 2,
		1<<40 + 3 + 4096, 1<<40 + 3 + 8192 + 70, 1<<40 + 20000, 1<<40 + 20001, 1<<40 + 1<<33, 1<<40 + 1<<34, 1 << 41}
	ls := labels.FromStrings("__name__", "edge")
	for i := range vals {
		commit(t, db, ls, ts[i:i+1], vals[i:i+1])
	}
	want := map[string][]storage.Sample{}
	for i := range vals {
		want[`edge{}`] = append(want[`edge{}`], storage.Sample{T: ts[i], V: vals[i]})
	}
	check := func(stage string) {
		if err := sameData(dump(t, db), want); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
	}
	check("head")
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if len(db.Stats().Blocks) == 0 {
		t.Fatalf("expected a block: %+v", db.Stats())
	}
	check("blocks")
	db.Close()
	if db, err = Open("db", opts); err != nil {
		t.Fatal(err)
	}
	check("reopened")
	// Equal or older timestamps are refused, not silently dropped.
	a := db.Appender()
	a.Add(ls, 1<<41, 5)
	if err := a.Commit(); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("want ErrOutOfOrder, got %v", err)
	}
}

// Tombstones on a block become physical when blocks are merged, and a
// delete on the head stays applied across a head cut and a restart.
func TestTombstonesSurviveCompaction(t *testing.T) {
	fs := vfs.NewMem()
	opts := Options{FS: fs, BlockRange: 1000, Levels: 3}
	db, err := Open("db", opts)
	if err != nil {
		t.Fatal(err)
	}
	ls := labels.FromStrings("__name__", "c")
	want := []storage.Sample{}
	for i := int64(0); i < 60; i++ {
		commit(t, db, ls, []int64{i * 100}, []float64{float64(i)})
		if i%10 == 9 {
			if err := db.Compact(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Delete [250, 450] while it is in level-1 blocks, and [5600, 5800]
	// while it is in the head.
	if err := db.Delete(250, 450, labels.MustMatcher(labels.MatchEqual, "__name__", "c")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(5600, 5800, labels.MustMatcher(labels.MatchEqual, "__name__", "c")); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 60; i++ {
		if (i*100 >= 250 && i*100 <= 450) || (i*100 >= 5600 && i*100 <= 5800) {
			continue
		}
		want = append(want, storage.Sample{T: i * 100, V: float64(i)})
	}
	check := func(stage string) {
		t.Helper()
		if err := sameData(dump(t, db), map[string][]storage.Sample{`c{}`: want}); err != nil {
			t.Fatalf("%s: %v (blocks %+v)", stage, err, db.Stats().Blocks)
		}
	}
	check("after delete")
	for i := int64(60); i < 120; i++ { // push everything through levels 2 and 3
		commit(t, db, ls, []int64{i * 100}, []float64{float64(i)})
		want = append(want, storage.Sample{T: i * 100, V: float64(i)})
		if err := db.Compact(); err != nil {
			t.Fatal(err)
		}
	}
	levels := map[int]int{}
	for _, b := range db.Stats().Blocks {
		levels[b.Level]++
	}
	if levels[2]+levels[3] == 0 {
		t.Fatalf("expected merged blocks: %+v", db.Stats().Blocks)
	}
	check("after merges")
	db.Close()
	if db, err = Open("db", opts); err != nil {
		t.Fatal(err)
	}
	check("reopened")
}

// Documents what the log keeps when a record is damaged. A torn last
// record loses only the batch being written. A damaged record in the
// middle cuts the log there: later acknowledged batches are lost too, so
// that what survives is always a prefix of what was written.
func TestWALDamage(t *testing.T) {
	ls := labels.FromStrings("__name__", "w")
	setup := func() (*vfs.Mem, []int) {
		fs := vfs.NewMem()
		db, err := Open("db", Options{FS: fs})
		if err != nil {
			t.Fatal(err)
		}
		var ends []int
		for i := int64(0); i < 3; i++ {
			commit(t, db, ls, []int64{i}, []float64{float64(i)})
			b, _ := fs.ReadFile("db/wal/00000001")
			ends = append(ends, len(b))
		}
		db.Close()
		return fs, ends
	}
	reopen := func(fs *vfs.Mem) []storage.Sample {
		db, err := Open("db", Options{FS: fs})
		if err != nil {
			t.Fatal(err)
		}
		got := dump(t, db)[`w{}`]
		commit(t, db, ls, []int64{100}, []float64{1}) // still writable
		return got
	}
	// Torn last record.
	fs, ends := setup()
	if err := fs.Truncate("db/wal/00000001", int64(ends[2]-3)); err != nil {
		t.Fatal(err)
	}
	if got := reopen(fs); len(got) != 2 {
		t.Fatalf("torn tail: want the first two batches, got %v", got)
	}
	// Damaged middle record.
	fs, ends = setup()
	b, _ := fs.ReadFile("db/wal/00000001")
	b[ends[0]+10] ^= 0xff
	f, _ := fs.Create("db/wal/00000001")
	f.Write(b)
	f.Sync()
	if got := reopen(fs); len(got) != 1 {
		t.Fatalf("damaged middle: want only the first batch (the later ones are cut off), got %v", got)
	}
}

// Writers, readers, deletes and compaction at once; meaningful under -race.
func TestConcurrentUse(t *testing.T) {
	db, err := Open("db", Options{FS: vfs.NewMem(), BlockRange: 2000})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ls := labels.FromStrings("__name__", "c", "w", fmt.Sprint(w))
			for i := int64(0); i < 300; i++ {
				a := db.Appender()
				a.Add(ls, i*100, float64(i))
				// A writer far behind the others may find its window cut.
				if err := a.Commit(); err != nil && !errors.Is(err, ErrTooOld) {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if _, err := db.Select(math.MinInt64, math.MaxInt64, all()); err != nil {
				errs <- err
				return
			}
			_ = db.LabelValues("w")
			_ = db.Stats()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			if err := db.Compact(); err != nil {
				errs <- err
				return
			}
			if err := db.Delete(0, 50, all()); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	got := dump(t, db)
	for w := 0; w < 4; w++ {
		ss := got[fmt.Sprintf(`c{w="%d"}`, w)]
		if len(ss) == 0 || ss[len(ss)-1].T != 29900 {
			t.Fatalf("writer %d: %d samples", w, len(ss))
		}
	}
}
