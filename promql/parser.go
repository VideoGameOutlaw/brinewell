package promql

import (
	"fmt"
	"math"
	"strings"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// ParseError describes where parsing failed.
type ParseError struct {
	Pos int
	Msg string
}

func (e *ParseError) Error() string { return fmt.Sprintf("parse error at char %d: %s", e.Pos+1, e.Msg) }

type parser struct {
	toks []token
	i    int
}

// Parse parses and type-checks an expression.
func Parse(input string) (expr Expr, err error) {
	toks, lerr := lex(input)
	if lerr != nil {
		return nil, &ParseError{0, lerr.Error()}
	}
	p := &parser{toks: toks}
	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(*ParseError)
			if !ok {
				panic(r)
			}
			expr, err = nil, pe
		}
	}()
	expr = p.expr(0)
	if p.peek().kind != tEOF {
		p.fail("unexpected %q", p.peek().val)
	}
	if expr.Type() == TypeString {
		p.fail("string results are not supported")
	}
	return expr, nil
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	return t
}

func (p *parser) fail(format string, args ...any) {
	panic(&ParseError{p.peek().pos, fmt.Sprintf(format, args...)})
}

func (p *parser) is(val string) bool {
	t := p.peek()
	return (t.kind == tPunct || t.kind == tIdent) && t.val == val
}

func (p *parser) expect(val string) {
	if !p.is(val) {
		p.fail("expected %q, found %q", val, p.peek().val)
	}
	p.next()
}

var precedence = map[string]int{
	"or": 1, "and": 2, "unless": 2,
	"==": 3, "!=": 3, "<": 3, ">": 3, "<=": 3, ">=": 3,
	"+": 4, "-": 4, "*": 5, "/": 5, "%": 5, "^": 6,
}

func isComparison(op string) bool { return precedence[op] == 3 }
func isSetOp(op string) bool      { return op == "and" || op == "or" || op == "unless" }

func (p *parser) binaryOp() (string, int, bool) {
	t := p.peek()
	if t.kind != tPunct && t.kind != tIdent {
		return "", 0, false
	}
	prec, ok := precedence[t.val]
	return t.val, prec, ok
}

func (p *parser) expr(minPrec int) Expr {
	lhs := p.unary()
	for {
		op, prec, ok := p.binaryOp()
		if !ok || prec < minPrec {
			return lhs
		}
		p.next()
		b := &Binary{Op: op, LHS: lhs}
		p.binaryModifiers(b)
		nextMin := prec + 1
		if op == "^" {
			nextMin = prec // right associative
		}
		b.RHS = p.expr(nextMin)
		p.checkBinary(b)
		lhs = b
	}
}

func (p *parser) binaryModifiers(b *Binary) {
	if p.is("bool") {
		p.next()
		if !isComparison(b.Op) {
			p.fail("bool modifier only allowed on comparison operators")
		}
		b.Bool = true
	}
	if p.is("on") || p.is("ignoring") {
		b.On = p.next().val == "on"
		b.Ignoring = !b.On
		b.Labels = p.labelList()
		if p.is("group_left") || p.is("group_right") {
			if isSetOp(b.Op) {
				p.fail("no grouping allowed for %q operation", b.Op)
			}
			b.Group = strings.TrimPrefix(p.next().val, "group_")
			if p.is("(") {
				b.Include = p.labelList()
			}
		}
	}
}

func (p *parser) labelList() []string {
	p.expect("(")
	var out []string
	for !p.is(")") {
		t := p.next()
		if t.kind != tIdent {
			p.fail("expected label name")
		}
		out = append(out, t.val)
		if !p.is(",") {
			break
		}
		p.next()
	}
	p.expect(")")
	if out == nil {
		out = []string{}
	}
	return out
}

func (p *parser) checkBinary(b *Binary) {
	lt, rt := b.LHS.Type(), b.RHS.Type()
	for _, t := range []ValueType{lt, rt} {
		if t != TypeScalar && t != TypeVector {
			p.fail("binary expression must contain only scalar and instant vector types")
		}
	}
	if isSetOp(b.Op) && (lt != TypeVector || rt != TypeVector) {
		p.fail("set operator %q not allowed in binary scalar expression", b.Op)
	}
	if isComparison(b.Op) && lt == TypeScalar && rt == TypeScalar && !b.Bool {
		p.fail("comparisons between scalars must use BOOL modifier")
	}
	if (b.On || b.Ignoring) && (lt != TypeVector || rt != TypeVector) {
		p.fail("vector matching only allowed between instant vectors")
	}
	if b.Group != "" {
		for _, l := range b.Include {
			for _, m := range b.Labels {
				if b.On && l == m {
					p.fail("label %q must not occur in ON and GROUP clause at once", l)
				}
			}
		}
	}
}

func (p *parser) unary() Expr {
	if p.is("-") || p.is("+") {
		neg := p.next().val == "-"
		e := p.expr(precedence["^"])
		if e.Type() != TypeScalar && e.Type() != TypeVector {
			p.fail("unary expression only allowed on expressions of type scalar or instant vector")
		}
		if !neg {
			return e
		}
		if n, ok := e.(*NumberLiteral); ok {
			return &NumberLiteral{-n.Val}
		}
		return &Unary{e}
	}
	return p.postfix(p.primary())
}

var aggregations = map[string]bool{"sum": true, "avg": true, "min": true, "max": true, "count": true,
	"topk": true, "bottomk": true, "quantile": true}

func (p *parser) primary() Expr {
	t := p.peek()
	switch t.kind {
	case tNum:
		p.next()
		return &NumberLiteral{t.num}
	case tStr:
		p.next()
		return &StringLiteral{t.val}
	case tDur:
		p.fail("unexpected duration %q", t.val)
	case tPunct:
		switch t.val {
		case "(":
			p.next()
			e := p.expr(0)
			p.expect(")")
			return &Paren{e}
		case "{":
			return p.selector("")
		}
		p.fail("unexpected %q", t.val)
	case tIdent:
		p.next()
		low := strings.ToLower(t.val)
		if aggregations[t.val] && (p.is("(") || p.is("by") || p.is("without")) {
			return p.aggregate(t.val)
		}
		if _, ok := functions[t.val]; ok && p.is("(") {
			return p.call(t.val)
		}
		if p.is("(") {
			p.fail("unknown function %q", t.val)
		}
		if low == "inf" {
			return &NumberLiteral{math.Inf(1)}
		}
		if low == "nan" {
			return &NumberLiteral{math.NaN()}
		}
		switch t.val {
		case "by", "without", "on", "ignoring", "group_left", "group_right", "bool", "offset", "and", "or", "unless":
			p.i--
			p.fail("unexpected keyword %q", t.val)
		}
		return p.selector(t.val)
	}
	p.fail("unexpected end of input")
	return nil
}

func (p *parser) selector(name string) Expr {
	vs := &VectorSelector{Name: name}
	if name != "" {
		vs.Matchers = append(vs.Matchers, labels.MustMatcher(labels.MatchEqual, labels.MetricName, name))
	}
	if p.is("{") {
		p.next()
		for !p.is("}") {
			lt := p.next()
			if lt.kind != tIdent {
				p.fail("expected label name, found %q", lt.val)
			}
			op := p.next()
			types := map[string]labels.MatchType{"=": labels.MatchEqual, "!=": labels.MatchNotEqual,
				"=~": labels.MatchRegexp, "!~": labels.MatchNotRegexp}
			mt, ok := types[op.val]
			if !ok || op.kind != tPunct {
				p.i--
				p.fail("expected label matching operator, found %q", op.val)
			}
			vt := p.next()
			if vt.kind != tStr {
				p.i--
				p.fail("expected string, found %q", vt.val)
			}
			m, err := labels.NewMatcher(mt, lt.val, vt.val)
			if err != nil {
				p.i--
				p.fail("%v", err)
			}
			if lt.val == labels.MetricName && name != "" {
				p.fail("metric name must not be set twice")
			}
			vs.Matchers = append(vs.Matchers, m)
			if !p.is(",") {
				break
			}
			p.next()
		}
		p.expect("}")
	}
	nonEmpty := false
	for _, m := range vs.Matchers {
		if !m.Matches("") {
			nonEmpty = true
		}
	}
	if !nonEmpty {
		p.fail("vector selector must contain at least one non-empty matcher")
	}
	return vs
}

func (p *parser) postfix(e Expr) Expr {
	if p.is("[") {
		p.next()
		vs, ok := e.(*VectorSelector)
		if !ok {
			p.fail("ranges only allowed for vector selectors (subqueries are not supported)")
		}
		d := p.next()
		if d.kind != tDur || d.dur <= 0 {
			p.i--
			p.fail("expected a positive duration in range, found %q", d.val)
		}
		p.expect("]")
		e = &MatrixSelector{VS: vs, Range: d.dur}
	}
	for p.is("offset") || p.is("@") {
		var vs *VectorSelector
		switch s := e.(type) {
		case *VectorSelector:
			vs = s
		case *MatrixSelector:
			vs = s.VS
		default:
			p.fail("offset and @ modifiers are only allowed on selectors")
		}
		if p.next().val == "offset" {
			if vs.Offset != 0 {
				p.fail("offset may not be set multiple times")
			}
			neg := false
			if p.is("-") {
				p.next()
				neg = true
			}
			d := p.next()
			if d.kind != tDur {
				p.i--
				p.fail("expected duration after offset")
			}
			vs.Offset = d.dur
			if neg {
				vs.Offset = -d.dur
			}
			continue
		}
		if vs.At != nil || vs.AtStart || vs.AtEnd {
			p.fail("@ <timestamp> may not be set multiple times")
		}
		switch {
		case p.is("start") || p.is("end"):
			fn := p.next().val
			p.expect("(")
			p.expect(")")
			vs.AtStart, vs.AtEnd = fn == "start", fn == "end"
		default:
			neg := false
			if p.is("-") {
				p.next()
				neg = true
			}
			n := p.next()
			if n.kind != tNum || math.IsNaN(n.num) || math.IsInf(n.num, 0) {
				p.i--
				p.fail("expected a timestamp after @")
			}
			ms := int64(math.Round(n.num * 1000))
			if neg {
				ms = -ms
			}
			vs.At = &ms
		}
	}
	return e
}

func (p *parser) aggregate(op string) Expr {
	a := &Aggregate{Op: op}
	grouping := func() {
		if p.is("by") || p.is("without") {
			a.Without = p.next().val == "without"
			a.By = !a.Without
			a.Grouping = p.labelList()
		}
	}
	grouping()
	p.expect("(")
	needsParam := op == "topk" || op == "bottomk" || op == "quantile"
	if needsParam {
		a.Param = p.expr(0)
		if a.Param.Type() != TypeScalar {
			p.fail("expected scalar parameter for %s", op)
		}
		p.expect(",")
	}
	a.Expr = p.expr(0)
	p.expect(")")
	if !a.By && !a.Without {
		grouping()
	}
	if a.Expr.Type() != TypeVector {
		p.fail("expected instant vector in aggregation %s", op)
	}
	return a
}

func (p *parser) call(name string) Expr {
	sig := functions[name]
	p.expect("(")
	c := &Call{Func: name}
	for !p.is(")") {
		c.Args = append(c.Args, p.expr(0))
		if !p.is(",") {
			break
		}
		p.next()
	}
	p.expect(")")
	if len(c.Args) != len(sig.args) {
		p.i--
		p.fail("%s expects %d arguments, got %d", name, len(sig.args), len(c.Args))
	}
	for i, a := range c.Args {
		if a.Type() != sig.args[i] {
			p.i--
			p.fail("expected type %s in call to %s, got %s", sig.args[i], name, a.Type())
		}
	}
	return c
}
