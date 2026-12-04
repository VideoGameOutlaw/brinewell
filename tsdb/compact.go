package tsdb

import (
	"math"
	"path"

	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/wal"
)

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// Compact persists head data that is old enough into level-1 blocks,
// merges finished time windows into higher-level blocks, and applies
// retention. It runs only when called, so tests control its timing.
func (db *DB) Compact() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.broken {
		return ErrBroken
	}
	err := db.compact()
	if err != nil {
		db.broken = true
	}
	return err
}

func (db *DB) compact() error {
	r := db.opts.BlockRange
	for !db.head.empty() && db.head.maxt-db.head.mint >= r*3/2 {
		start := floorDiv(db.head.mint, r) * r
		if err := db.cutHead(start, start+r); err != nil {
			return err
		}
	}
	for level := 1; level < db.opts.Levels; level++ {
		if err := db.compactLevel(level); err != nil {
			return err
		}
	}
	return db.applyRetention()
}

// cutHead writes head samples in [mint, maxt) to a block, drops them from
// the head and rewrites the log as a checkpoint of what remains.
func (db *DB) cutHead(mint, maxt int64) error {
	series := mergeSeries(db.head.selectSeries(mint, maxt-1, nil))
	if len(series) > 0 {
		meta := BlockMeta{ID: blockID(mint, maxt, 1), MinT: mint, MaxT: maxt, Level: 1}
		b, err := writeBlock(db.fs, db.blocksDir(), meta, series)
		if err != nil {
			return err
		}
		db.blocks = append(db.blocks, b)
		db.sortBlocks()
	}
	db.head.truncate(maxt)
	return db.checkpoint()
}

// checkpoint starts a new log segment holding the whole head (series,
// samples and tombstones), then removes the older segments. Until the
// removal, replay sees both copies and skips the repeated samples.
func (db *DB) checkpoint() error {
	if err := db.wal.NextSegment(); err != nil {
		return err
	}
	h := db.head
	var series []refSeries
	var samples []refSample
	var tombs []refTombstone
	for _, ref := range h.AllPostings() {
		s := h.series[ref]
		series = append(series, refSeries{ref, s.ls})
		for _, p := range s.read(math.MinInt64, math.MaxInt64) {
			samples = append(samples, refSample{ref, p.T, p.V})
		}
		for _, iv := range h.tombs[ref] {
			tombs = append(tombs, refTombstone{ref, iv.Mint, iv.Maxt})
		}
	}
	// The head can be far larger than one log record, so the checkpoint is
	// split into records that each fit. A crash part way through is
	// harmless: the older segments still hold everything until the
	// removal below.
	var recs [][]byte
	limit := wal.MaxRecord - 16 // record type and count
	for i := 0; i < len(series); {
		j, size := i, 0
		for j < len(series) {
			n := 20
			for _, l := range series[j].ls {
				n += 20 + len(l.Name) + len(l.Value)
			}
			if j > i && size+n > limit {
				break
			}
			size += n
			j++
		}
		recs = append(recs, encodeSeries(series[i:j]))
		i = j
	}
	perSample := max(1, limit/29) // uvarint ref, varint t, 8-byte value
	for i := 0; i < len(samples); i += perSample {
		recs = append(recs, encodeSamples(samples[i:min(i+perSample, len(samples))]))
	}
	perTomb := max(1, limit/30)
	for i := 0; i < len(tombs); i += perTomb {
		recs = append(recs, encodeTombstones(tombs[i:min(i+perTomb, len(tombs))]))
	}
	if len(recs) > 0 {
		if err := db.wal.Log(recs...); err != nil {
			return err
		}
	}
	return db.wal.RemoveBefore(db.wal.Segment())
}

// compactLevel merges level blocks whose window at the next level is
// finished and holds at least two of them. A window is finished when the
// head holds nothing before its end, so no later cut can land inside it.
func (db *DB) compactLevel(level int) error {
	width := db.opts.BlockRange
	for i := 0; i < level; i++ {
		width *= 3
	}
	groups := map[int64][]*Block{}
	var order []int64
	for _, b := range db.blocks {
		if b.meta.Level != level {
			continue
		}
		w := floorDiv(b.meta.MinT, width)
		if groups[w] == nil {
			order = append(order, w)
		}
		groups[w] = append(groups[w], b)
	}
	for _, w := range order {
		members := groups[w]
		start, end := w*width, w*width+width
		if len(members) < 2 || db.head.empty() || db.head.mint < end {
			continue
		}
		var parts [][]storage.Series
		var sources []string
		for _, b := range members {
			ss, err := b.selectSeries(math.MinInt64, math.MaxInt64, nil)
			if err != nil {
				return err
			}
			parts = append(parts, ss)
			sources = append(sources, b.meta.ID)
		}
		meta := BlockMeta{ID: blockID(start, end, level+1), MinT: start, MaxT: end, Level: level + 1, Sources: sources}
		nb, err := writeBlock(db.fs, db.blocksDir(), meta, mergeSeries(parts...))
		if err != nil {
			return err
		}
		if err := db.dropBlocks(members); err != nil {
			return err
		}
		db.blocks = append(db.blocks, nb)
		db.sortBlocks()
	}
	return nil
}

func (db *DB) dropBlocks(gone []*Block) error {
	dead := map[*Block]bool{}
	for _, b := range gone {
		if err := db.fs.RemoveAll(path.Join(db.blocksDir(), b.meta.ID)); err != nil {
			return err
		}
		dead[b] = true
	}
	kept := db.blocks[:0]
	for _, b := range db.blocks {
		if !dead[b] {
			kept = append(kept, b)
		}
	}
	db.blocks = kept
	return nil
}

// applyRetention removes blocks that end more than Retention before the
// newest sample.
func (db *DB) applyRetention() error {
	if db.opts.Retention <= 0 {
		return nil
	}
	newest := db.head.maxt
	for _, b := range db.blocks {
		newest = max(newest, b.meta.MaxT)
	}
	var old []*Block
	for _, b := range db.blocks {
		if b.meta.MaxT <= newest-db.opts.Retention {
			old = append(old, b)
		}
	}
	return db.dropBlocks(old)
}
