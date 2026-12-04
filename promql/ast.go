// Package promql parses and evaluates a subset of the Prometheus query
// language.
package promql

import (
	"strconv"
	"strings"

	"github.com/VideoGameOutlaw/brinewell/labels"
)

// ValueType is the type of an expression's result.
type ValueType string

// Value types.
const (
	TypeScalar ValueType = "scalar"
	TypeVector ValueType = "vector"
	TypeMatrix ValueType = "matrix"
	TypeString ValueType = "string"
)

// Expr is a parsed expression.
type Expr interface {
	Type() ValueType
	String() string
}

// NumberLiteral is a float constant.
type NumberLiteral struct{ Val float64 }

// StringLiteral is a string constant.
type StringLiteral struct{ Val string }

// VectorSelector selects series by matchers. Offset and At are in ms.
type VectorSelector struct {
	Name     string
	Matchers []*labels.Matcher
	Offset   int64
	At       *int64
	AtStart  bool
	AtEnd    bool
}

// MatrixSelector is a vector selector with a range.
type MatrixSelector struct {
	VS    *VectorSelector
	Range int64
}

// Call is a function call.
type Call struct {
	Func string
	Args []Expr
}

// Aggregate is sum, avg, min, max, count, topk, bottomk or quantile.
type Aggregate struct {
	Op       string
	Expr     Expr
	Param    Expr
	Grouping []string
	Without  bool
	By       bool
}

// Binary is a binary operation with optional vector matching.
type Binary struct {
	Op       string
	LHS, RHS Expr
	Bool     bool
	On       bool     // on(...) given
	Ignoring bool     // ignoring(...) given
	Labels   []string // the on/ignoring list
	Group    string   // "", "left" or "right"
	Include  []string // extra labels copied from the "one" side
}

// Unary is a negation.
type Unary struct{ Expr Expr }

// Paren is a parenthesised expression.
type Paren struct{ Expr Expr }

// Type implementations.
func (*NumberLiteral) Type() ValueType  { return TypeScalar }
func (*StringLiteral) Type() ValueType  { return TypeString }
func (*VectorSelector) Type() ValueType { return TypeVector }
func (*MatrixSelector) Type() ValueType { return TypeMatrix }
func (c *Call) Type() ValueType         { return functions[c.Func].ret }
func (*Aggregate) Type() ValueType      { return TypeVector }
func (u *Unary) Type() ValueType        { return u.Expr.Type() }
func (p *Paren) Type() ValueType        { return p.Expr.Type() }
func (b *Binary) Type() ValueType {
	if b.LHS.Type() == TypeScalar && b.RHS.Type() == TypeScalar {
		return TypeScalar
	}
	return TypeVector
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// FormatDuration prints ms in the largest exact units, as Prometheus does.
func FormatDuration(ms int64) string {
	if ms == 0 {
		return "0s"
	}
	var b strings.Builder
	if ms < 0 {
		b.WriteByte('-')
		ms = -ms
	}
	for _, u := range durationUnits {
		if ms >= u.ms {
			b.WriteString(strconv.FormatInt(ms/u.ms, 10))
			b.WriteString(u.name)
			ms %= u.ms
		}
	}
	return b.String()
}

func (n *NumberLiteral) String() string { return formatFloat(n.Val) }
func (s *StringLiteral) String() string { return strconv.Quote(s.Val) }

func (v *VectorSelector) String() string { return v.base() + v.modifiers() }

func (v *VectorSelector) base() string {
	var b strings.Builder
	b.WriteString(v.Name)
	var ms []string
	for _, m := range v.Matchers {
		if m.Name == labels.MetricName && m.Type == labels.MatchEqual && m.Value == v.Name {
			continue
		}
		ms = append(ms, m.String())
	}
	if len(ms) > 0 || v.Name == "" {
		b.WriteString("{" + strings.Join(ms, ", ") + "}")
	}
	return b.String()
}

func (v *VectorSelector) modifiers() string {
	s := ""
	if v.Offset != 0 {
		s += " offset " + FormatDuration(v.Offset)
	}
	switch {
	case v.AtStart:
		s += " @ start()"
	case v.AtEnd:
		s += " @ end()"
	case v.At != nil:
		s += " @ " + strconv.FormatFloat(float64(*v.At)/1000, 'f', -1, 64)
	}
	return s
}

func (m *MatrixSelector) String() string {
	return m.VS.base() + "[" + FormatDuration(m.Range) + "]" + m.VS.modifiers()
}

func (c *Call) String() string {
	args := make([]string, len(c.Args))
	for i, a := range c.Args {
		args[i] = a.String()
	}
	return c.Func + "(" + strings.Join(args, ", ") + ")"
}

func (a *Aggregate) String() string {
	s := a.Op
	if a.Without {
		s += " without (" + strings.Join(a.Grouping, ", ") + ")"
	} else if a.By {
		s += " by (" + strings.Join(a.Grouping, ", ") + ")"
	}
	s += " ("
	if a.Param != nil {
		s += a.Param.String() + ", "
	}
	return s + a.Expr.String() + ")"
}

func (b *Binary) String() string {
	s := b.LHS.String() + " " + b.Op
	if b.Bool {
		s += " bool"
	}
	if b.On {
		s += " on (" + strings.Join(b.Labels, ", ") + ")"
	} else if b.Ignoring {
		s += " ignoring (" + strings.Join(b.Labels, ", ") + ")"
	}
	if b.Group != "" {
		s += " group_" + b.Group + " (" + strings.Join(b.Include, ", ") + ")"
	}
	return s + " " + b.RHS.String()
}

func (u *Unary) String() string { return "-" + u.Expr.String() }
func (p *Paren) String() string { return "(" + p.Expr.String() + ")" }

type funcSig struct {
	args []ValueType
	ret  ValueType
}

var functions = map[string]funcSig{}

func init() {
	m := []ValueType{TypeMatrix}
	for _, f := range []string{"rate", "irate", "increase", "delta", "avg_over_time", "sum_over_time",
		"min_over_time", "max_over_time", "count_over_time", "last_over_time", "present_over_time",
		"stddev_over_time", "stdvar_over_time"} {
		functions[f] = funcSig{m, TypeVector}
	}
	functions["quantile_over_time"] = funcSig{[]ValueType{TypeScalar, TypeMatrix}, TypeVector}
	for _, f := range []string{"abs", "ceil", "floor", "sqrt"} {
		functions[f] = funcSig{[]ValueType{TypeVector}, TypeVector}
	}
	functions["clamp"] = funcSig{[]ValueType{TypeVector, TypeScalar, TypeScalar}, TypeVector}
	functions["clamp_min"] = funcSig{[]ValueType{TypeVector, TypeScalar}, TypeVector}
	functions["clamp_max"] = funcSig{[]ValueType{TypeVector, TypeScalar}, TypeVector}
	functions["histogram_quantile"] = funcSig{[]ValueType{TypeScalar, TypeVector}, TypeVector}
	functions["time"] = funcSig{nil, TypeScalar}
	functions["vector"] = funcSig{[]ValueType{TypeScalar}, TypeVector}
	functions["scalar"] = funcSig{[]ValueType{TypeVector}, TypeScalar}
}
