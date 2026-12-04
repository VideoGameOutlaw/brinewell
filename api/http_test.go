package api

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type httpResp struct{ body []byte }

func do(t *testing.T, method, u, body string) *httpResp {
	t.Helper()
	req, err := http.NewRequest(method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return &httpResp{b}
}
