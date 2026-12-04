package labels

import "testing"

func TestRegexIsAnchored(t *testing.T) {
	cases := []struct {
		re, s string
		want  bool
	}{
		{"a.c", "abc", true},
		{"a.c", "xabc", false},
		{"a.c", "abcx", false},
		{"a|b", "a", true},
		{"a|b", "ab", false},
		{"a|b", "xb", false},
		{".*", "", true},
		{"", "", true},
		{"", "x", false},
	}
	for _, c := range cases {
		m := MustMatcher(MatchRegexp, "l", c.re)
		if got := m.Matches(c.s); got != c.want {
			t.Errorf("%q =~ %q: got %v want %v", c.s, c.re, got, c.want)
		}
		n := MustMatcher(MatchNotRegexp, "l", c.re)
		if got := n.Matches(c.s); got == c.want {
			t.Errorf("%q !~ %q: got %v", c.s, c.re, got)
		}
	}
}

func TestLabelsOps(t *testing.T) {
	ls := FromStrings("b", "2", "__name__", "up", "a", "1", "empty", "")
	if ls.String() != `up{a="1", b="2"}` {
		t.Fatalf("got %s", ls)
	}
	if got := ls.Set("c", "3").Set("a", "").String(); got != `up{b="2", c="3"}` {
		t.Fatalf("got %s", got)
	}
	if Compare(FromStrings("a", "1"), FromStrings("a", "1", "b", "1")) >= 0 {
		t.Fatal("prefix must sort first")
	}
	if !Equal(ls.Keep("a"), FromStrings("a", "1")) || len(ls.WithoutName()) != 2 {
		t.Fatal("keep/drop")
	}
}
