package tsdb

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"path"
	"sort"

	"github.com/VideoGameOutlaw/brinewell/chunk"
	"github.com/VideoGameOutlaw/brinewell/index"
	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/vfs"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var errCorruptBlock = errors.New("tsdb: corrupt block file")

// BlockMeta is stored as meta.json in every block directory.
type BlockMeta struct {
	ID      string   `json:"id"`
	MinT    int64    `json:"minTime"` // inclusive
	MaxT    int64    `json:"maxTime"` // exclusive
	Level   int      `json:"level"`
	Sources []string `json:"sources,omitempty"`
	Series  int      `json:"numSeries"`
	Samples int      `json:"numSamples"`
	Chunks  int      `json:"numChunks"`
}

func blockID(mint, maxt int64, level int) string {
	return fmt.Sprintf("b-%016x-%016x-%d", uint64(mint)^1<<63, uint64(maxt)^1<<63, level)
}

type chunkMeta struct {
	mint, maxt int64
	off, n     uint64
}

type blockSeries struct {
	ls   labels.Labels
	chks []chunkMeta
}

// Block is an immutable, loaded on-disk block.
type Block struct {
	dir      string
	meta     BlockMeta
	series   []blockSeries
	postings map[string]map[string][]uint64
	chunks   []byte
	tombs    map[uint64][]Interval
	size     int
}

// writeBlock writes series (sorted by labels, already filtered) as a new
// block under parent. Files go into a .tmp directory that is renamed into
// place only after everything is synced.
func writeBlock(fs vfs.FS, parent string, meta BlockMeta, series []storage.Series) (*Block, error) {
	var strs []string
	for _, s := range series {
		for _, l := range s.Labels {
			strs = append(strs, l.Name, l.Value)
		}
	}
	syms := index.NewSymbols(strs)

	chunks := []byte("BWC1")
	idx := []byte("BWI1")
	idx = binary.AppendUvarint(idx, uint64(len(syms.List())))
	for _, s := range syms.List() {
		idx = appendString(idx, s)
	}
	idx = binary.AppendUvarint(idx, uint64(len(series)))
	postings := map[[2]uint32][]uint64{}
	meta.Series = 0
	for id, s := range series {
		idx = binary.AppendUvarint(idx, uint64(len(s.Labels)))
		for _, l := range s.Labels {
			n, _ := syms.Ref(l.Name)
			v, _ := syms.Ref(l.Value)
			idx = binary.AppendUvarint(idx, uint64(n))
			idx = binary.AppendUvarint(idx, uint64(v))
			postings[[2]uint32{n, v}] = append(postings[[2]uint32{n, v}], uint64(id))
		}
		var metas []chunkMeta
		var enc *chunk.Encoder
		var cm chunkMeta
		flush := func() {
			data := enc.Bytes()
			cm.off, cm.n = uint64(len(chunks)), uint64(len(data))
			chunks = append(chunks, data...)
			chunks = binary.LittleEndian.AppendUint32(chunks, crc32.Checksum(data, castagnoli))
			metas = append(metas, cm)
			enc = nil
		}
		for i := 0; i < len(s.Samples); i++ {
			p := s.Samples[i]
			if enc != nil && enc.Num() >= samplesPerChunk {
				flush()
			}
			if enc == nil {
				enc, cm = chunk.NewEncoder(), chunkMeta{mint: p.T}
			}
			if err := enc.Append(p.T, p.V); err == chunk.ErrFull {
				flush()
				enc, cm = chunk.NewEncoder(), chunkMeta{mint: p.T}
				_ = enc.Append(p.T, p.V)
			} else if err != nil {
				return nil, err
			}
			cm.maxt = p.T
			meta.Samples++
		}
		if enc != nil {
			flush()
		}
		meta.Chunks += len(metas)
		meta.Series++
		idx = binary.AppendUvarint(idx, uint64(len(metas)))
		for _, c := range metas {
			idx = binary.AppendVarint(idx, c.mint)
			idx = binary.AppendUvarint(idx, uint64(c.maxt-c.mint))
			idx = binary.AppendUvarint(idx, c.off)
			idx = binary.AppendUvarint(idx, c.n)
		}
	}
	keys := make([][2]uint32, 0, len(postings))
	for k := range postings {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	idx = binary.AppendUvarint(idx, uint64(len(keys)))
	for _, k := range keys {
		idx = binary.AppendUvarint(idx, uint64(k[0]))
		idx = binary.AppendUvarint(idx, uint64(k[1]))
		list := postings[k]
		idx = binary.AppendUvarint(idx, uint64(len(list)))
		prev := uint64(0)
		for _, id := range list {
			idx = binary.AppendUvarint(idx, id-prev)
			prev = id
		}
	}
	idx = binary.LittleEndian.AppendUint32(idx, crc32.Checksum(idx, castagnoli))

	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp := path.Join(parent, meta.ID+".tmp")
	final := path.Join(parent, meta.ID)
	if err := fs.RemoveAll(tmp); err != nil {
		return nil, err
	}
	if err := fs.MkdirAll(tmp); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{"chunks", chunks}, {"index", idx}, {"tombstones", encodeTombFile(nil)}, {"meta.json", metaJSON}} {
		if err := vfs.WriteFileSync(fs, path.Join(tmp, f.name), f.data); err != nil {
			return nil, err
		}
	}
	if err := fs.Rename(tmp, final); err != nil {
		return nil, err
	}
	return openBlock(fs, final)
}

func encodeTombFile(t map[uint64][]Interval) []byte {
	b := []byte("BWT1")
	refs := make([]uint64, 0, len(t))
	n := 0
	for r := range t {
		refs = append(refs, r)
		n += len(t[r])
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i] < refs[j] })
	b = binary.AppendUvarint(b, uint64(n))
	for _, r := range refs {
		for _, iv := range t[r] {
			b = binary.AppendUvarint(b, r)
			b = binary.AppendVarint(b, iv.Mint)
			b = binary.AppendVarint(b, iv.Maxt)
		}
	}
	return binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, castagnoli))
}

func checkCRC(b []byte, magic string) ([]byte, error) {
	if len(b) < len(magic)+4 || string(b[:len(magic)]) != magic {
		return nil, errCorruptBlock
	}
	body := b[:len(b)-4]
	if crc32.Checksum(body, castagnoli) != binary.LittleEndian.Uint32(b[len(b)-4:]) {
		return nil, errCorruptBlock
	}
	return body[len(magic):], nil
}

func openBlock(fs vfs.FS, dir string) (*Block, error) {
	b := &Block{dir: dir, postings: map[string]map[string][]uint64{}, tombs: map[uint64][]Interval{}}
	mj, err := fs.ReadFile(path.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(mj, &b.meta); err != nil {
		return nil, err
	}
	if b.chunks, err = fs.ReadFile(path.Join(dir, "chunks")); err != nil {
		return nil, err
	}
	raw, err := fs.ReadFile(path.Join(dir, "index"))
	if err != nil {
		return nil, err
	}
	b.size = len(raw) + len(b.chunks)
	body, err := checkCRC(raw, "BWI1")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	d := &decoder{b: body}
	syms := make([]string, d.count())
	for i := range syms {
		syms[i] = d.str()
	}
	sym := func() string {
		r := d.uvarint()
		if r >= uint64(len(syms)) {
			d.err = errCorruptBlock
			return ""
		}
		return syms[r]
	}
	b.series = make([]blockSeries, d.count())
	for i := range b.series {
		ls := make([]labels.Label, d.count())
		for k := range ls {
			ls[k].Name = sym()
			ls[k].Value = sym()
		}
		b.series[i].ls = labels.Labels(ls)
		b.series[i].chks = make([]chunkMeta, d.count())
		for k := range b.series[i].chks {
			c := &b.series[i].chks[k]
			c.mint = d.varint()
			c.maxt = c.mint + int64(d.uvarint())
			c.off, c.n = d.uvarint(), d.uvarint()
			if c.off+c.n+4 > uint64(len(b.chunks)) {
				d.err = errCorruptBlock
			}
		}
	}
	for n := d.count(); n > 0 && d.err == nil; n-- {
		name, value := sym(), sym()
		list := make([]uint64, d.count())
		prev := uint64(0)
		for i := range list {
			prev += d.uvarint()
			list[i] = prev
		}
		if b.postings[name] == nil {
			b.postings[name] = map[string][]uint64{}
		}
		b.postings[name][value] = list
	}
	if d.err != nil {
		return nil, fmt.Errorf("%s: index: %w", dir, d.err)
	}
	tb, err := fs.ReadFile(path.Join(dir, "tombstones"))
	if err != nil {
		return nil, err
	}
	tbody, err := checkCRC(tb, "BWT1")
	if err != nil {
		return nil, fmt.Errorf("%s: tombstones: %w", dir, err)
	}
	td := &decoder{b: tbody}
	for n := td.count(); n > 0 && td.err == nil; n-- {
		ref := td.uvarint()
		mint := td.varint()
		b.tombs[ref] = append(b.tombs[ref], Interval{mint, td.varint()})
	}
	return b, td.err
}

// Postings, LabelValues and AllPostings make a block an index.Reader.
func (b *Block) Postings(name, value string) []uint64 { return b.postings[name][value] }

// LabelValues returns the sorted values of a label in this block.
func (b *Block) LabelValues(name string) []string {
	out := make([]string, 0, len(b.postings[name]))
	for v := range b.postings[name] {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// AllPostings returns every series ID.
func (b *Block) AllPostings() []uint64 {
	out := make([]uint64, len(b.series))
	for i := range out {
		out[i] = uint64(i)
	}
	return out
}

// read decodes series id's samples in [mint, maxt], minus tombstones.
func (b *Block) read(id uint64, mint, maxt int64) ([]storage.Sample, error) {
	var out []storage.Sample
	for _, c := range b.series[id].chks {
		if c.maxt < mint || c.mint > maxt {
			continue
		}
		data := b.chunks[c.off : c.off+c.n]
		if crc32.Checksum(data, castagnoli) != binary.LittleEndian.Uint32(b.chunks[c.off+c.n:]) {
			return nil, fmt.Errorf("%s: chunk at %d: %w", b.dir, c.off, errCorruptBlock)
		}
		it := chunk.NewIterator(data)
		for it.Next() {
			t, v := it.At()
			if t >= mint && t <= maxt {
				out = append(out, storage.Sample{T: t, V: v})
			}
		}
		if it.Err() != nil {
			return nil, it.Err()
		}
	}
	return filterTombstones(out, b.tombs[id]), nil
}

func (b *Block) selectSeries(mint, maxt int64, ms []*labels.Matcher) ([]storage.Series, error) {
	var out []storage.Series
	for _, id := range index.Select(b, ms...) {
		ss, err := b.read(id, mint, maxt)
		if err != nil {
			return nil, err
		}
		if len(ss) > 0 {
			out = append(out, storage.Series{Labels: b.series[id].ls, Samples: ss})
		}
	}
	return out, nil
}

// writeTombstones replaces the block's tombstone file atomically.
func (b *Block) writeTombstones(fs vfs.FS, t map[uint64][]Interval) error {
	tmp := path.Join(b.dir, "tombstones.tmp")
	if err := vfs.WriteFileSync(fs, tmp, encodeTombFile(t)); err != nil {
		return err
	}
	if err := fs.Rename(tmp, path.Join(b.dir, "tombstones")); err != nil {
		return err
	}
	b.tombs = t
	return nil
}
