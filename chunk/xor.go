package chunk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
)

// Errors returned by the encoder and decoder.
var (
	ErrFull       = errors.New("chunk: sample does not fit, cut a new chunk")
	ErrOutOfOrder = errors.New("chunk: timestamps must strictly increase")
	ErrCorrupt    = errors.New("chunk: corrupt bit stream")
)

// MaxSamples is the most samples one chunk can hold (the count is 16 bits).
const MaxSamples = 65535

// Span names a field of the encoded stream, for the visualiser.
type Span struct {
	Sample int    // sample index the field belongs to
	Kind   string // t0, v0, dod, xor
	Start  int    // first bit, counted from the start of the bit stream
	Len    int    // number of bits
	Detail string // human-readable decoding of the field
}

// Encoder builds one chunk. The layout follows the Gorilla paper:
//
//	t0: 64 bits, v0: 64 bits raw IEEE 754
//	each timestamp after: delta-of-delta D with the paper's buckets
//	  '0'                      D == 0
//	  '10'   + 7 bits          D in [-63, 64]
//	  '110'  + 9 bits          D in [-255, 256]
//	  '1110' + 12 bits         D in [-2047, 2048]
//	  '1111' + 32 bits         otherwise
//	each value after: X = bits(v) XOR bits(previous v)
//	  '0'                      X == 0
//	  '10' + meaningful bits   X fits the previous leading/trailing window
//	  '11' + 5 bits leading zeros + 6 bits length + meaningful bits
//
// The first delta is coded as a delta-of-delta against zero. A length of 64
// is written as 0 in the 6-bit field. The chunk is prefixed by a 16-bit
// big-endian sample count.
type Encoder struct {
	w        BitWriter
	num      int
	t, delta int64
	v        uint64
	leading  uint8
	trailing uint8
	trace    func(Span)
}

// NewEncoder returns an empty encoder.
func NewEncoder() *Encoder { return &Encoder{leading: 0xff} }

// SetTrace makes the encoder report every field it writes.
func (e *Encoder) SetTrace(f func(Span)) { e.trace = f }

// Num returns the number of samples encoded.
func (e *Encoder) Num() int { return e.num }

// Append adds a sample. It returns ErrFull when the timestamp gap cannot be
// coded in this chunk; the caller then starts a new chunk.
func (e *Encoder) Append(t int64, v float64) error {
	if e.num >= MaxSamples {
		return ErrFull
	}
	vb := math.Float64bits(v)
	if e.num == 0 {
		start := e.w.Len()
		e.w.WriteBits(uint64(t), 64)
		e.spanAt(0, "t0", start, fmt.Sprintf("t = %d", t))
		start = e.w.Len()
		e.w.WriteBits(vb, 64)
		e.spanAt(0, "v0", start, fmt.Sprintf("v = %g", v))
		e.t, e.v, e.num = t, vb, 1
		return nil
	}
	if t <= e.t {
		return ErrOutOfOrder
	}
	delta := t - e.t
	dod := delta - e.delta
	if dod < math.MinInt32 || dod > math.MaxInt32 || delta < 0 {
		return ErrFull
	}
	e.writeDod(dod)
	e.writeXOR(vb, v)
	e.t, e.delta, e.v = t, delta, vb
	e.num++
	return nil
}

func (e *Encoder) writeDod(dod int64) {
	start := e.w.Len()
	switch {
	case dod == 0:
		e.w.WriteBits(0, 1)
	case dod >= -63 && dod <= 64:
		e.w.WriteBits(0b10, 2)
		e.w.WriteBits(uint64(dod), 7)
	case dod >= -255 && dod <= 256:
		e.w.WriteBits(0b110, 3)
		e.w.WriteBits(uint64(dod), 9)
	case dod >= -2047 && dod <= 2048:
		e.w.WriteBits(0b1110, 4)
		e.w.WriteBits(uint64(dod), 12)
	default:
		e.w.WriteBits(0b1111, 4)
		e.w.WriteBits(uint64(dod), 32)
	}
	e.spanAt(e.num, "dod", start, fmt.Sprintf("delta of delta = %d", dod))
}

func (e *Encoder) writeXOR(vb uint64, v float64) {
	start := e.w.Len()
	x := vb ^ e.v
	if x == 0 {
		e.w.WriteBits(0, 1)
		e.spanAt(e.num, "xor", start, fmt.Sprintf("v = %g, same as before", v))
		return
	}
	e.w.WriteBits(1, 1)
	lead := uint8(bits.LeadingZeros64(x))
	trail := uint8(bits.TrailingZeros64(x))
	if lead >= 32 {
		lead = 31 // the field is 5 bits wide
	}
	if e.leading != 0xff && lead >= e.leading && trail >= e.trailing {
		e.w.WriteBits(0, 1)
		n := 64 - int(e.leading) - int(e.trailing)
		e.w.WriteBits(x>>e.trailing, n)
		e.spanAt(e.num, "xor", start, fmt.Sprintf("v = %g, %d bits in the previous window", v, n))
		return
	}
	e.leading, e.trailing = lead, trail
	sig := 64 - int(lead) - int(trail)
	e.w.WriteBits(1, 1)
	e.w.WriteBits(uint64(lead), 5)
	e.w.WriteBits(uint64(sig), 6)
	e.w.WriteBits(x>>trail, sig)
	e.spanAt(e.num, "xor", start, fmt.Sprintf("v = %g, new window: %d leading zeros, %d bits", v, lead, sig))
}

func (e *Encoder) spanAt(sample int, kind string, start int, detail string) {
	if e.trace != nil {
		e.trace(Span{Sample: sample, Kind: kind, Start: start, Len: e.w.Len() - start, Detail: detail})
	}
}

// Bytes returns a copy of the chunk: 2-byte count, then the bit stream.
func (e *Encoder) Bytes() []byte {
	out := make([]byte, 2+len(e.w.b))
	binary.BigEndian.PutUint16(out, uint16(e.num))
	copy(out[2:], e.w.b)
	return out
}

// Iterator decodes a chunk.
type Iterator struct {
	r        BitReader
	n, i     int
	t, delta int64
	v        uint64
	leading  uint8
	trailing uint8
	window   bool
	err      error
}

// NewIterator decodes the chunk in b.
func NewIterator(b []byte) *Iterator {
	it := &Iterator{}
	if len(b) < 2 {
		it.err = ErrCorrupt
		return it
	}
	it.n = int(binary.BigEndian.Uint16(b))
	it.r = BitReader{b: b[2:]}
	return it
}

// Next advances to the next sample.
func (it *Iterator) Next() bool {
	if it.err != nil || it.i >= it.n {
		return false
	}
	if it.i == 0 {
		t, err := it.r.ReadBits(64)
		if err != nil {
			return it.fail(err)
		}
		v, err := it.r.ReadBits(64)
		if err != nil {
			return it.fail(err)
		}
		it.t, it.v = int64(t), v
		it.i++
		return true
	}
	dod, err := it.readDod()
	if err != nil {
		return it.fail(err)
	}
	delta := it.delta + dod
	if delta <= 0 {
		return it.fail(ErrCorrupt)
	}
	if err := it.readXOR(); err != nil {
		return it.fail(err)
	}
	it.delta = delta
	it.t += delta
	it.i++
	return true
}

func (it *Iterator) fail(err error) bool {
	if err == ErrShort {
		err = ErrCorrupt
	}
	it.err = err
	return false
}

func (it *Iterator) readDod() (int64, error) {
	var prefix int
	for prefix < 4 {
		b, err := it.r.ReadBit()
		if err != nil {
			return 0, err
		}
		if !b {
			break
		}
		prefix++
	}
	sz := [...]int{0, 7, 9, 12, 32}[prefix]
	if sz == 0 {
		return 0, nil
	}
	raw, err := it.r.ReadBits(sz)
	if err != nil {
		return 0, err
	}
	if sz == 32 {
		return int64(int32(uint32(raw))), nil
	}
	v := int64(raw)
	if v > 1<<uint(sz-1) {
		v -= 1 << uint(sz)
	}
	return v, nil
}

func (it *Iterator) readXOR() error {
	b, err := it.r.ReadBit()
	if err != nil {
		return err
	}
	if !b {
		return nil
	}
	b, err = it.r.ReadBit()
	if err != nil {
		return err
	}
	if b {
		lead, err := it.r.ReadBits(5)
		if err != nil {
			return err
		}
		sig, err := it.r.ReadBits(6)
		if err != nil {
			return err
		}
		if sig == 0 {
			sig = 64
		}
		if lead+sig > 64 {
			return ErrCorrupt
		}
		it.leading, it.trailing, it.window = uint8(lead), uint8(64-lead-sig), true
	} else if !it.window {
		return ErrCorrupt // no window has been set yet
	}
	n := 64 - int(it.leading) - int(it.trailing)
	x, err := it.r.ReadBits(n)
	if err != nil {
		return err
	}
	it.v ^= x << it.trailing
	return nil
}

// At returns the current sample.
func (it *Iterator) At() (int64, float64) { return it.t, math.Float64frombits(it.v) }

// Err returns the decoding error, if any.
func (it *Iterator) Err() error { return it.err }
