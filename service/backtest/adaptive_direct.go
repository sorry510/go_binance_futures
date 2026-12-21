package backtest

import (
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/builtin"
)

// A bound entry can bypass bytecode only for this closed, total subset.
// The window compiler already checks lexical scope and registers every
// series. bindFields verifies their concrete types and minimum lengths,
// including fields on branches not reached on the first observation.
type directKind uint8

const (
	unsupportedKind directKind = iota
	booleanKind
	integerKind
	mixedKind
	floatKind
)

type directScope map[string]directKind

func (s directScope) series(node ast.Node) bool {
	m, ok := node.(*ast.MemberNode)
	if !ok || m.Method || m.Optional {
		return false
	}
	id, ok := m.Node.(*ast.IdentifierNode)
	if !ok || s[id.Value] != unsupportedKind {
		return false
	}
	_, ok = m.Property.(*ast.StringNode)
	return ok
}

func (s directScope) fixedSlice(node ast.Node) bool {
	a, ok := node.(*ast.SliceNode)
	if !ok {
		return false
	}
	lo, l := a.From.(*ast.IntegerNode)
	hi, h := a.To.(*ast.IntegerNode)
	return l && h && lo.Value >= 0 && hi.Value > lo.Value && hi.Value <= 1<<20 && s.series(a.Node)
}

func (s directScope) kind(node ast.Node) directKind {
	switch n := node.(type) {
	case *ast.BoolNode:
		return booleanKind
	case *ast.IntegerNode:
		if n.Value >= 0 && int64(n.Value) <= 1<<53 {
			return integerKind
		}
	case *ast.FloatNode:
		return floatKind
	case *ast.IdentifierNode:
		if n.Value == "NowPrice" {
			return floatKind
		}
		return s[n.Value]
	case *ast.VariableDeclaratorNode:
		// Expr rejects shadowing, even in an unreachable initializer.
		if _, exists := builtin.Index[n.Name]; exists {
			return unsupportedKind
		}
		switch n.Name {
		case "SystemStartTime", "NowTime", "NowPrice", "NowSymbolPercentChange", "NowSymbolClose", "NowSymbolOpen", "NowSymbolLow", "NowSymbolHigh", "FundingRate", "OpenStrategyHash", "KdjSimple", "IsAsc", "IsDesc", "Positions":
			return unsupportedKind
		}
		v := s.kind(n.Value)
		if v != unsupportedKind {
			s[n.Name] = v
			body := s.kind(n.Expr)
			delete(s, n.Name)
			return body
		}
	case *ast.MemberNode:
		if i, ok := n.Property.(*ast.IntegerNode); ok && i.Value >= 0 && i.Value <= 1<<20 && s.series(n.Node) {
			return floatKind
		}
	case *ast.UnaryNode:
		k := s.kind(n.Node)
		if n.Operator == "-" && k >= integerKind || (n.Operator == "!" || n.Operator == "not") && k == booleanKind {
			return k
		}
	case *ast.BinaryNode:
		if n.Operator == "%" {
			if id, ok := n.Left.(*ast.IdentifierNode); ok && id.Value == "NowTime" {
				if d, ok := n.Right.(*ast.IntegerNode); ok && d.Value > 0 && d.Value <= 86400000 {
					return integerKind
				}
			}
		}
		a, b := s.kind(n.Left), s.kind(n.Right)
		switch n.Operator {
		case "&&", "||", "and", "or":
			if a == booleanKind && b == booleanKind {
				return booleanKind
			}
		case "==", "!=", "<", "<=", ">", ">=":
			if a >= integerKind && b >= integerKind {
				return booleanKind
			}
		case "+", "-", "*", "/":
			// Do not silently convert integer-only arithmetic to floating point.
			if a >= integerKind && b >= integerKind && (a == floatKind || b == floatKind) {
				return floatKind
			}
		}
	case *ast.ConditionalNode:
		if s.kind(n.Cond) == booleanKind {
			a, b := s.kind(n.Exp1), s.kind(n.Exp2)
			if a >= integerKind && b >= integerKind && a != b {
				return mixedKind
			}
			if a == b {
				return a
			}
		}
	case *ast.BuiltinNode:
		if n.Throws || n.Map != nil || n.Threshold != nil || len(n.Arguments) == 0 {
			return unsupportedKind
		}
		args := n.Arguments
		if len(args) == 1 {
			if n.Name == "abs" && s.kind(args[0]) == floatKind {
				return floatKind
			}
			if n.Name == "len" && s.series(args[0]) {
				return integerKind
			}
			switch n.Name {
			case "sum", "mean", "min", "max":
				if s.fixedSlice(args[0]) {
					return floatKind
				}
			}
			if a, ok := args[0].(*ast.ArrayNode); ok {
				args = a.Nodes
			}
		}
		if len(args) == 2 && (n.Name == "all" || n.Name == "any" || n.Name == "none" || n.Name == "one") && s.fixedSlice(args[0]) {
			if p, ok := args[1].(*ast.PredicateNode); ok {
				if cmp, ok := p.Node.(*ast.BinaryNode); ok && numericComparisons[cmp.Operator] != nil {
					if ptr, ok := cmp.Left.(*ast.PointerNode); ok && ptr.Name == "" && s.kind(cmp.Right) >= integerKind {
						return booleanKind
					}
				}
			}
		}
		if (n.Name == "min" || n.Name == "max") && len(args) > 1 {
			for _, a := range args {
				if s.kind(a) != floatKind {
					return unsupportedKind
				}
			}
			return floatKind
		}
	}
	return unsupportedKind
}
