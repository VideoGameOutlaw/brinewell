// Package tsdb is the storage engine: a write-ahead log, an in-memory head
// block, immutable on-disk blocks, compaction, retention and deletes.
package tsdb

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// WAL record types (first payload byte).
const (
	recSeries     = 1
	recSamples    = 2
	recTombstones = 3
)

var errBadRecord = errors.New("tsdb: malformed WAL record")

type refSeries struct {
	ref uint64
	ls  labels.Labels
}

type refSample struct {
	ref uint64
	t   int64
	v   float64
}

type refTombstone struct {
	ref        uint64
	mint, maxt int64
}

// Interval is an inclusive time range.
type Interval struct{ Mint, Maxt int64 }

func appendString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func encodeSeries(ss []refSeries) []byte {
	b := []byte{recSeries}
	b = binary.AppendUvarint(b, uint64(len(ss)))
	for _, s := range ss {
		b = binary.AppendUvarint(b, s.ref)
		b = binary.AppendUvarint(b, uint64(len(s.ls)))
		for _, l := range s.ls {
			b = appendString(b, l.Name)
			b = appendString(b, l.Value)
		}
	}
	return b
}

func encodeSamples(ss []refSample) []byte {
	b := []byte{recSamples}
	b = binary.AppendUvarint(b, uint64(len(ss)))
	for _, s := range ss {
		b = binary.AppendUvarint(b, s.ref)
		b = binary.AppendVarint(b, s.t)
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(s.v))
	}
	return b
}

func encodeTombstones(ts []refTombstone) []byte {
	b := []byte{recTombstones}
	b = binary.AppendUvarint(b, uint64(len(ts)))
	for _, t := range ts {
		b = binary.AppendUvarint(b, t.ref)
		b = binary.AppendVarint(b, t.mint)
		b = binary.AppendVarint(b, t.maxt)
	}
	return b
}

// decoder reads varints and strings, remembering the first error.
type decoder struct {
	b   []byte
	err error
}

func (d *decoder) uvarint() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.err = errBadRecord
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) varint() int64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Varint(d.b)
	if n <= 0 {
		d.err = errBadRecord
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) u64() uint64 {
	if d.err != nil || len(d.b) < 8 {
		d.err = errBadRecord
		return 0
	}
	v := binary.LittleEndian.Uint64(d.b)
	d.b = d.b[8:]
	return v
}

func (d *decoder) str() string {
	n := d.uvarint()
	if d.err != nil || uint64(len(d.b)) < n {
		d.err = errBadRecord
		return ""
	}
	s := string(d.b[:n])
	d.b = d.b[n:]
	return s
}

// count reads a length and rejects one larger than the bytes left could
// hold, so a damaged record cannot make us allocate without bound.
func (d *decoder) count() int {
	n := d.uvarint()
	if n > uint64(len(d.b)) {
		d.err = errBadRecord
		return 0
	}
	return int(n)
}

type walRecord struct {
	series     []refSeries
	samples    []refSample
	tombstones []refTombstone
}

func decodeRecord(b []byte) (walRecord, error) {
	var r walRecord
	if len(b) == 0 {
		return r, errBadRecord
	}
	d := &decoder{b: b[1:]}
	switch b[0] {
	case recSeries:
		for n := d.count(); n > 0 && d.err == nil; n-- {
			ref := d.uvarint()
			ls := make([]labels.Label, 0, 4)
			for k := d.count(); k > 0 && d.err == nil; k-- {
				name := d.str()
				ls = append(ls, labels.Label{Name: name, Value: d.str()})
			}
			r.series = append(r.series, refSeries{ref, labels.New(ls...)})
		}
	case recSamples:
		for n := d.count(); n > 0 && d.err == nil; n-- {
			ref := d.uvarint()
			t := d.varint()
			r.samples = append(r.samples, refSample{ref, t, math.Float64frombits(d.u64())})
		}
	case recTombstones:
		for n := d.count(); n > 0 && d.err == nil; n-- {
			ref := d.uvarint()
			mint := d.varint()
			r.tombstones = append(r.tombstones, refTombstone{ref, mint, d.varint()})
		}
	default:
		return r, errBadRecord
	}
	if d.err == nil && len(d.b) != 0 {
		d.err = errBadRecord
	}
	return r, d.err
}
