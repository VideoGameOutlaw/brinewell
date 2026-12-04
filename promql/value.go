package promql

import (
	"errors"
	"sort"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// Value is a query result: Scalar, Vector or Matrix.
type Value interface{ Type() ValueType }

// Point is one value of a series in a matrix. T is in ms.
type Point struct {
	T int64
	V float64
}

// Sample is one element of an instant vector.
type Sample struct {
	Metric labels.Labels
	T      int64
	V      float64
}

// Vector is an instant vector, sorted by labels.
type Vector []Sample

// Series is one element of a matrix.
type Series struct {
	Metric labels.Labels
	Points []Point
}

// Matrix is a range vector or range query result, sorted by labels.
type Matrix []Series

// Scalar is a single number at a time.
type Scalar struct {
	T int64
	V float64
}

// Type implementations.
func (Vector) Type() ValueType { return TypeVector }
func (Matrix) Type() ValueType { return TypeMatrix }
func (Scalar) Type() ValueType { return TypeScalar }

// ErrDuplicateLabelset is the error Prometheus raises when an operation
// produces two samples with the same labels at one time.
var ErrDuplicateLabelset = errors.New("vector cannot contain metrics with the same labelset")

// SortVector sorts by labels and fails on duplicate label sets.
func SortVector(v Vector) (Vector, error) {
	sort.SliceStable(v, func(i, j int) bool { return labels.Compare(v[i].Metric, v[j].Metric) < 0 })
	for i := 1; i < len(v); i++ {
		if labels.Equal(v[i-1].Metric, v[i].Metric) {
			return nil, ErrDuplicateLabelset
		}
	}
	return v, nil
}

// CollectSteps turns per-step vectors into a matrix sorted by labels.
func CollectSteps(steps []Vector, times []int64) Matrix {
	idx := map[string]int{}
	var m Matrix
	for i, v := range steps {
		for _, s := range v {
			k := s.Metric.Key()
			j, ok := idx[k]
			if !ok {
				j = len(m)
				idx[k] = j
				m = append(m, Series{Metric: s.Metric})
			}
			m[j].Points = append(m[j].Points, Point{times[i], s.V})
		}
	}
	sort.Slice(m, func(i, j int) bool { return labels.Compare(m[i].Metric, m[j].Metric) < 0 })
	return m
}
