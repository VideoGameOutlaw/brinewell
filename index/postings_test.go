package index

import (
	"math/rand"
	"sort"
	"testing"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

func randList(r *rand.Rand) []uint64 {
	set := map[uint64]bool{}
	for i := r.Intn(40); i > 0; i-- {
		set[uint64(r.Intn(60))] = true
	}
	out := []uint64{}
	for k := range set {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func toSet(l []uint64) map[uint64]bool {
	m := map[uint64]bool{}
	for _, x := range l {
		m[x] = true
	}
	return m
}

func sorted(m map[uint64]bool) []uint64 {
	out := []uint64{}
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func eq(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSetOpsAgainstMaps(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for i := 0; i < 2000; i++ {
		a, b, c := randList(r), randList(r), randList(r)
		sa, sb, sc := toSet(a), toSet(b), toSet(c)
		inter, uni, sub := map[uint64]bool{}, map[uint64]bool{}, map[uint64]bool{}
		for k := range sa {
			uni[k] = true
			if sb[k] {
				inter[k] = true
			} else {
				sub[k] = true
			}
		}
		for k := range sb {
			uni[k] = true
		}
		for k := range sc {
			uni[k] = true
		}
		if !eq(Intersect(a, b), sorted(inter)) {
			t.Fatalf("intersect %v %v = %v", a, b, Intersect(a, b))
		}
		if !eq(Union(a, b, c), sorted(uni)) {
			t.Fatalf("union %v %v %v", a, b, c)
		}
		if !eq(Subtract(a, b), sorted(sub)) {
			t.Fatalf("subtract %v %v", a, b)
		}
	}
	if !eq(Intersect([]uint64{1, 2, 3, 4, 5, 6}, []uint64{2, 3, 4, 5}), []uint64{2, 3, 4, 5}) {
		t.Fatal("adjacent matches")
	}
}

type memIndex struct{ series []labels.Labels }

func (m memIndex) Postings(n, v string) []uint64 {
	var out []uint64
	for i, s := range m.series {
		if s.Get(n) == v {
			out = append(out, uint64(i))
		}
	}
	return out
}

func (m memIndex) LabelValues(n string) []string {
	set := map[string]bool{}
	for _, s := range m.series {
		if v := s.Get(n); v != "" {
			set[v] = true
		}
	}
	var out []string
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func (m memIndex) AllPostings() []uint64 {
	var out []uint64
	for i := range m.series {
		out = append(out, uint64(i))
	}
	return out
}

func TestSelectMatchesBruteForce(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	vals := []string{"", "a", "b", "ab", "c"}
	var idx memIndex
	for i := 0; i < 80; i++ {
		idx.series = append(idx.series, labels.FromStrings("x", vals[r.Intn(5)], "y", vals[r.Intn(5)], "z", vals[r.Intn(5)]))
	}
	types := []labels.MatchType{labels.MatchEqual, labels.MatchNotEqual, labels.MatchRegexp, labels.MatchNotRegexp}
	pats := []string{"", "a", "a.*", "b|c", ".+", ".*"}
	for i := 0; i < 3000; i++ {
		var ms []*labels.Matcher
		for j := r.Intn(3) + 1; j > 0; j-- {
			ms = append(ms, labels.MustMatcher(types[r.Intn(4)], []string{"x", "y", "z", "w"}[r.Intn(4)], pats[r.Intn(len(pats))]))
		}
		var want []uint64
		for id, s := range idx.series {
			ok := true
			for _, m := range ms {
				ok = ok && m.MatchesLabels(s)
			}
			if ok {
				want = append(want, uint64(id))
			}
		}
		if got := Select(idx, ms...); !eq(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("%v: got %v want %v", ms, got, want)
		}
	}
}
