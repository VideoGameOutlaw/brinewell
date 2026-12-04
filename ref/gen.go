package ref

import (
	"fmt"
	"math/rand"
	"strconv"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/storage"
)

// Scrape is one batch of samples written together.
type Scrape struct {
	T       int64
	Samples []ScrapeSample
}

// ScrapeSample is one sample of a scrape.
type ScrapeSample struct {
	Labels labels.Labels
	T      int64
	V      float64
}

// Workload generates realistic synthetic data: counters with occasional
// resets, gauges, and classic histograms, scraped every 15 s with jitter,
// with gaps and staleness markers when a target disappears.
func Workload(seed int64, scrapes int) []Scrape {
	r := rand.New(rand.NewSource(seed))
	type target struct {
		job, inst string
		counter   float64
		gauge     float64
		hist      []float64
		down      int
	}
	var targets []*target
	for _, job := range []string{"api", "db"} {
		for i := 0; i < 3; i++ {
			targets = append(targets, &target{job: job, inst: strconv.Itoa(i), hist: make([]float64, 4), gauge: 50})
		}
	}
	les := []string{"0.1", "0.5", "1", "+Inf"}
	var out []Scrape
	base := int64(1_700_000_000_000)
	for i := 0; i < scrapes; i++ {
		t := base + int64(i)*15000
		var batch []ScrapeSample
		for k, tg := range targets {
			ts := t + int64(k)*7 + r.Int63n(2000) // jittered scrape time
			if tg.down > 0 {
				tg.down--
				continue
			}
			ls := func(name string, extra ...string) labels.Labels {
				return labels.FromStrings(append([]string{"__name__", name, "job", tg.job, "inst", tg.inst}, extra...)...)
			}
			if r.Intn(400) == 0 {
				// The target goes away: Prometheus writes staleness markers.
				tg.down = 5 + r.Intn(40)
				batch = append(batch, ScrapeSample{ls("requests_total"), ts, storage.Stale()}, ScrapeSample{ls("temperature"), ts, storage.Stale()})
				continue
			}
			if r.Intn(300) == 0 {
				tg.counter = 0 // process restart
			}
			tg.counter += float64(r.Intn(50))
			tg.gauge += r.NormFloat64() * 2
			batch = append(batch, ScrapeSample{ls("requests_total"), ts, tg.counter})
			batch = append(batch, ScrapeSample{ls("temperature"), ts, float64(int(tg.gauge*100)) / 100})
			obs := r.Intn(20)
			for o := 0; o < obs; o++ {
				x := r.ExpFloat64() * 0.3
				for b, le := range []float64{0.1, 0.5, 1} {
					if x <= le {
						tg.hist[b]++
					}
				}
				tg.hist[3]++
			}
			for b, le := range les {
				batch = append(batch, ScrapeSample{ls("latency_bucket", "le", le), ts, tg.hist[b]})
			}
		}
		out = append(out, Scrape{T: t, Samples: batch})
	}
	return out
}

// Query generates a random query over the Workload metrics.
func Query(r *rand.Rand, depth int) string {
	sel := func() string {
		name := []string{"requests_total", "temperature", "latency_bucket", `{__name__=~"requests_total|temperature"}`}[r.Intn(4)]
		var ms []string
		switch r.Intn(6) {
		case 0:
			ms = append(ms, `job="api"`)
		case 1:
			ms = append(ms, `job=~"a.*"`)
		case 2:
			ms = append(ms, `inst!="1"`)
		case 3:
			ms = append(ms, `inst!~"0|2"`)
		case 4:
			ms = append(ms, `job=~"db|api"`, `inst=~"1"`)
		}
		if len(ms) == 0 {
			return name
		}
		if name[0] == '{' {
			return name[:len(name)-1] + ", " + join(ms) + "}"
		}
		return name + "{" + join(ms) + "}"
	}
	mods := func() string {
		s := ""
		if r.Intn(4) == 0 {
			s += " offset " + []string{"1m", "5m", "-2m", "90s"}[r.Intn(4)]
		}
		if r.Intn(6) == 0 {
			s += " @ " + []string{"start()", "end()", "1700000900"}[r.Intn(3)]
		}
		return s
	}
	rng := func() string { return []string{"30s", "1m", "2m", "5m", "10m"}[r.Intn(5)] }
	leaf := func() string {
		switch r.Intn(4) {
		case 0:
			return sel() + mods()
		case 1:
			f := []string{"rate", "irate", "increase", "delta", "avg_over_time", "sum_over_time", "min_over_time",
				"max_over_time", "count_over_time", "last_over_time", "stddev_over_time", "stdvar_over_time", "present_over_time"}[r.Intn(13)]
			return f + "(" + sel() + "[" + rng() + "]" + mods() + ")"
		case 2:
			return fmt.Sprintf("quantile_over_time(%v, %s[%s]%s)", []float64{0, 0.5, 0.9, 1}[r.Intn(4)], sel(), rng(), mods())
		default:
			return "rate(" + sel() + "[" + rng() + "])"
		}
	}
	if depth <= 0 {
		return leaf()
	}
	sub := func() string { return Query(r, depth-1) }
	grp := func() string {
		g := []string{"job", "inst", "le", "job, inst"}[r.Intn(4)]
		return []string{" by (" + g + ")", " without (" + g + ")", ""}[r.Intn(3)]
	}
	switch r.Intn(11) {
	case 0, 1:
		return leaf()
	case 2:
		op := []string{"sum", "avg", "min", "max", "count"}[r.Intn(5)]
		return op + grp() + " (" + sub() + ")"
	case 3:
		k := r.Intn(4)
		op := []string{"topk", "bottomk", "quantile", "quantile"}[k]
		param := []string{"2", "1", "0.5", "0.9"}[k]
		return op + grp() + " (" + param + ", " + sub() + ")"
	case 4:
		op := []string{"+", "-", "*", "/", "%", "^", ">", "<", ">=", "==", "!=", "> bool", "< bool"}[r.Intn(13)]
		if r.Intn(2) == 0 {
			return "(" + sub() + ") " + op + " " + strconv.Itoa(r.Intn(5))
		}
		return strconv.Itoa(r.Intn(5)) + " " + op + " (" + sub() + ")"
	case 5:
		op := []string{"+", "/", ">", "- ignoring (le)", "* on (job, inst)", "> bool on (job, inst)"}[r.Intn(6)]
		return "(" + sub() + ") " + op + " (" + sub() + ")"
	case 6:
		op := []string{"and", "or", "unless", "and on (job)", "unless ignoring (inst)"}[r.Intn(5)]
		return "(" + sub() + ") " + op + " (" + sub() + ")"
	case 7:
		return fmt.Sprintf("histogram_quantile(%v, sum by (le%s) (rate(latency_bucket%s[%s])))",
			[]float64{0.5, 0.9, 0.99}[r.Intn(3)], []string{"", ", job"}[r.Intn(2)], []string{"", `{job="api"}`}[r.Intn(2)], rng())
	case 8:
		f := []string{"abs(%s)", "ceil(%s)", "floor(%s)", "clamp_min(%s, 3)", "clamp(%s, 1, 100)", "sqrt(%s)", "-(%s)"}[r.Intn(7)]
		return fmt.Sprintf(f, sub())
	case 9:
		return "sum by (job) (" + sub() + ") / on (job) group_left " + "max by (job) (temperature)"
	default:
		return "scalar(sum(" + sub() + ")) * vector(time() % 7)"
	}
}

func join(ms []string) string {
	s := ""
	for i, m := range ms {
		if i > 0 {
			s += ", "
		}
		s += m
	}
	return s
}
