package wal

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/vfs"
)

func payloads(n int) [][]byte {
	var out [][]byte
	for i := 0; i < n; i++ {
		out = append(out, bytes.Repeat([]byte{byte('a' + i%26)}, 1+i*7%40))
	}
	return out
}

func replayAll(t *testing.T, fs vfs.FS) [][]byte {
	t.Helper()
	var got [][]byte
	if _, err := Replay(fs, "wal", func(r []byte) error {
		got = append(got, append([]byte(nil), r...))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRoundTripAcrossSegments(t *testing.T) {
	fs := vfs.NewMem()
	w, err := Open(fs, "wal", false)
	if err != nil {
		t.Fatal(err)
	}
	ps := payloads(30)
	for i, p := range ps {
		if err := w.Log(p); err != nil {
			t.Fatal(err)
		}
		if i%10 == 9 {
			if err := w.NextSegment(); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := replayAll(t, fs)
	if len(got) != len(ps) {
		t.Fatalf("got %d records", len(got))
	}
	for i := range ps {
		if !bytes.Equal(got[i], ps[i]) {
			t.Fatalf("record %d differs", i)
		}
	}
}

// Every crash point, in every crash mode, leaves a prefix of the records
// that contains every acknowledged one.
func TestCrashAtEveryByte(t *testing.T) {
	ps := payloads(12)
	probe := vfs.NewMem()
	w, _ := Open(probe, "wal", false)
	for i, p := range ps {
		_ = w.Log(p)
		if i == 5 {
			_ = w.NextSegment()
		}
	}
	total := probe.Used()
	for _, mode := range []vfs.CrashMode{vfs.KeepUnsynced, vfs.DropUnsynced, vfs.GarbageUnsynced} {
		for budget := int64(0); budget <= total; budget++ {
			fs := vfs.NewMem()
			fs.SetBudget(budget)
			acked := 0
			if w, err := Open(fs, "wal", false); err == nil {
				for i, p := range ps {
					if w.Log(p) != nil {
						break
					}
					acked++
					if i == 5 && w.NextSegment() != nil {
						break
					}
				}
			}
			after := fs.AfterCrash(mode)
			got := replayAll(t, after)
			if len(got) < acked || len(got) > len(ps) {
				t.Fatalf("mode %d budget %d: %d records recovered, %d acknowledged", mode, budget, len(got), acked)
			}
			for i := range got {
				if !bytes.Equal(got[i], ps[i]) {
					t.Fatalf("mode %d budget %d: record %d corrupt", mode, budget, i)
				}
			}
			// The repaired log replays the same records and can be appended to.
			again := replayAll(t, after)
			if len(again) != len(got) {
				t.Fatalf("second replay differs")
			}
			w2, err := Open(after, "wal", false)
			if err != nil || w2.Log([]byte("next")) != nil {
				t.Fatalf("cannot append after recovery: %v", err)
			}
			if final := replayAll(t, after); len(final) != len(got)+1 {
				t.Fatalf("mode %d budget %d: append after repair lost: %d", mode, budget, len(final))
			}
		}
	}
}

func TestRejectsDamage(t *testing.T) {
	var b []byte
	for _, p := range payloads(3) {
		b = AppendFrame(b, p)
	}
	for i := range b {
		c := append([]byte(nil), b...)
		c[i] ^= 0x10
		r := NewReader(c)
		n := 0
		for r.Next() {
			n++
		}
		if r.Err() == nil && n == 3 {
			t.Fatalf("flipped byte %d went unnoticed", i)
		}
	}
}

func FuzzReader(f *testing.F) {
	f.Add(AppendFrame(AppendFrame(nil, []byte("hello")), []byte("x")))
	f.Add([]byte{1, 0, 0, 0, 0, 0, 0, 0, 9})
	f.Fuzz(func(t *testing.T, b []byte) {
		r := NewReader(b)
		var rebuilt []byte
		for r.Next() {
			rebuilt = AppendFrame(rebuilt, r.Record())
		}
		// The records read must be exactly the bytes before Offset.
		if !bytes.Equal(rebuilt, b[:r.Offset()]) {
			t.Fatal(fmt.Sprintf("re-framed records differ from the input prefix (offset %d)", r.Offset()))
		}
		if r.Err() == nil && r.Offset() != len(b) {
			t.Fatal("clean stop before the end")
		}
	})
}
