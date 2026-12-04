// Package chunk implements the Gorilla compression scheme from Pelkonen et
// al., "Gorilla: A Fast, Scalable, In-Memory Time Series Database" (VLDB
// 2015): delta-of-delta timestamps and XOR-compressed float values.
package chunk

import "errors"

// ErrShort means the bit stream ended before a field was complete.
var ErrShort = errors.New("chunk: bit stream too short")

// BitWriter appends bits most-significant first.
type BitWriter struct {
	b []byte
	n uint64 // bits written
}

// WriteBits appends the low n bits of v, most significant first.
func (w *BitWriter) WriteBits(v uint64, n int) {
	v <<= uint(64 - n)
	for n > 0 {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		free := 8 - int(w.n%8)
		take := free
		if n < take {
			take = n
		}
		w.b[len(w.b)-1] |= byte(v>>uint(64-take)) << uint(free-take)
		v <<= uint(take)
		n -= take
		w.n += uint64(take)
	}
}

// Len returns the number of bits written.
func (w *BitWriter) Len() int { return int(w.n) }

// Bytes returns the written bytes; the last byte is zero-padded.
func (w *BitWriter) Bytes() []byte { return w.b }

// BitReader reads bits most-significant first.
type BitReader struct {
	b   []byte
	pos uint64
}

// ReadBit reads one bit.
func (r *BitReader) ReadBit() (bool, error) {
	v, err := r.ReadBits(1)
	return v == 1, err
}

// ReadBits reads n bits (n <= 64) into the low bits of the result.
func (r *BitReader) ReadBits(n int) (uint64, error) {
	if r.pos+uint64(n) > uint64(len(r.b))*8 {
		return 0, ErrShort
	}
	var v uint64
	for n > 0 {
		off := int(r.pos % 8)
		avail := 8 - off
		take := avail
		if n < take {
			take = n
		}
		bits := (r.b[r.pos/8] >> uint(avail-take)) & byte(1<<uint(take)-1)
		v = v<<uint(take) | uint64(bits)
		n -= take
		r.pos += uint64(take)
	}
	return v, nil
}
