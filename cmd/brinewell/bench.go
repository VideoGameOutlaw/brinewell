package main

import (
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/tsdb"
)

// generate writes `hours` of 15 s scrapes (each delayed by up to jitter ms) for
// `series` series of one kind into a fresh database and returns it with
// the time spent in Commit and the sample count.
func generate(dir, kind string, series, hours int, noSync bool, jitter int) (*tsdb.DB, time.Duration, int) {
	_ = os.RemoveAll(dir)
	db, err := tsdb.Open(dir, tsdb.Options{NoSync: noSync})
	if err != nil {
		log.Fatal(err)
	}
	r := rand.New(rand.NewSource(1))
	type st struct {
		ls  labels.Labels
		v   float64
		inc float64
	}
	var ss []*st
	les := []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"}
	for i := 0; ss == nil || len(ss) < series; i++ {
		inst := strconv.Itoa(i)
		switch kind {
		case "counter":
			ss = append(ss, &st{ls: labels.FromStrings("__name__", "http_requests_total", "job", "api", "instance", inst), inc: float64(1 + r.Intn(100))})
		case "gauge":
			ss = append(ss, &st{ls: labels.FromStrings("__name__", "memory_bytes", "job", "api", "instance", inst), v: 1e9 * r.Float64()})
		case "histogram":
			for _, le := range les {
				ss = append(ss, &st{ls: labels.FromStrings("__name__", "request_seconds_bucket", "job", "api", "instance", inst, "le", le)})
			}
		}
	}
	ss = ss[:series]
	var spent time.Duration
	n := 0
	base := int64(1_700_000_000_000)
	for i := 0; i < hours*240; i++ {
		a := db.Appender()
		var cum float64
		for k, s := range ss {
			t := base + int64(i)*15000
			if jitter > 0 {
				t += int64(r.Intn(jitter))
			}
			switch kind {
			case "counter":
				s.v += math.Max(0, s.inc+r.NormFloat64()*s.inc/4)
				s.v = math.Floor(s.v)
			case "gauge":
				s.v = math.Max(0, s.v+r.NormFloat64()*1e6)
				s.v = math.Floor(s.v/4096) * 4096
			case "histogram":
				if k%len(les) == 0 {
					cum = 0
				}
				cum += float64(r.Intn(20))
				s.v += cum
			}
			a.Add(s.ls, t, s.v)
			n++
		}
		start := time.Now()
		if err := a.Commit(); err != nil {
			log.Fatal(err)
		}
		spent += time.Since(start)
		if i%240 == 239 {
			start := time.Now()
			if err := db.Compact(); err != nil {
				log.Fatal(err)
			}
			spent += time.Since(start)
		}
	}
	return db, spent, n
}

func bench(args []string) {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	dir := fs.String("dir", filepath.Join(os.TempDir(), "brinewell-bench"), "scratch directory (deleted first)")
	series := fs.Int("series", 300, "series per workload")
	hours := fs.Int("hours", 6, "hours of 15 s scrapes")
	jitter := fs.Int("jitter", 1000, "random scrape delay in ms (0 for perfectly regular scrapes)")
	_ = fs.Parse(args)
	defer os.RemoveAll(*dir)

	fmt.Printf("%d series per workload, %d h of 15 s scrapes, up to %d ms jitter\n\n", *series, *hours, *jitter)
	fmt.Printf("%-10s %14s %14s %12s %12s\n", "workload", "ingest/s", "ingest/s fsync", "B/sample", "B/sample+idx")
	var keep *tsdb.DB
	for _, kind := range []string{"counter", "gauge", "histogram"} {
		db, spent, n := generate(filepath.Join(*dir, kind), kind, *series, *hours, true, *jitter)
		dbs, spentSync, ns := generate(filepath.Join(*dir, kind+"-sync"), kind, *series, *hours, false, *jitter)
		_ = dbs.Close()
		st := db.Stats()
		blockSamples := 0
		for _, b := range st.Blocks {
			blockSamples += b.Samples
		}
		fmt.Printf("%-10s %14.0f %14.0f %12.2f %12.2f\n", kind, float64(n)/spent.Seconds(), float64(ns)/spentSync.Seconds(),
			float64(st.ChunkBytes)/float64(blockSamples), float64(st.BlockBytes)/float64(blockSamples))
		if kind == "histogram" {
			keep = db
		} else {
			_ = db.Close()
		}
		if kind == "counter" {
			dashboards(db)
		}
	}
	_ = keep.Close()
}

func dashboards(db *tsdb.DB) {
	end := int64(1_700_000_000_000) + 6*3600*1000 - 60000
	queries := []struct {
		q          string
		span, step int64
	}{
		{`sum(rate(http_requests_total[5m]))`, 3600 * 1000, 15000},
		{`sum by (instance) (rate(http_requests_total[5m]))`, 6 * 3600 * 1000, 60000},
		{`topk(5, rate(http_requests_total[5m]))`, 3600 * 1000, 15000},
		{`rate(http_requests_total{instance=~"1.*"}[1m])`, 3600 * 1000, 15000},
	}
	fmt.Printf("\n%-58s %8s %10s\n", "dashboard query (counter workload)", "range", "median")
	eng := &promql.Engine{}
	for _, q := range queries {
		e, err := promql.Parse(q.q)
		if err != nil {
			log.Fatal(err)
		}
		var ds []time.Duration
		for i := 0; i < 7; i++ {
			start := time.Now()
			if _, err := eng.Range(db, e, end-q.span, end, q.step); err != nil {
				log.Fatal(err)
			}
			ds = append(ds, time.Since(start))
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		fmt.Printf("%-58s %7dh %10s\n", q.q, q.span/3600000, ds[3].Round(time.Microsecond))
	}
	fmt.Println()
}
