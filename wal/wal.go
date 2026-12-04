// Package wal is an append-only write-ahead log of CRC-protected records,
// split into numbered segment files.
//
// Each record is framed as
//
//	length  uint32 little endian (payload bytes, 1 .. MaxRecord)
//	crc     uint32 little endian, CRC-32C of the length bytes and payload
//	payload
//
// Replay reads segments in order and stops at the first frame that is
// short, has an impossible length or fails its checksum. Everything from
// that point on is cut off: the segment is truncated and later segments
// are removed, so the surviving log is always a prefix of what was written.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"path"
	"strconv"

	"github.com/VideoGameOutlaw/brinewell/vfs"
)

// MaxRecord is the largest payload accepted. It is a variable only so that
// tests can lower it.
var MaxRecord = 64 << 20

const headerLen = 8

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrCorrupt marks a damaged frame.
var ErrCorrupt = errors.New("wal: corrupt record")

// ErrRecordSize is returned by Log, before anything is written, for an
// empty record or one larger than MaxRecord.
var ErrRecordSize = errors.New("wal: record size out of range")

// AppendFrame appends one framed record to buf.
func AppendFrame(buf, payload []byte) []byte {
	var h [headerLen]byte
	binary.LittleEndian.PutUint32(h[:4], uint32(len(payload)))
	crc := crc32.Update(crc32.Checksum(h[:4], castagnoli), castagnoli, payload)
	binary.LittleEndian.PutUint32(h[4:], crc)
	buf = append(buf, h[:]...)
	return append(buf, payload...)
}

// Reader walks the frames of one segment's bytes.
type Reader struct {
	b   []byte
	off int
	rec []byte
	err error
}

// NewReader reads frames from b.
func NewReader(b []byte) *Reader { return &Reader{b: b} }

// Next moves to the next record. It returns false at the end of the data
// or at the first damaged frame (then Err is ErrCorrupt).
func (r *Reader) Next() bool {
	if r.err != nil || r.off == len(r.b) {
		return false
	}
	rest := r.b[r.off:]
	if len(rest) < headerLen {
		r.err = ErrCorrupt
		return false
	}
	n := binary.LittleEndian.Uint32(rest[:4])
	if n == 0 || int(n) > MaxRecord || uint64(len(rest)-headerLen) < uint64(n) {
		r.err = ErrCorrupt
		return false
	}
	payload := rest[headerLen : headerLen+int(n)]
	crc := crc32.Update(crc32.Checksum(rest[:4], castagnoli), castagnoli, payload)
	if crc != binary.LittleEndian.Uint32(rest[4:8]) {
		r.err = ErrCorrupt
		return false
	}
	r.rec = payload
	r.off += headerLen + int(n)
	return true
}

// Record returns the current payload.
func (r *Reader) Record() []byte { return r.rec }

// Offset returns the end of the last good record.
func (r *Reader) Offset() int { return r.off }

// Err returns ErrCorrupt if reading stopped at a damaged frame.
func (r *Reader) Err() error { return r.err }

// WAL is an open log, appending to its newest segment.
type WAL struct {
	fs     vfs.FS
	dir    string
	seg    int
	f      vfs.File
	noSync bool
}

func segName(dir string, n int) string { return path.Join(dir, fmt.Sprintf("%08d", n)) }

// Segments lists the segment numbers in dir, ascending.
func Segments(fs vfs.FS, dir string) ([]int, error) {
	names, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []int
	for _, n := range names {
		if v, err := strconv.Atoi(n); err == nil && len(n) == 8 {
			out = append(out, v)
		}
	}
	return out, nil
}

// Replay calls fn for every intact record, in order, then repairs the log
// so that it ends after the last intact record. It reports how many bytes
// were cut off.
func Replay(fs vfs.FS, dir string, fn func(rec []byte) error) (cut int, err error) {
	if err := fs.MkdirAll(dir); err != nil {
		return 0, err
	}
	segs, err := Segments(fs, dir)
	if err != nil {
		return 0, err
	}
	for i, s := range segs {
		b, err := fs.ReadFile(segName(dir, s))
		if err != nil {
			return 0, err
		}
		r := NewReader(b)
		for r.Next() {
			if err := fn(r.Record()); err != nil {
				return 0, err
			}
		}
		if r.Err() == nil {
			continue
		}
		cut = len(b) - r.Offset()
		if err := fs.Truncate(segName(dir, s), int64(r.Offset())); err != nil {
			return 0, err
		}
		for _, later := range segs[i+1:] {
			b, _ := fs.ReadFile(segName(dir, later))
			cut += len(b)
			if err := fs.RemoveAll(segName(dir, later)); err != nil {
				return 0, err
			}
		}
		return cut, nil
	}
	return 0, nil
}

// Open opens the log for appending to its newest segment (creating
// segment 1 if there is none). Call Replay first.
func Open(fs vfs.FS, dir string, noSync bool) (*WAL, error) {
	if err := fs.MkdirAll(dir); err != nil {
		return nil, err
	}
	segs, err := Segments(fs, dir)
	if err != nil {
		return nil, err
	}
	w := &WAL{fs: fs, dir: dir, seg: 1, noSync: noSync}
	if len(segs) > 0 {
		w.seg = segs[len(segs)-1]
	}
	w.f, err = fs.OpenAppend(segName(dir, w.seg))
	if err != nil {
		return nil, err
	}
	return w, nil
}

// Log writes the records as one write and syncs. When it returns nil the
// records are durable.
func (w *WAL) Log(recs ...[]byte) error {
	var buf []byte
	for _, r := range recs {
		if len(r) == 0 || len(r) > MaxRecord {
			return fmt.Errorf("%w: %d bytes", ErrRecordSize, len(r))
		}
		buf = AppendFrame(buf, r)
	}
	if _, err := w.f.Write(buf); err != nil {
		return err
	}
	if w.noSync {
		return nil
	}
	return w.f.Sync()
}

// Segment returns the number of the segment being written.
func (w *WAL) Segment() int { return w.seg }

// NextSegment closes the current segment and starts a new one.
func (w *WAL) NextSegment() error {
	if err := w.f.Sync(); err != nil {
		return err
	}
	w.f.Close()
	w.seg++
	f, err := w.fs.Create(segName(w.dir, w.seg))
	if err != nil {
		return err
	}
	w.f = f
	return nil
}

// RemoveBefore deletes every segment numbered below n.
func (w *WAL) RemoveBefore(n int) error {
	segs, err := Segments(w.fs, w.dir)
	if err != nil {
		return err
	}
	for _, s := range segs {
		if s < n {
			if err := w.fs.RemoveAll(segName(w.dir, s)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Close syncs and closes the log.
func (w *WAL) Close() error {
	if err := w.f.Sync(); err != nil {
		return err
	}
	return w.f.Close()
}
