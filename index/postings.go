// Package index holds the inverted index pieces: sorted postings lists,
// their set operations, the symbol table, and matcher resolution.
package index

import (
	"sort"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// Intersect returns the IDs present in both sorted lists.
func Intersect(a, b []uint64) []uint64 {
	out := make([]uint64, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// Union merges sorted lists, removing duplicates.
func Union(lists ...[]uint64) []uint64 {
	switch len(lists) {
	case 0:
		return nil
	case 1:
		return append([]uint64(nil), lists[0]...)
	}
	mid := len(lists) / 2
	a, b := Union(lists[:mid]...), Union(lists[mid:]...)
	out := make([]uint64, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j == len(b) || (i < len(a) && a[i] < b[j]):
			out = append(out, a[i])
			i++
		case i == len(a) || b[j] < a[i]:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// Subtract returns the IDs of a that are not in b.
func Subtract(a, b []uint64) []uint64 {
	out := make([]uint64, 0, len(a))
	j := 0
	for _, x := range a {
		for j < len(b) && b[j] < x {
			j++
		}
		if j < len(b) && b[j] == x {
			continue
		}
		out = append(out, x)
	}
	return out
}

// Reader is what Select needs from an index.
type Reader interface {
	Postings(name, value string) []uint64 // sorted series IDs
	LabelValues(name string) []string     // sorted
	AllPostings() []uint64                // every series, sorted
}

// Select resolves matchers to the sorted IDs of matching series. As in
// Prometheus, a matcher that matches the empty string also selects series
// that lack the label: those are found by subtracting the series whose
// value does not match.
func Select(r Reader, ms ...*labels.Matcher) []uint64 {
	var result []uint64
	started := false
	var subtract [][]uint64
	for _, m := range ms {
		var matching, failing [][]uint64
		for _, v := range r.LabelValues(m.Name) {
			if m.Matches(v) {
				matching = append(matching, r.Postings(m.Name, v))
			} else {
				failing = append(failing, r.Postings(m.Name, v))
			}
		}
		if m.Matches("") {
			subtract = append(subtract, Union(failing...))
			continue
		}
		u := Union(matching...)
		if !started {
			result, started = u, true
		} else {
			result = Intersect(result, u)
		}
	}
	if !started {
		result = r.AllPostings()
	}
	for _, s := range subtract {
		result = Subtract(result, s)
	}
	return result
}

// Symbols interns strings into a sorted table.
type Symbols struct {
	list []string
	pos  map[string]uint32
}

// NewSymbols builds a table from any strings; duplicates are removed.
func NewSymbols(strs []string) *Symbols {
	set := map[string]bool{}
	for _, s := range strs {
		set[s] = true
	}
	list := make([]string, 0, len(set))
	for s := range set {
		list = append(list, s)
	}
	sort.Strings(list)
	return SymbolsFromSorted(list)
}

// SymbolsFromSorted wraps an already sorted, de-duplicated list.
func SymbolsFromSorted(list []string) *Symbols {
	pos := make(map[string]uint32, len(list))
	for i, s := range list {
		pos[s] = uint32(i)
	}
	return &Symbols{list: list, pos: pos}
}

// Ref returns the index of s.
func (s *Symbols) Ref(str string) (uint32, bool) {
	r, ok := s.pos[str]
	return r, ok
}

// List returns the sorted strings.
func (s *Symbols) List() []string { return s.list }
