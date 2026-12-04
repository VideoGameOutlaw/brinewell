package tsdb

import (
	"errors"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/VideoGameOutlaw/brinewell/index"
	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/vfs"
	"github.com/VideoGameOutlaw/brinewell/wal"
)

// Errors returned by Commit.
var (
	ErrOutOfOrder = errors.New("tsdb: sample is not newer than the series' last sample")
	ErrTooOld     = errors.New("tsdb: sample is older than the head block")
	ErrNoLabels   = errors.New("tsdb: series has no labels")
	ErrBroken     = errors.New("tsdb: an earlier write failed; reopen the database")
)

// Options configure a DB.
type Options struct {
	FS         vfs.FS // defaults to the real filesystem
	BlockRange int64  // ms covered by a level-1 block; default 2 h
	Levels     int    // compaction levels, each 3x the previous range; default 3
	Retention  int64  // ms of data to keep behind the newest sample; 0 keeps all
	NoSync     bool   // skip fsync on WAL writes (benchmarks only)
}

// DB is a time-series database rooted at a directory.
type DB struct {
	mu     sync.RWMutex
	fs     vfs.FS
	dir    string
	opts   Options
	head   *head
	blocks []*Block // sorted by MinT
	wal    *wal.WAL
	broken bool
}

func (db *DB) blocksDir() string { return path.Join(db.dir, "blocks") }

// Open opens or creates a database, replaying the write-ahead log.
func Open(dir string, opts Options) (*DB, error) {
	if opts.FS == nil {
		opts.FS = vfs.OS{}
	}
	if opts.BlockRange <= 0 {
		opts.BlockRange = 2 * 3600 * 1000
	}
	if opts.Levels <= 0 {
		opts.Levels = 3
	}
	db := &DB{fs: opts.FS, dir: dir, opts: opts}
	if err := db.fs.MkdirAll(db.blocksDir()); err != nil {
		return nil, err
	}
	if err := db.loadBlocks(); err != nil {
		return nil, err
	}
	minValid := int64(math.MinInt64)
	for _, b := range db.blocks {
		minValid = max(minValid, b.meta.MaxT)
	}
	db.head = newHead(minValid)
	if _, err := wal.Replay(db.fs, path.Join(dir, "wal"), db.replayRecord); err != nil {
		return nil, err
	}
	w, err := wal.Open(db.fs, path.Join(dir, "wal"), opts.NoSync)
	if err != nil {
		return nil, err
	}
	db.wal = w
	return db, nil
}

func (db *DB) loadBlocks() error {
	names, err := db.fs.ReadDir(db.blocksDir())
	if err != nil {
		return err
	}
	byID := map[string]*Block{}
	for _, n := range names {
		p := path.Join(db.blocksDir(), n)
		if strings.HasSuffix(n, ".tmp") {
			if err := db.fs.RemoveAll(p); err != nil {
				return err
			}
			continue
		}
		b, err := openBlock(db.fs, p)
		if err != nil {
			return err
		}
		byID[b.meta.ID] = b
	}
	// A compaction that crashed after its rename but before deleting its
	// sources leaves both; the compacted block is complete, so the
	// sources go.
	for _, b := range byID {
		for _, src := range b.meta.Sources {
			if old := byID[src]; old != nil {
				if err := db.fs.RemoveAll(old.dir); err != nil {
					return err
				}
				delete(byID, src)
			}
		}
	}
	for _, b := range byID {
		db.blocks = append(db.blocks, b)
	}
	db.sortBlocks()
	return nil
}

func (db *DB) sortBlocks() {
	sort.Slice(db.blocks, func(i, j int) bool {
		if db.blocks[i].meta.MinT != db.blocks[j].meta.MinT {
			return db.blocks[i].meta.MinT < db.blocks[j].meta.MinT
		}
		return db.blocks[i].meta.ID < db.blocks[j].meta.ID
	})
}

func (db *DB) replayRecord(b []byte) error {
	r, err := decodeRecord(b)
	if err != nil {
		return err
	}
	h := db.head
	for _, s := range r.series {
		if h.series[s.ref] == nil {
			h.create(s.ref, s.ls)
		}
	}
	for _, p := range r.samples {
		s := h.series[p.ref]
		// Samples already in a block, or repeated by a checkpoint, are skipped.
		if s == nil || p.t < h.minValid || p.t <= s.lastT {
			continue
		}
		h.appendSample(s, p.t, p.v)
	}
	for _, t := range r.tombstones {
		if !containsInterval(h.tombs[t.ref], Interval{t.mint, t.maxt}) {
			h.tombs[t.ref] = append(h.tombs[t.ref], Interval{t.mint, t.maxt})
		}
	}
	return nil
}

func containsInterval(list []Interval, iv Interval) bool {
	for _, x := range list {
		if x == iv {
			return true
		}
	}
	return false
}

// Appender collects samples for one atomic commit.
type Appender struct {
	db      *DB
	pending []pendingSample
}

type pendingSample struct {
	ls labels.Labels
	t  int64
	v  float64
}

// Appender starts a batch.
func (db *DB) Appender() *Appender { return &Appender{db: db} }

// Add queues a sample. Labels must be sorted (use labels.New).
func (a *Appender) Add(ls labels.Labels, t int64, v float64) {
	a.pending = append(a.pending, pendingSample{ls, t, v})
}

// Commit validates the batch, writes it to the log as one series record
// and one samples record, syncs, and applies it. Either the whole batch is
// accepted or none of it. After Commit returns nil the batch survives a
// crash.
func (a *Appender) Commit() error {
	db := a.db
	db.mu.Lock()
	defer db.mu.Unlock()
	defer func() { a.pending = a.pending[:0] }()
	if db.broken {
		return ErrBroken
	}
	h := db.head
	type target struct {
		s   *memSeries
		ref uint64
		ls  labels.Labels
	}
	newRefs := map[string]uint64{}
	last := map[uint64]int64{}
	var newSeries []refSeries
	samples := make([]refSample, 0, len(a.pending))
	nextRef := h.nextRef
	for _, p := range a.pending {
		if len(p.ls) == 0 {
			return ErrNoLabels
		}
		if p.t < h.minValid {
			return fmt.Errorf("%w: %s at %d", ErrTooOld, p.ls, p.t)
		}
		key := p.ls.Key()
		var ref uint64
		prev := int64(math.MinInt64)
		if s := h.byKey[key]; s != nil {
			ref, prev = s.ref, s.lastT
		} else if r, ok := newRefs[key]; ok {
			ref = r
		} else {
			ref = nextRef
			nextRef++
			newRefs[key] = ref
			newSeries = append(newSeries, refSeries{ref, p.ls.Copy()})
		}
		if l, ok := last[ref]; ok {
			prev = l
		}
		if p.t <= prev {
			return fmt.Errorf("%w: %s at %d", ErrOutOfOrder, p.ls, p.t)
		}
		last[ref] = p.t
		samples = append(samples, refSample{ref, p.t, p.v})
	}
	if len(samples) == 0 {
		return nil
	}
	var recs [][]byte
	if len(newSeries) > 0 {
		recs = append(recs, encodeSeries(newSeries))
	}
	recs = append(recs, encodeSamples(samples))
	if err := db.wal.Log(recs...); err != nil {
		// A batch too large for one record is refused before anything
		// is written; only a failed write leaves the log in doubt.
		if !errors.Is(err, wal.ErrRecordSize) {
			db.broken = true
		}
		return err
	}
	for _, s := range newSeries {
		h.create(s.ref, s.ls)
	}
	for _, p := range samples {
		h.appendSample(h.series[p.ref], p.t, p.v)
	}
	return nil
}

// Delete marks samples of matching series in [mint, maxt] as deleted.
// They disappear from queries at once and from disk at compaction.
func (db *DB) Delete(mint, maxt int64, ms ...*labels.Matcher) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.broken {
		return ErrBroken
	}
	var ts []refTombstone
	for _, ref := range index.Select(db.head, ms...) {
		ts = append(ts, refTombstone{ref, mint, maxt})
	}
	if len(ts) > 0 {
		if err := db.wal.Log(encodeTombstones(ts)); err != nil {
			db.broken = true
			return err
		}
		for _, t := range ts {
			db.head.tombs[t.ref] = append(db.head.tombs[t.ref], Interval{mint, maxt})
		}
	}
	for _, b := range db.blocks {
		if b.meta.MaxT <= mint || b.meta.MinT > maxt {
			continue
		}
		ids := index.Select(b, ms...)
		if len(ids) == 0 {
			continue
		}
		nt := map[uint64][]Interval{}
		for k, v := range b.tombs {
			nt[k] = append([]Interval(nil), v...)
		}
		for _, id := range ids {
			nt[id] = append(nt[id], Interval{mint, maxt})
		}
		if err := b.writeTombstones(db.fs, nt); err != nil {
			db.broken = true
			return err
		}
	}
	return nil
}

// Select returns matching series with samples in [mint, maxt], merged
// across blocks and the head, sorted by labels.
func (db *DB) Select(mint, maxt int64, ms ...*labels.Matcher) ([]storage.Series, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	var parts [][]storage.Series
	for _, b := range db.blocks {
		if b.meta.MaxT <= mint || b.meta.MinT > maxt {
			continue
		}
		ss, err := b.selectSeries(mint, maxt, ms)
		if err != nil {
			return nil, err
		}
		parts = append(parts, ss)
	}
	parts = append(parts, db.head.selectSeries(mint, maxt, ms))
	return mergeSeries(parts...), nil
}

func (h *head) selectSeries(mint, maxt int64, ms []*labels.Matcher) []storage.Series {
	var out []storage.Series
	for _, ref := range index.Select(h, ms...) {
		s := h.series[ref]
		ss := filterTombstones(s.read(mint, maxt), h.tombs[ref])
		if len(ss) > 0 {
			out = append(out, storage.Series{Labels: s.ls, Samples: ss})
		}
	}
	return out
}

// mergeSeries combines series lists from several sources, merging samples
// of equal label sets in time order (on equal timestamps the first source
// wins). The result is sorted by labels.
func mergeSeries(parts ...[]storage.Series) []storage.Series {
	byKey := map[string]int{}
	var out []storage.Series
	for _, part := range parts {
		for _, s := range part {
			k := s.Labels.Key()
			i, ok := byKey[k]
			if !ok {
				byKey[k] = len(out)
				out = append(out, storage.Series{Labels: s.Labels, Samples: s.Samples})
				continue
			}
			out[i].Samples = mergeSamples(out[i].Samples, s.Samples)
		}
	}
	sort.Slice(out, func(i, j int) bool { return labels.Compare(out[i].Labels, out[j].Labels) < 0 })
	return out
}

func mergeSamples(a, b []storage.Sample) []storage.Sample {
	out := make([]storage.Sample, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j == len(b) || (i < len(a) && a[i].T < b[j].T):
			out = append(out, a[i])
			i++
		case i == len(a) || b[j].T < a[i].T:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// LabelNames returns every label name, sorted.
func (db *DB) LabelNames() []string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	set := map[string]bool{}
	for _, n := range db.head.labelNames() {
		set[n] = true
	}
	for _, b := range db.blocks {
		for n := range b.postings {
			set[n] = true
		}
	}
	return sortedKeys(set)
}

// LabelValues returns every value of a label, sorted.
func (db *DB) LabelValues(name string) []string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	set := map[string]bool{}
	for _, v := range db.head.LabelValues(name) {
		set[v] = true
	}
	for _, b := range db.blocks {
		for _, v := range b.LabelValues(name) {
			set[v] = true
		}
	}
	return sortedKeys(set)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Stats describes the database's current shape.
type Stats struct {
	HeadSeries  int
	HeadSamples int
	HeadMinT    int64
	HeadMaxT    int64
	Blocks      []BlockMeta
	BlockBytes  int // index and chunk files
	ChunkBytes  int // chunk files only
}

// Stats returns counts for the head and the blocks.
func (db *DB) Stats() Stats {
	db.mu.RLock()
	defer db.mu.RUnlock()
	st := Stats{HeadSeries: len(db.head.series), HeadMinT: db.head.mint, HeadMaxT: db.head.maxt}
	for _, s := range db.head.series {
		st.HeadSamples += s.samples
	}
	for _, b := range db.blocks {
		st.Blocks = append(st.Blocks, b.meta)
		st.BlockBytes += b.size
		st.ChunkBytes += len(b.chunks)
	}
	return st
}

// Close flushes and closes the log.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.wal.Close()
}
