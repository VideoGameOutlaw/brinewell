// Package labels holds label sets and label matchers.
package labels

import (
	"sort"
	"strconv"
	"strings"
)

// MetricName is the label that carries a series' metric name.
const MetricName = "__name__"

// Label is one name/value pair.
type Label struct{ Name, Value string }

// Labels is a label set sorted by name. Empty values are never stored.
type Labels []Label

// New sorts the given labels and drops those with empty values.
func New(ls ...Label) Labels {
	out := make(Labels, 0, len(ls))
	for _, l := range ls {
		if l.Value != "" {
			out = append(out, l)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FromStrings builds a label set from name, value pairs.
func FromStrings(kv ...string) Labels {
	ls := make([]Label, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		ls = append(ls, Label{kv[i], kv[i+1]})
	}
	return New(ls...)
}

// FromMap builds a label set from a map.
func FromMap(m map[string]string) Labels {
	ls := make([]Label, 0, len(m))
	for k, v := range m {
		ls = append(ls, Label{k, v})
	}
	return New(ls...)
}

// Map returns the labels as a map.
func (ls Labels) Map() map[string]string {
	m := make(map[string]string, len(ls))
	for _, l := range ls {
		m[l.Name] = l.Value
	}
	return m
}

// Get returns the value of a label, or "" if absent.
func (ls Labels) Get(name string) string {
	for _, l := range ls {
		if l.Name == name {
			return l.Value
		}
	}
	return ""
}

// String formats the set the way Prometheus prints series:
// name{a="1", b="2"}.
func (ls Labels) String() string {
	var b strings.Builder
	name := ls.Get(MetricName)
	b.WriteString(name)
	b.WriteByte('{')
	first := true
	for _, l := range ls {
		if l.Name == MetricName {
			continue
		}
		if !first {
			b.WriteString(", ")
		}
		first = false
		b.WriteString(l.Name)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(l.Value))
	}
	b.WriteByte('}')
	return b.String()
}

// Key returns an unambiguous string key for the set, for use in maps.
func (ls Labels) Key() string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.Name)
		b.WriteByte(0xff)
		b.WriteString(l.Value)
		b.WriteByte(0xfe)
	}
	return b.String()
}

// Compare orders label sets by name, then value, pair by pair.
func Compare(a, b Labels) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := strings.Compare(a[i].Name, b[i].Name); c != 0 {
			return c
		}
		if c := strings.Compare(a[i].Value, b[i].Value); c != 0 {
			return c
		}
	}
	return len(a) - len(b)
}

// Equal reports whether two sets are identical.
func Equal(a, b Labels) bool { return Compare(a, b) == 0 }

// Copy returns a copy that does not share memory with ls.
func (ls Labels) Copy() Labels { return append(Labels(nil), ls...) }

// WithoutName returns the set without __name__.
func (ls Labels) WithoutName() Labels { return ls.Drop(MetricName) }

// Keep returns only the named labels.
func (ls Labels) Keep(names ...string) Labels {
	out := Labels{}
	for _, l := range ls {
		for _, n := range names {
			if l.Name == n {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// Drop returns the set without the named labels.
func (ls Labels) Drop(names ...string) Labels {
	out := Labels{}
outer:
	for _, l := range ls {
		for _, n := range names {
			if l.Name == n {
				continue outer
			}
		}
		out = append(out, l)
	}
	return out
}

// Set returns a copy with name set to value (removed if value is empty).
func (ls Labels) Set(name, value string) Labels {
	out := ls.Drop(name)
	if value == "" {
		return out
	}
	i := sort.Search(len(out), func(i int) bool { return out[i].Name >= name })
	out = append(out, Label{})
	copy(out[i+1:], out[i:])
	out[i] = Label{name, value}
	return out
}
