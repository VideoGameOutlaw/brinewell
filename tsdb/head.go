package tsdb

import (
	"math"
	"sort"

	"github.com/VideoGameOutlaw/brinewell/chunk"
	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
)

// samplesPerChunk is when the head closes a chunk and starts the next.
const samplesPerChunk = 120

type headChunk struct {
	mint, maxt int64
	data       []byte
}

type memSeries struct {
	ref     uint64
	ls      labels.Labels
	closed  []headChunk
	enc     *chunk.Encoder
	encMint int64
	lastT   int64
	samples int
}

func (s *memSeries) append(t int64, v float64) {
	if s.enc != nil && s.enc.Num() >= samplesPerChunk {
		s.cut()
	}
	if s.enc == nil {
		s.enc, s.encMint = chunk.NewEncoder(), t
	}
	if err := s.enc.Append(t, v); err == chunk.ErrFull {
		s.cut()
		s.enc, s.encMint = chunk.NewEncoder(), t
		_ = s.enc.Append(t, v) // a fresh chunk accepts any first sample
	}
	s.lastT = t
	s.samples++
}

func (s *memSeries) cut() {
	s.closed = append(s.closed, headChunk{s.encMint, s.lastT, s.enc.Bytes()})
	s.enc = nil
}

// read decodes the samples in [mint, maxt].
func (s *memSeries) read(mint, maxt int64) []storage.Sample {
	var out []storage.Sample
	chunks := s.closed
	if s.enc != nil {
		chunks = append(chunks[:len(chunks):len(chunks)], headChunk{s.encMint, s.lastT, s.enc.Bytes()})
	}
	for _, c := range chunks {
		if c.maxt < mint || c.mint > maxt {
			continue
		}
		it := chunk.NewIterator(c.data)
		for it.Next() {
			t, v := it.At()
			if t >= mint && t <= maxt {
				out = append(out, storage.Sample{T: t, V: v})
			}
		}
	}
	return out
}

// head is the in-memory block that receives writes.
type head struct {
	series   map[uint64]*memSeries
	byKey    map[string]*memSeries
	postings map[string]map[string][]uint64
	tombs    map[uint64][]Interval
	nextRef  uint64
	mint     int64
	maxt     int64
	minValid int64 // samples older than this belong to blocks
}

func newHead(minValid int64) *head {
	return &head{
		series:   map[uint64]*memSeries{},
		byKey:    map[string]*memSeries{},
		postings: map[string]map[string][]uint64{},
		tombs:    map[uint64][]Interval{},
		nextRef:  1,
		mint:     math.MaxInt64,
		maxt:     math.MinInt64,
		minValid: minValid,
	}
}

func (h *head) empty() bool { return h.maxt == math.MinInt64 }

// create adds a series with the given ref. Refs are handed out in
// increasing order, so postings lists stay sorted by appending.
func (h *head) create(ref uint64, ls labels.Labels) *memSeries {
	s := &memSeries{ref: ref, ls: ls, lastT: math.MinInt64}
	h.series[ref] = s
	h.byKey[ls.Key()] = s
	for _, l := range ls {
		m := h.postings[l.Name]
		if m == nil {
			m = map[string][]uint64{}
			h.postings[l.Name] = m
		}
		m[l.Value] = append(m[l.Value], ref)
	}
	if ref >= h.nextRef {
		h.nextRef = ref + 1
	}
	return s
}

func (h *head) appendSample(s *memSeries, t int64, v float64) {
	s.append(t, v)
	if t < h.mint {
		h.mint = t
	}
	if t > h.maxt {
		h.maxt = t
	}
}

// Postings, LabelValues and AllPostings make the head an index.Reader.
func (h *head) Postings(name, value string) []uint64 { return h.postings[name][value] }

func (h *head) LabelValues(name string) []string {
	out := make([]string, 0, len(h.postings[name]))
	for v := range h.postings[name] {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func (h *head) AllPostings() []uint64 {
	out := make([]uint64, 0, len(h.series))
	for ref := range h.series {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (h *head) labelNames() []string {
	out := make([]string, 0, len(h.postings))
	for n := range h.postings {
		out = append(out, n)
	}
	return out
}

// truncate drops every sample before t and series left with none.
func (h *head) truncate(t int64) {
	old, oldTombs := h.series, h.tombs
	nextRef := h.nextRef
	*h = *newHead(t)
	h.nextRef = nextRef
	refs := make([]uint64, 0, len(old))
	for ref := range old {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i] < refs[j] })
	for _, ref := range refs {
		s := old[ref]
		keep := s.read(t, math.MaxInt64)
		if len(keep) == 0 {
			continue
		}
		ns := h.create(ref, s.ls)
		for _, p := range keep {
			h.appendSample(ns, p.T, p.V)
		}
		if iv := oldTombs[ref]; iv != nil {
			h.tombs[ref] = iv
		}
	}
}

// filterTombstones removes samples covered by any interval.
func filterTombstones(ss []storage.Sample, iv []Interval) []storage.Sample {
	if len(iv) == 0 {
		return ss
	}
	out := ss[:0:0]
	for _, p := range ss {
		dead := false
		for _, i := range iv {
			if p.T >= i.Mint && p.T <= i.Maxt {
				dead = true
				break
			}
		}
		if !dead {
			out = append(out, p)
		}
	}
	return out
}
