// Package api serves a Prometheus-compatible subset of the HTTP API.
package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VideoGameOutlaw/brinewell/labels"
	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/tsdb"
)

// API serves queries and writes for one database.
type API struct {
	DB     *tsdb.DB
	Engine *promql.Engine
	Now    func() time.Time // injectable clock for default query times
}

// Handler returns the HTTP handler.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/query", a.query)
	mux.HandleFunc("/api/v1/query_range", a.queryRange)
	mux.HandleFunc("/api/v1/series", a.series)
	mux.HandleFunc("/api/v1/labels", a.labelNames)
	mux.HandleFunc("/api/v1/label/{name}/values", a.labelValues)
	mux.HandleFunc("/api/v1/write", a.writeText)
	mux.HandleFunc("/api/v1/write/json", a.writeJSON)
	return mux
}

type response struct {
	Status    string `json:"status"`
	Data      any    `json:"data,omitempty"`
	ErrorType string `json:"errorType,omitempty"`
	Error     string `json:"error,omitempty"`
}

func ok(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response{Status: "success", Data: data})
}

func fail(w http.ResponseWriter, code int, kind string, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(response{Status: "error", ErrorType: kind, Error: err.Error()})
}

// maxAbsTime bounds timestamps and steps (ms, about 146 million years) so
// that differences between them cannot overflow int64.
const maxAbsTime = 1 << 62

// parseTime accepts Unix seconds (with fraction) or RFC 3339.
func parseTime(s string, def time.Time) (int64, error) {
	if s == "" {
		return def.UnixMilli(), nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		ms := math.Round(f * 1000)
		if !(math.Abs(ms) <= maxAbsTime) { // also rejects NaN and ±Inf
			return 0, fmt.Errorf("cannot parse %q to a valid timestamp", s)
		}
		return int64(ms), nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, fmt.Errorf("cannot parse %q to a valid timestamp", s)
	}
	return t.UnixMilli(), nil
}

// parseDuration accepts seconds or a PromQL duration.
func parseDuration(s string) (int64, error) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		ms := math.Round(f * 1000)
		if !(math.Abs(ms) <= maxAbsTime) {
			return 0, fmt.Errorf("cannot parse %q to a valid duration", s)
		}
		return int64(ms), nil
	}
	e, err := promql.Parse("x[" + s + "]")
	if err != nil {
		return 0, fmt.Errorf("cannot parse %q to a valid duration", s)
	}
	return e.(*promql.MatrixSelector).Range, nil
}

func (a *API) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// FormatValue prints a float the way Prometheus does in JSON.
func FormatValue(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func pair(t int64, v float64) []any { return []any{float64(t) / 1000, FormatValue(v)} }

func metricMap(ls labels.Labels) map[string]string {
	m := ls.Map()
	if m == nil {
		m = map[string]string{}
	}
	return m
}

// Encode turns a query value into Prometheus's JSON shape.
func Encode(v promql.Value) map[string]any {
	switch v := v.(type) {
	case promql.Scalar:
		return map[string]any{"resultType": "scalar", "result": pair(v.T, v.V)}
	case promql.Vector:
		res := []any{}
		for _, s := range v {
			res = append(res, map[string]any{"metric": metricMap(s.Metric), "value": pair(s.T, s.V)})
		}
		return map[string]any{"resultType": "vector", "result": res}
	case promql.Matrix:
		res := []any{}
		for _, s := range v {
			pts := [][]any{}
			for _, p := range s.Points {
				pts = append(pts, pair(p.T, p.V))
			}
			res = append(res, map[string]any{"metric": metricMap(s.Metric), "values": pts})
		}
		return map[string]any{"resultType": "matrix", "result": res}
	}
	return nil
}

func (a *API) query(w http.ResponseWriter, r *http.Request) {
	expr, err := promql.Parse(r.FormValue("query"))
	if err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	t, err := parseTime(r.FormValue("time"), a.now())
	if err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	v, err := a.Engine.Instant(a.DB, expr, t)
	if err != nil {
		fail(w, 422, "execution", err)
		return
	}
	ok(w, Encode(v))
}

func (a *API) queryRange(w http.ResponseWriter, r *http.Request) {
	expr, err := promql.Parse(r.FormValue("query"))
	if err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	start, err1 := parseTime(r.FormValue("start"), a.now())
	end, err2 := parseTime(r.FormValue("end"), a.now())
	step, err3 := parseDuration(r.FormValue("step"))
	for _, e := range []error{err1, err2, err3} {
		if e != nil {
			fail(w, 400, "bad_data", e)
			return
		}
	}
	// Parameter errors are bad_data (400), as in Prometheus, not
	// execution errors.
	switch {
	case end < start:
		err = fmt.Errorf("end timestamp must not be before start time")
	case step <= 0:
		err = fmt.Errorf("zero or negative query resolution step widths are not accepted. Try a positive integer")
	case (end-start)/step >= 11000:
		err = fmt.Errorf("exceeded maximum resolution of 11,000 points per timeseries. Try decreasing the query resolution (?step=XX)")
	}
	if err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	m, err := a.Engine.Range(a.DB, expr, start, end, step)
	if err != nil {
		fail(w, 422, "execution", err)
		return
	}
	ok(w, Encode(m))
}

func (a *API) matchersAndRange(r *http.Request) ([][]*labels.Matcher, int64, int64, error) {
	_ = r.ParseForm()
	start, err := parseTime(r.Form.Get("start"), time.UnixMilli(math.MinInt64/2))
	if err != nil {
		return nil, 0, 0, err
	}
	end, err := parseTime(r.Form.Get("end"), time.UnixMilli(math.MaxInt64/2))
	if err != nil {
		return nil, 0, 0, err
	}
	var sets [][]*labels.Matcher
	for _, s := range r.Form["match[]"] {
		e, err := promql.Parse(s)
		if err != nil {
			return nil, 0, 0, err
		}
		vs, isVS := e.(*promql.VectorSelector)
		if !isVS {
			return nil, 0, 0, fmt.Errorf("match[] must be a series selector: %s", s)
		}
		sets = append(sets, vs.Matchers)
	}
	return sets, start, end, nil
}

func (a *API) series(w http.ResponseWriter, r *http.Request) {
	sets, start, end, err := a.matchersAndRange(r)
	if err != nil || len(sets) == 0 {
		if err == nil {
			err = fmt.Errorf("no match[] parameter provided")
		}
		fail(w, 400, "bad_data", err)
		return
	}
	seen := map[string]labels.Labels{}
	for _, ms := range sets {
		ss, err := a.DB.Select(start, end, ms...)
		if err != nil {
			fail(w, 500, "internal", err)
			return
		}
		for _, s := range ss {
			seen[s.Labels.Key()] = s.Labels
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []map[string]string{}
	for _, k := range keys {
		out = append(out, metricMap(seen[k]))
	}
	ok(w, out)
}

func (a *API) labelNames(w http.ResponseWriter, r *http.Request) { ok(w, a.DB.LabelNames()) }

func (a *API) labelValues(w http.ResponseWriter, r *http.Request) {
	ok(w, a.DB.LabelValues(r.PathValue("name")))
}

// ParseText reads the text exposition format: one sample per line,
// `name{label="value",...} value [timestamp_ms]`, with # comments.
// Samples without a timestamp get def.
func ParseText(r io.Reader, def int64, add func(labels.Labels, int64, float64)) error {
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		sel := line
		rest := ""
		if i := strings.LastIndexByte(line, '}'); i >= 0 {
			sel, rest = line[:i+1], line[i+1:]
		} else if i := strings.IndexAny(line, " \t"); i >= 0 {
			sel, rest = line[:i], line[i:]
		}
		e, err := promql.Parse(sel)
		vs, isVS := e.(*promql.VectorSelector)
		if err != nil || !isVS {
			return fmt.Errorf("line %d: bad series %q", n, sel)
		}
		var ls []labels.Label
		names := map[string]bool{}
		for _, m := range vs.Matchers {
			if m.Type != labels.MatchEqual {
				return fmt.Errorf("line %d: only = is allowed in a series", n)
			}
			if names[m.Name] {
				return fmt.Errorf("line %d: duplicate label name %q", n, m.Name)
			}
			names[m.Name] = true
			ls = append(ls, labels.Label{Name: m.Name, Value: m.Value})
		}
		fields := strings.Fields(rest)
		if len(fields) < 1 || len(fields) > 2 {
			return fmt.Errorf("line %d: want value and optional timestamp", n)
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return fmt.Errorf("line %d: bad value %q", n, fields[0])
		}
		t := def
		if len(fields) == 2 {
			if t, err = strconv.ParseInt(fields[1], 10, 64); err != nil {
				return fmt.Errorf("line %d: bad timestamp %q", n, fields[1])
			}
		}
		add(labels.New(ls...), t, v)
	}
	return sc.Err()
}

func (a *API) commit(w http.ResponseWriter, app *tsdb.Appender, n int) {
	if err := app.Commit(); err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	ok(w, map[string]int{"samples": n})
}

func (a *API) writeText(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "bad_data", fmt.Errorf("use POST"))
		return
	}
	app := a.DB.Appender()
	n := 0
	err := ParseText(http.MaxBytesReader(w, r.Body, 32<<20), a.now().UnixMilli(), func(ls labels.Labels, t int64, v float64) {
		app.Add(ls, t, v)
		n++
	})
	if err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	a.commit(w, app, n)
}

// JSONWrite is the body of /api/v1/write/json, shaped like a remote-write
// request: {"timeseries":[{"labels":{...},"samples":[[t_ms, v], ...]}]}.
type JSONWrite struct {
	Timeseries []struct {
		Labels  map[string]string `json:"labels"`
		Samples [][2]float64      `json:"samples"`
	} `json:"timeseries"`
}

func (a *API) writeJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "bad_data", fmt.Errorf("use POST"))
		return
	}
	var body JSONWrite
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&body); err != nil {
		fail(w, 400, "bad_data", err)
		return
	}
	app := a.DB.Appender()
	n := 0
	for _, ts := range body.Timeseries {
		ls := labels.FromMap(ts.Labels)
		for _, s := range ts.Samples {
			app.Add(ls, int64(s[0]), s[1])
			n++
		}
	}
	a.commit(w, app, n)
}
