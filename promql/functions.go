package promql

import (
	"math"

	"github.com/VideoGameOutlaw/brinewell/storage"
)

// RangeFunc applies a range-vector function to the samples of one window
// (start, end] (times in ms). It returns false when the function has no
// value for this window.
func RangeFunc(name string, pts []storage.Sample, start, end int64, param float64) (float64, bool) {
	switch name {
	case "rate":
		return extrapolatedRate(pts, start, end, true, true)
	case "increase":
		return extrapolatedRate(pts, start, end, true, false)
	case "delta":
		return extrapolatedRate(pts, start, end, false, false)
	case "irate":
		if len(pts) < 2 {
			return 0, false
		}
		last, prev := pts[len(pts)-1], pts[len(pts)-2]
		d := last.V - prev.V
		if last.V < prev.V {
			d = last.V // counter reset
		}
		return d / (float64(last.T-prev.T) / 1000), true
	}
	if len(pts) == 0 {
		return 0, false
	}
	switch name {
	case "count_over_time":
		return float64(len(pts)), true
	case "present_over_time":
		return 1, true
	case "last_over_time":
		return pts[len(pts)-1].V, true
	case "sum_over_time", "avg_over_time":
		sum := 0.0
		for _, p := range pts {
			sum += p.V
		}
		if name == "avg_over_time" {
			return sum / float64(len(pts)), true
		}
		return sum, true
	case "min_over_time", "max_over_time":
		v := pts[0].V
		for _, p := range pts[1:] {
			if (name == "min_over_time" && p.V < v) || (name == "max_over_time" && p.V > v) || math.IsNaN(v) {
				v = p.V
			}
		}
		return v, true
	case "stddev_over_time", "stdvar_over_time":
		mean := 0.0
		for _, p := range pts {
			mean += p.V
		}
		mean /= float64(len(pts))
		variance := 0.0
		for _, p := range pts {
			d := p.V - mean
			variance += float64(d * d) // the conversion stops arm64 from fusing this into an FMA
		}
		variance /= float64(len(pts))
		if name == "stddev_over_time" {
			return math.Sqrt(variance), true
		}
		return variance, true
	case "quantile_over_time":
		vals := make([]float64, len(pts))
		for i, p := range pts {
			vals[i] = p.V
		}
		return Quantile(param, vals), true
	}
	return 0, false
}

// extrapolatedRate is Prometheus's rate/increase/delta. The difference
// between the first and last sample (plus every counter reset) is
// extrapolated towards the window edges: all the way if the gap to the
// edge is under 1.1 times the average sample interval, otherwise by half
// an interval. A counter is never extrapolated below zero.
func extrapolatedRate(pts []storage.Sample, rangeStart, rangeEnd int64, isCounter, isRate bool) (float64, bool) {
	if len(pts) < 2 {
		return 0, false
	}
	first, last := pts[0], pts[len(pts)-1]
	result := last.V - first.V
	if isCounter {
		prev := first.V
		for _, p := range pts[1:] {
			if p.V < prev {
				result += prev
			}
			prev = p.V
		}
	}
	durationToStart := float64(first.T-rangeStart) / 1000
	durationToEnd := float64(rangeEnd-last.T) / 1000
	sampled := float64(last.T-first.T) / 1000
	avgInterval := sampled / float64(len(pts)-1)
	threshold := avgInterval * 1.1
	if durationToStart >= threshold {
		durationToStart = avgInterval / 2
	}
	// The zero point is applied after the threshold, as in Prometheus 3:
	// it can only shorten the extrapolation, never lengthen it.
	if isCounter && result > 0 && first.V >= 0 {
		durationToZero := sampled * (first.V / result)
		if durationToZero < durationToStart {
			durationToStart = durationToZero
		}
	}
	if durationToEnd >= threshold {
		durationToEnd = avgInterval / 2
	}
	factor := (sampled + durationToStart + durationToEnd) / sampled
	if isRate {
		factor /= float64(rangeEnd-rangeStart) / 1000
	}
	return result * factor, true
}
