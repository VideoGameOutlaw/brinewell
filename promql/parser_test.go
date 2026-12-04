package promql

import (
	"strings"
	"testing"
)

func TestParseRoundTrip(t *testing.T) {
	cases := map[string]string{
		`up`:                          `up`,
		`up{job="a",instance=~"x.*"}`: `up{job="a", instance=~"x.*"}`,
		`{__name__=~"a|b"}`:           `{__name__=~"a|b"}`,
		`rate(http_requests_total[5m] offset 1h)`: `rate(http_requests_total[5m] offset 1h)`,
		`foo @ 100 offset -30s`:                   `foo offset -30s @ 100`,
		`sum by (job) (rate(x[1m]))`:              `sum by (job) (rate(x[1m]))`,
		`sum(rate(x[1m])) without (job)`:          `sum without (job) (rate(x[1m]))`,
		`topk(3, x)`:                              `topk (3, x)`,
		`a + b * c`:                               `a + b * c`,
		`2 ^ 3 ^ 2`:                               `512`,
		`-2 ^ 2`:                                  `-4`,
		`a / on (job) group_left (team) b`:        `a / on (job) group_left (team) b`,
		`a > bool 1`:                              `a > bool 1`,
		`a and b or c unless d`:                   `a and b or c unless d`,
		`histogram_quantile(0.9, sum by (le) (rate(h_bucket[5m])))`: `histogram_quantile(0.9, sum by (le) (rate(h_bucket[5m])))`,
		`x[1h30m] @ end()`: `x[1h30m] @ end()`,
	}
	for in, want := range cases {
		e, err := Parse(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		got := fold(e).String()
		if got != want {
			t.Errorf("%s: got %s want %s", in, got, want)
		}
	}
}

// fold evaluates constant scalar sub-expressions, only for this test.
func fold(e Expr) Expr {
	if e.Type() == TypeScalar {
		if v, err := (&Engine{}).Instant(nil, e, 0); err == nil {
			if s, ok := v.(Scalar); ok {
				return &NumberLiteral{s.V}
			}
		}
	}
	return e
}

func TestPrecedence(t *testing.T) {
	e, _ := Parse(`a + b * c - d`)
	b := e.(*Binary)
	if b.Op != "-" || b.LHS.(*Binary).Op != "+" || b.LHS.(*Binary).RHS.(*Binary).Op != "*" {
		t.Fatalf("got %s", e)
	}
	e, _ = Parse(`a or b and c`)
	if e.(*Binary).Op != "or" {
		t.Fatal("and binds tighter than or")
	}
	e, _ = Parse(`a == b + c`)
	if e.(*Binary).Op != "==" {
		t.Fatal("comparison binds looser than +")
	}
}

func TestParseErrors(t *testing.T) {
	bad := map[string]string{
		`{job=~".*"}`:               "non-empty matcher",
		`rate(x)`:                   "expected type matrix",
		`sum(x[5m])`:                "instant vector",
		`1 > 2`:                     "BOOL",
		`x and 1`:                   "set operator",
		`(x)[5m]`:                   "subqueries",
		`x{a=~"("}`:                 "regular expression",
		`foo(x)`:                    "unknown function",
		`x offset 1m offset 2m`:     "multiple",
		`x +`:                       "end of input",
		`"str"`:                     "string",
		`x[0s]`:                     "positive duration",
		`a + on(x) group_left(x) b`: "ON and GROUP",
	}
	for in, want := range bad {
		_, err := Parse(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want error containing %q", in, err, want)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{`sum by (a) (rate(x{y=~"z"}[5m] offset 1m))`, `a / on(b) group_left c`, `-1 ^ 2 > bool 3`,
		`histogram_quantile(0.5, x)`, `x @ start()`, `topk(2, {__name__="a"})`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		e, err := Parse(s)
		if err != nil {
			return
		}
		// What the printer writes must parse back to the same text.
		again, err := Parse(e.String())
		if err != nil {
			t.Fatalf("%q printed as %q which fails: %v", s, e.String(), err)
		}
		if again.String() != e.String() {
			t.Fatalf("%q -> %q -> %q", s, e.String(), again.String())
		}
	})
}
