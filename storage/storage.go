// Package storage defines the series data passed from storage to the query
// engine, and a plain-slice store used as the reference in tests.
package storage

import (
	"math"
	"sort"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// StaleNaN is the NaN bit pattern Prometheus uses as a staleness marker.
const StaleNaN uint64 = 0x7ff0000000000002

// IsStale reports whether v is the staleness marker.
func IsStale(v float64) bool { return math.Float64bits(v) == StaleNaN }

// Stale returns the staleness marker.
func Stale() float64 { return math.Float64frombits(StaleNaN) }

// Sample is one point. T is in milliseconds since the Unix epoch.
type Sample struct {
	T int64
	V float64
}

// Series is a label set with its samples in time order.
type Series struct {
	Labels  labels.Labels
	Samples []Sample
}

// Queryable is a source of series for the query engine.
type Queryable interface {
	// Select returns the series matching all matchers, sorted by labels,
	// with their samples in [mint, maxt].
	Select(mint, maxt int64, ms ...*labels.Matcher) ([]Series, error)
}

// SliceStore keeps every series as a plain slice: no index, no
// compression. Select scans everything.
type SliceStore struct {
	Series []Series
}

// Add appends a sample; samples must arrive in time order per series.
func (s *SliceStore) Add(ls labels.Labels, t int64, v float64) {
	for i := range s.Series {
		if labels.Equal(s.Series[i].Labels, ls) {
			s.Series[i].Samples = append(s.Series[i].Samples, Sample{t, v})
			return
		}
	}
	s.Series = append(s.Series, Series{Labels: ls.Copy(), Samples: []Sample{{t, v}}})
}

// Select implements Queryable by brute force.
func (s *SliceStore) Select(mint, maxt int64, ms ...*labels.Matcher) ([]Series, error) {
	var out []Series
	for _, sr := range s.Series {
		ok := true
		for _, m := range ms {
			if !m.MatchesLabels(sr.Labels) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		var ss []Sample
		for _, p := range sr.Samples {
			if p.T >= mint && p.T <= maxt {
				ss = append(ss, p)
			}
		}
		if len(ss) > 0 {
			out = append(out, Series{Labels: sr.Labels, Samples: ss})
		}
	}
	sort.Slice(out, func(i, j int) bool { return labels.Compare(out[i].Labels, out[j].Labels) < 0 })
	return out, nil
}
