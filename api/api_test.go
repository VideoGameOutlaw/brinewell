package api

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/VideoGameOutlaw/brinewell/promql"
	"github.com/VideoGameOutlaw/brinewell/tsdb"
	"github.com/VideoGameOutlaw/brinewell/vfs"
)

func server(t *testing.T) *httptest.Server {
	db, err := tsdb.Open("db", tsdb.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	a := &API{DB: db, Engine: &promql.Engine{}, Now: func() time.Time { return time.UnixMilli(120000) }}
	s := httptest.NewServer(a.Handler())
	t.Cleanup(s.Close)
	return s
}

func call(t *testing.T, s *httptest.Server, method, path, body string) map[string]any {
	t.Helper()
	resp := do(t, method, s.URL+path, body)
	var out map[string]any
	if err := json.Unmarshal(resp.body, &out); err != nil {
		t.Fatalf("%s: %v: %s", path, err, resp.body)
	}
	return out
}

func TestWriteAndQuery(t *testing.T) {
	s := server(t)
	text := "# a comment\nreqs{job=\"api\"} 1 0\nreqs{job=\"api\"} 7 60000\nreqs{job=\"db\"} 3 60000\nup 1\n"
	if r := call(t, s, "POST", "/api/v1/write", text); r["status"] != "success" {
		t.Fatalf("%v", r)
	}
	js := `{"timeseries":[{"labels":{"__name__":"reqs","job":"web"},"samples":[[0,2],[60000,4]]}]}`
	if r := call(t, s, "POST", "/api/v1/write/json", js); r["status"] != "success" {
		t.Fatalf("%v", r)
	}
	r := call(t, s, "GET", "/api/v1/query?query="+url.QueryEscape(`sum by (job) (reqs)`)+"&time=60", "")
	b, _ := json.Marshal(r["data"])
	want := `{"result":[{"metric":{"job":"api"},"value":[60,"7"]},{"metric":{"job":"db"},"value":[60,"3"]},{"metric":{"job":"web"},"value":[60,"4"]}],"resultType":"vector"}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
	r = call(t, s, "GET", "/api/v1/query_range?query=reqs%7Bjob%3D%22web%22%7D&start=0&end=60&step=30s", "")
	b, _ = json.Marshal(r["data"])
	if string(b) != `{"result":[{"metric":{"__name__":"reqs","job":"web"},"values":[[0,"2"],[30,"2"],[60,"4"]]}],"resultType":"matrix"}` {
		t.Fatalf("got %s", b)
	}
	r = call(t, s, "GET", "/api/v1/query?query=up", "") // default time from the injected clock
	b, _ = json.Marshal(r["data"])
	if !strings.Contains(string(b), `[120,"1"]`) {
		t.Fatalf("got %s", b)
	}
	r = call(t, s, "GET", "/api/v1/series?match[]=reqs", "")
	if len(r["data"].([]any)) != 3 {
		t.Fatalf("series: %v", r)
	}
	r = call(t, s, "GET", "/api/v1/labels", "")
	b, _ = json.Marshal(r["data"])
	if string(b) != `["__name__","job"]` {
		t.Fatalf("labels: %s", b)
	}
	r = call(t, s, "GET", "/api/v1/label/job/values", "")
	b, _ = json.Marshal(r["data"])
	if string(b) != `["api","db","web"]` {
		t.Fatalf("values: %s", b)
	}
	r = call(t, s, "GET", "/api/v1/query?query=sum(", "")
	if r["status"] != "error" || r["errorType"] != "bad_data" {
		t.Fatalf("%v", r)
	}
	r = call(t, s, "POST", "/api/v1/write", "reqs{job=\"api\"} 1 0\n")
	if r["status"] != "error" {
		t.Fatal("out-of-order write must fail")
	}
}
