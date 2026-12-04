package chunk

import (
	"math"
	"math/rand"
	"testing"
)

type sample struct {
	t int64
	v float64
}

func encode(t *testing.T, ss []sample) []byte {
	t.Helper()
	e := NewEncoder()
	for _, s := range ss {
		if err := e.Append(s.t, s.v); err != nil {
			t.Fatalf("append %v: %v", s, err)
		}
	}
	return e.Bytes()
}

func decode(t *testing.T, b []byte) []sample {
	t.Helper()
	var out []sample
	it := NewIterator(b)
	for it.Next() {
		ts, v := it.At()
		out = append(out, sample{ts, v})
	}
	if it.Err() != nil {
		t.Fatalf("decode: %v", it.Err())
	}
	return out
}

func roundTrip(t *testing.T, ss []sample) {
	t.Helper()
	got := decode(t, encode(t, ss))
	if len(got) != len(ss) {
		t.Fatalf("got %d samples, want %d", len(got), len(ss))
	}
	for i := range ss {
		if got[i].t != ss[i].t || math.Float64bits(got[i].v) != math.Float64bits(ss[i].v) {
			t.Fatalf("sample %d: got %v want %v", i, got[i], ss[i])
		}
	}
}

// The paper's worked example (figure 2 and section 4.1.1): timestamps
// 02:00:00 (header), 02:01:02, 02:02:02, 02:03:02 give deltas 62, 60, 60,
// so the delta-of-delta of the third sample is -2, coded as '10' plus
// seven bits, and the fourth is 0, coded as a single '0' bit. A repeated
// value is a single '0' bit; 12 after 24 (and 24 after 12) is an XOR with
// a new window.
func TestPaperExample(t *testing.T) {
	var spans []Span
	e := NewEncoder()
	e.SetTrace(func(s Span) { spans = append(spans, s) })
	for i, ts := range []int64{62, 122, 182, 242} {
		v := []float64{12, 12, 24, 24}[i]
		if err := e.Append(ts, v); err != nil {
			t.Fatal(err)
		}
	}
	want := []struct {
		kind string
		n    int
	}{
		{"t0", 64}, {"v0", 64},
		{"dod", 2 + 7}, {"xor", 1}, // first delta 60 against zero: '10' + 7 bits
		{"dod", 1}, {"xor", 2 + 5 + 6 + 1}, // 12 -> 24 differs in one bit
		{"dod", 1}, {"xor", 1},
	}
	if len(spans) != len(want) {
		t.Fatalf("got %d spans, want %d: %+v", len(spans), len(want), spans)
	}
	for i, w := range want {
		if spans[i].Kind != w.kind || spans[i].Len != w.n {
			t.Errorf("span %d: got %s/%d want %s/%d", i, spans[i].Kind, spans[i].Len, w.kind, w.n)
		}
	}
	// 12 = 0x4028000000000000, 24 = 0x4038000000000000: XOR has 11
	// leading zeros and one meaningful bit.
	if spans[5].Detail != "v = 24, new window: 11 leading zeros, 1 bits" {
		t.Errorf("detail: %s", spans[5].Detail)
	}
	roundTrip(t, []sample{{62, 12}, {122, 12}, {182, 24}, {242, 24}})
}

func TestDodBuckets(t *testing.T) {
	// One delta-of-delta at each bucket edge, both signs.
	for _, dod := range []int64{0, 1, -1, 64, -63, 65, -64, 256, -255, 257, -256, 2048, -2047, 2049, -2048, math.MaxInt32 - 1<<30, -(1 << 30) + 1} {
		base := int64(1 << 40)
		ss := []sample{{base, 1}, {base + 1<<30, 2}, {base + 1<<30 + 1<<30 + dod, 3}}
		roundTrip(t, ss)
	}
}

func TestBitExactValues(t *testing.T) {
	vals := []float64{0, math.Copysign(0, -1), 1, 1 + 1e-16, math.Nextafter(1, 2), math.NaN(),
		math.Float64frombits(0x7ff0000000000002), math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64,
		math.MaxFloat64, -1.5, 1e300, 3.141592653589793, 3.141592653589794}
	var ss []sample
	for i, v := range vals {
		ss = append(ss, sample{int64(i) * 15000, v})
	}
	roundTrip(t, ss)
}

// Values whose XOR has 32 or more leading zeros must still round-trip:
// the 5-bit leading-zero field caps at 31.
func TestManyLeadingZeros(t *testing.T) {
	v := 1.0
	var ss []sample
	for i := 0; i < 50; i++ {
		ss = append(ss, sample{int64(i), v})
		v = math.Nextafter(v, 2)
		if i%7 == 0 {
			v = math.Float64frombits(math.Float64bits(v) ^ 1<<33)
		}
	}
	roundTrip(t, ss)
}

func TestRandomRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for trial := 0; trial < 300; trial++ {
		n := 1 + r.Intn(300)
		ts := r.Int63n(1 << 45)
		v := r.Float64() * 100
		ss := make([]sample, 0, n)
		for i := 0; i < n; i++ {
			ss = append(ss, sample{ts, v})
			ts += 1 + r.Int63n(int64(1+trial*100))
			switch r.Intn(4) {
			case 0:
			case 1:
				v += float64(r.Intn(10))
			case 2:
				v = r.NormFloat64() * 1e6
			default:
				v = math.Float64frombits(r.Uint64())
			}
		}
		roundTrip(t, ss)
	}
}

func TestEncoderRejects(t *testing.T) {
	e := NewEncoder()
	_ = e.Append(10, 1)
	if e.Append(10, 1) != ErrOutOfOrder || e.Append(5, 1) != ErrOutOfOrder {
		t.Fatal("duplicate or older timestamps must be rejected")
	}
	if e.Append(10+1<<32, 1) != ErrFull {
		t.Fatal("gap beyond 32-bit delta-of-delta must cut a new chunk")
	}
	if e.Num() != 1 {
		t.Fatal("rejected samples must not change the chunk")
	}
}

// Regular 15 s scrapes of a slowly growing counter compress to about two
// bytes per sample or less.
func TestCompressionOfRegularCounter(t *testing.T) {
	e := NewEncoder()
	v := 0.0
	for i := 0; i < 120; i++ {
		v += 3
		if err := e.Append(int64(i)*15000, v); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.Bytes()); n > 2*120 {
		t.Fatalf("120 samples took %d bytes", n)
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(encodeF([]sample{{1, 2}, {3, 4}, {5, 4}}))
	f.Add([]byte{0, 5, 1, 2, 3})
	f.Fuzz(func(t *testing.T, b []byte) {
		it := NewIterator(b)
		var got []sample
		for it.Next() {
			ts, v := it.At()
			got = append(got, sample{ts, v})
		}
		if it.Err() != nil {
			return
		}
		// A stream that decodes cleanly re-encodes to an equivalent stream.
		e := NewEncoder()
		for _, s := range got {
			if err := e.Append(s.t, s.v); err != nil {
				t.Fatalf("decoded samples do not re-encode: %v", err)
			}
		}
		again := NewIterator(e.Bytes())
		for i := 0; again.Next(); i++ {
			ts, v := again.At()
			if ts != got[i].t || math.Float64bits(v) != math.Float64bits(got[i].v) {
				t.Fatalf("sample %d differs after re-encoding", i)
			}
		}
	})
}

func encodeF(ss []sample) []byte {
	e := NewEncoder()
	for _, s := range ss {
		_ = e.Append(s.t, s.v)
	}
	return e.Bytes()
}
