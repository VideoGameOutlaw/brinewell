package api

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/VideoGameOutlaw/brinewell/promql"
)

type fullResp struct {
	code int
	body map[string]any
	raw  string
}

func get(t *testing.T, base, path string) fullResp {
	t.Helper()
	return send(t, "GET", base+path, "")
}

func send(t *testing.T, method, u, body string) fullResp {
	t.Helper()
	req, err := http.NewRequest(method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Timeout: 60 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: not JSON: %s", u, b)
	}
	return fullResp{resp.StatusCode, m, string(b)}
}

func TestErrorsAreBadData(t *testing.T) {
	s := server(t)
	q := "/api/v1/query_range?query=" + url.QueryEscape("vector(1)")
	for _, p := range []string{
		q + "&start=0&end=60&step=0",             // zero step
		q + "&start=0&end=60&step=-15",           // negative step
		q + "&start=60&end=0&step=15",            // end before start
		q + "&start=0&end=11000&step=1",          // 11,001 points
		q + "&start=-9e15&end=9e15&step=1",       // span overflows int64 milliseconds
		q + "&start=0&end=60&step=NaN",           // not a step
		q + "&start=NaN&end=60&step=15",          // not a time
		q + "&start=0&end=Inf&step=15",           // not a time
		q + "&start=0&end=1e300&step=15",         // out of range
		q + "&start=0&end=60&step=1e300",         // out of range
		"/api/v1/query?query=vector(1)&time=NaN", // not a time
		"/api/v1/query?query=" + url.QueryEscape(`{job=~".*"}`),
		"/api/v1/query?query=",
		"/api/v1/series",
		"/api/v1/series?match[]=" + url.QueryEscape("rate(x[1m])"),
		"/api/v1/series?match[]=up&start=yesterday",
	} {
		r := get(t, s.URL, p)
		if r.code != 400 || r.body["status"] != "error" || r.body["errorType"] != "bad_data" || r.body["error"] == "" {
			t.Errorf("%s: want 400 bad_data, got %d %s", p, r.code, r.raw)
		}
	}
	// Exactly 11,000 points is allowed.
	if r := get(t, s.URL, q+"&start=0&end=10999&step=1"); r.code != 200 {
		t.Errorf("11,000 points: %d %s", r.code, r.raw)
	}
	// Execution errors are 422 with errorType execution.
	r := get(t, s.URL, "/api/v1/query?query="+url.QueryEscape(`topk(NaN, vector(1))`))
	if r.code != 422 || r.body["errorType"] != "execution" {
		t.Errorf("execution error: %d %s", r.code, r.raw)
	}
}

func TestEngineRangeNeverOverflows(t *testing.T) {
	e, _ := promql.Parse("vector(1)")
	eng := &promql.Engine{}
	if _, err := eng.Range(nil, e, -9e18, 9e18, 1e15); err == nil {
		t.Error("18,000 steps across an overflowing span must be refused")
	}
	done := make(chan error, 1)
	go func() {
		m, err := eng.Range(nil, e, math.MaxInt64-74784, math.MaxInt64-10, 60000)
		if err == nil && len(m[0].Points) != 2 {
			t.Errorf("want 2 points, got %d", len(m[0].Points))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("a range near the end of int64 must not loop forever")
	}
}

func TestJSONShapes(t *testing.T) {
	s := server(t)
	body := "m{k=\"nan\"} NaN 0\nm{k=\"inf\"} +Inf 0\nm{k=\"ninf\"} -Inf 0\nm{k=\"neg0\"} -0 0\nm{k=\"frac\"} 0.1 0\n"
	if r := send(t, "POST", s.URL+"/api/v1/write", body); r.code != 200 {
		t.Fatalf("%s", r.raw)
	}
	r := get(t, s.URL, "/api/v1/query?query=m&time=1.5")
	want := `{"status":"success","data":{"result":[` +
		`{"metric":{"__name__":"m","k":"frac"},"value":[1.5,"0.1"]},` +
		`{"metric":{"__name__":"m","k":"inf"},"value":[1.5,"+Inf"]},` +
		`{"metric":{"__name__":"m","k":"nan"},"value":[1.5,"NaN"]},` +
		`{"metric":{"__name__":"m","k":"neg0"},"value":[1.5,"-0"]},` +
		`{"metric":{"__name__":"m","k":"ninf"},"value":[1.5,"-Inf"]}],"resultType":"vector"}}`
	if strings.TrimSpace(r.raw) != want {
		t.Errorf("vector:\n got %s\nwant %s", r.raw, want)
	}
	r = get(t, s.URL, "/api/v1/query?query=1/0&time=2")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":{"result":[2,"+Inf"],"resultType":"scalar"}}` {
		t.Errorf("scalar: %s", r.raw)
	}
	r = get(t, s.URL, "/api/v1/query?query="+url.QueryEscape(`m{k="frac"}[1m]`)+"&time=30")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":{"result":[{"metric":{"__name__":"m","k":"frac"},"values":[[0,"0.1"]]}],"resultType":"matrix"}}` {
		t.Errorf("matrix: %s", r.raw)
	}
	r = get(t, s.URL, "/api/v1/query?query=nothing")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":{"result":[],"resultType":"vector"}}` {
		t.Errorf("empty vector: %s", r.raw)
	}
	r = get(t, s.URL, "/api/v1/query_range?query=nothing&start=0&end=60&step=15")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":{"result":[],"resultType":"matrix"}}` {
		t.Errorf("empty matrix: %s", r.raw)
	}
	r = get(t, s.URL, "/api/v1/label/nothing/values")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":[]}` {
		t.Errorf("no values: %s", r.raw)
	}
	r = get(t, s.URL, "/api/v1/series?match[]=nothing")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":[]}` {
		t.Errorf("no series: %s", r.raw)
	}
}

func TestEmptyDatabaseLabels(t *testing.T) {
	s := server(t)
	r := get(t, s.URL, "/api/v1/labels")
	if strings.TrimSpace(r.raw) != `{"status":"success","data":[]}` {
		t.Errorf("labels on an empty database: %s", r.raw)
	}
}

func TestWriteLimitsAndValidation(t *testing.T) {
	s := server(t)
	// Duplicate label names are not a valid series.
	r := send(t, "POST", s.URL+"/api/v1/write", "dup{a=\"1\",a=\"2\"} 1 0\n")
	if r.code != 400 {
		t.Errorf("duplicate label names accepted: %s", r.raw)
	}
	// Bodies beyond the limit are refused, not read without bound.
	line := "#" + strings.Repeat("x", 60000) + "\n" // comments: cheap to scan
	big := strings.Repeat(line, (32<<20)/len(line)+2)
	r = send(t, "POST", s.URL+"/api/v1/write", big)
	if r.code != 400 && r.code != 413 {
		t.Errorf("oversized text body: %d", r.code)
	}
	r = send(t, "POST", s.URL+"/api/v1/write/json", `{"timeseries":[`+strings.Repeat(" ", 32<<20)+`]}`)
	if r.code != 400 && r.code != 413 {
		t.Errorf("oversized JSON body: %d", r.code)
	}
	// Writes still work afterwards.
	if r := send(t, "POST", s.URL+"/api/v1/write", "ok 1 0\n"); r.code != 200 {
		t.Errorf("write after refusals: %s", r.raw)
	}
}
