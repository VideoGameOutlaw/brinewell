package promql

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type tokKind int

const (
	tEOF tokKind = iota
	tNum
	tDur
	tStr
	tIdent
	tPunct
)

type token struct {
	kind tokKind
	val  string
	pos  int
	num  float64
	dur  int64
}

var durationUnits = []struct {
	name string
	ms   int64
}{
	{"y", 365 * 24 * 3600 * 1000}, {"w", 7 * 24 * 3600 * 1000}, {"d", 24 * 3600 * 1000},
	{"h", 3600 * 1000}, {"m", 60 * 1000}, {"s", 1000}, {"ms", 1},
}

func isIdentStart(c byte) bool {
	return c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool { return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') }

// parseNumber follows Prometheus: an integer with Go's base prefixes first
// (so 0x1f is 31 and 010 is 8), otherwise a decimal float.
func parseNumber(s string) (float64, error) {
	if n, err := strconv.ParseInt(s, 0, 64); err == nil {
		return float64(n), nil
	}
	return strconv.ParseFloat(s, 64)
}

// lex splits the input into tokens.
func lex(s string) ([]token, error) {
	var out []token
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case isDigit(c) || (c == '.' && i+1 < len(s) && isDigit(s[i+1])):
			start := i
			if d, n, ok := lexDuration(s[i:]); ok {
				out = append(out, token{kind: tDur, val: s[i : i+n], pos: i, dur: d})
				i += n
				continue
			}
			if c == '0' && i+1 < len(s) && (s[i+1] == 'x' || s[i+1] == 'X') {
				// Hexadecimal, as in Prometheus: 0x1f.
				i += 2
				for i < len(s) && (isHexDigit(s[i]) || s[i] == '.') {
					i++
				}
			}
			for i < len(s) && (isDigit(s[i]) || s[i] == '.') {
				i++
			}
			if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
				j := i + 1
				if j < len(s) && (s[j] == '+' || s[j] == '-') {
					j++
				}
				if j < len(s) && isDigit(s[j]) {
					i = j
					for i < len(s) && isDigit(s[i]) {
						i++
					}
				}
			}
			f, err := parseNumber(s[start:i])
			if err != nil {
				return nil, fmt.Errorf("bad number %q at %d", s[start:i], start)
			}
			if i < len(s) && isIdentStart(s[i]) {
				return nil, fmt.Errorf("bad number or duration at %d", start)
			}
			out = append(out, token{kind: tNum, val: s[start:i], pos: start, num: f})
		case isIdentStart(c):
			start := i
			for i < len(s) && (isIdentStart(s[i]) || isDigit(s[i])) {
				i++
			}
			out = append(out, token{kind: tIdent, val: s[start:i], pos: start})
		case c == '"' || c == '\'' || c == '`':
			start := i
			i++
			for i < len(s) && s[i] != c {
				if s[i] == '\\' && c != '`' {
					i++
				}
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated string at %d", start)
			}
			i++
			raw := s[start:i]
			var v string
			var err error
			switch c {
			case '`':
				v = raw[1 : len(raw)-1]
			case '\'':
				body := strings.ReplaceAll(raw[1:len(raw)-1], `\'`, `'`)
				v, err = strconv.Unquote(`"` + strings.ReplaceAll(body, `"`, `\"`) + `"`)
			default:
				v, err = strconv.Unquote(raw)
			}
			if err != nil {
				return nil, fmt.Errorf("bad string %s at %d", raw, start)
			}
			out = append(out, token{kind: tStr, val: v, pos: start})
		default:
			two := ""
			if i+1 < len(s) {
				two = s[i : i+2]
			}
			switch two {
			case "==", "!=", ">=", "<=", "=~", "!~":
				out = append(out, token{kind: tPunct, val: two, pos: i})
				i += 2
				continue
			}
			if strings.IndexByte("+-*/%^<>=(){}[],@", c) < 0 {
				return nil, fmt.Errorf("unexpected character %q at %d", c, i)
			}
			out = append(out, token{kind: tPunct, val: string(c), pos: i})
			i++
		}
	}
	return append(out, token{kind: tEOF, pos: len(s)}), nil
}

// lexDuration reads a duration such as 5m or 1h30m. Units must go from
// larger to smaller and appear once each.
func lexDuration(s string) (int64, int, bool) {
	var total int64
	i, next := 0, 0
	for i < len(s) && isDigit(s[i]) {
		j := i
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		n, err := strconv.ParseInt(s[i:j], 10, 64)
		if err != nil || n > 1<<40 {
			return 0, 0, false
		}
		matched := false
		for u := next; u < len(durationUnits); u++ {
			name := durationUnits[u].name
			if strings.HasPrefix(s[j:], name) && !(name == "m" && strings.HasPrefix(s[j:], "ms")) {
				if n > (math.MaxInt64-total)/durationUnits[u].ms {
					return 0, 0, false // overflows int64 milliseconds
				}
				total += n * durationUnits[u].ms
				i = j + len(name)
				next = u + 1
				matched = true
				break
			}
		}
		if !matched {
			break
		}
	}
	if next == 0 || (i < len(s) && (isIdentStart(s[i]) || isDigit(s[i]) || s[i] == '.')) {
		return 0, 0, false
	}
	return total, i, true
}
