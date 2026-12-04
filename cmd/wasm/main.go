//go:build js && wasm

// Command wasm exposes the engine to the browser page: a synthetic
// dataset is generated and written through the real storage engine (into
// an in-memory filesystem), then queried from JavaScript.
package main

import (
	"encoding/json"
	"math"
	"syscall/js"

	"github.com/VideoGameOutlaw/brinewell/chunk"
	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/ref"
	"github.com/VideoGameOutlaw/brinewell/storage"
	"github.com/VideoGameOutlaw/brinewell/tsdb"
	"github.com/VideoGameOutlaw/brinewell/vfs"
)

var (
	db         *tsdb.DB
	start, end int64
)

func load() {
	var err error
	db, err = tsdb.Open("data", tsdb.Options{FS: vfs.NewMem(), BlockRange: 30 * 60 * 1000})
	if err != nil {
		panic(err)
	}
	work := ref.Workload(1, 960) // four hours
	start, end = work[0].T, work[len(work)-1].T
	for i, sc := range work {
		a := db.Appender()
		for _, s := range sc.Samples {
			a.Add(s.Labels, s.T, s.V)
		}
		if err := a.Commit(); err != nil {
			panic(err)
		}
		if i%120 == 119 {
			if err := db.Compact(); err != nil {
				panic(err)
			}
		}
	}
}

func reply(v any) any {
	b, _ := json.Marshal(v)
	return string(b)
}

func query(_ js.Value, args []js.Value) any {
	expr, err := promql.Parse(args[0].String())
	if err != nil {
		return reply(map[string]string{"error": err.Error()})
	}
	step := int64(args[1].Float())
	from := end - int64(args[2].Float())
	m, err := (&promql.Engine{}).Range(db, expr, from, end, step)
	if err != nil {
		return reply(map[string]string{"error": err.Error()})
	}
	type series struct {
		Metric string  `json:"metric"`
		T      []int64 `json:"t"`
		V      []any   `json:"v"`
	}
	out := []series{}
	for _, s := range m {
		ser := series{Metric: s.Metric.String()}
		for _, p := range s.Points {
			ser.T = append(ser.T, p.T)
			if math.IsNaN(p.V) || math.IsInf(p.V, 0) {
				ser.V = append(ser.V, nil) // NaN and Inf are not drawn
			} else {
				ser.V = append(ser.V, p.V)
			}
		}
		out = append(out, ser)
	}
	return reply(map[string]any{"series": out, "start": from, "end": end, "step": step})
}

func info(js.Value, []js.Value) any {
	st := db.Stats()
	ss, _ := db.Select(start, end, labels.MustMatcher(labels.MatchRegexp, "__name__", ".+"))
	names := []string{}
	for _, s := range ss {
		names = append(names, s.Labels.String())
	}
	return reply(map[string]any{"start": start, "end": end, "series": names, "blocks": len(st.Blocks),
		"headSamples": st.HeadSamples, "chunkBytes": st.ChunkBytes})
}

// encode re-encodes the first n samples of a series with tracing on.
func encode(_ js.Value, args []js.Value) any {
	e, err := promql.Parse(args[0].String())
	vs, ok := e.(*promql.VectorSelector)
	if err != nil || !ok {
		return reply(map[string]string{"error": "pick a series"})
	}
	ss, _ := db.Select(start, end, vs.Matchers...)
	if len(ss) == 0 {
		return reply(map[string]string{"error": "no such series"})
	}
	n := min(args[1].Int(), len(ss[0].Samples))
	var spans []chunk.Span
	enc := chunk.NewEncoder()
	enc.SetTrace(func(s chunk.Span) { spans = append(spans, s) })
	var samples []storage.Sample
	for _, p := range ss[0].Samples[:n] {
		if enc.Append(p.T, p.V) != nil {
			break
		}
		samples = append(samples, p)
	}
	b := enc.Bytes()
	bits := make([]byte, 0, (len(b)-2)*8)
	for _, x := range b[2:] {
		for k := 7; k >= 0; k-- {
			bits = append(bits, '0'+(x>>uint(k))&1)
		}
	}
	return reply(map[string]any{"spans": spans, "bits": string(bits), "bytes": len(b), "samples": len(samples), "raw": len(samples) * 16})
}

func main() {
	load()
	js.Global().Set("brinewell", js.ValueOf(map[string]any{
		"query":  js.FuncOf(query),
		"info":   js.FuncOf(info),
		"encode": js.FuncOf(encode),
	}))
	js.Global().Call("brinewellReady")
	select {}
}
