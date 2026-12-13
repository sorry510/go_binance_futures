package backtest

import (
	"strings"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/builtin"
	rt "github.com/expr-lang/expr/vm/runtime"
)

// Only pure scalar operations with validated inputs are eligible. The
// language's own numeric helpers preserve mixed int/float comparisons.
type windowExpr struct {
	eval   func() any
	live   bool
	number func() float64
	cost   int
}

type windowCompiler struct {
	window    *entryWindow
	locals    map[string]windowExpr
	pointer   *float64
	liveReads int
	cost      int
}

const liveMinute uint64 = 1 << 63

// Save dependencies with the value. Another branch may read a cached
// variable without visiting the original fields again.
func (c *windowCompiler) cached(e windowExpr, version *uint64) windowExpr {
	w := c.window
	if e.number != nil {
		return floatExpr(cachedValue(w, version, e.number), e.live)
	}
	return windowExpr{eval: cachedValue(w, version, e.eval), live: e.live}
}

// Carry stable subexpressions across unrelated interval boundaries. A
// normal rebuild, including a position change, always starts a new epoch.
func cachedValue[T any](w *entryWindow, version *uint64, eval func() T) func() T {
	var saved, epoch, inputs uint64
	var expires int64
	var value T
	return func() T {
		if saved != *version {
			if epoch != w.epoch || w.now >= expires {
				parent := w.observed
				w.observed = 0
				value = eval()
				inputs = w.observed
				w.observed = parent
				epoch = w.epoch
				if version == &w.generation && w.plan != nil && w.plan.active {
					expires = w.deadline(inputs)
				} else {
					expires = 0
				}
			}
			saved = *version
		}
		w.observed |= inputs
		return value
	}
}

func (c *windowCompiler) memo(e windowExpr) windowExpr {
	if e.live || e.eval == nil {
		return e
	}
	return c.cached(e, &c.window.generation)
}

func (c *windowCompiler) local(v windowExpr) windowExpr {
	if v.live {
		return c.cached(v, &c.window.minute)
	}
	return c.memo(v)
}

// For A && B, a false B alone proves the result, even if A changes.
// For A || B, a true B gives the same guarantee. Keep short-circuit order.
func (c *windowCompiler) logical(a, b windowExpr, stop bool) windowExpr {
	w := c.window
	return windowExpr{eval: func() any {
		parent := w.observed
		if a.eval().(bool) == stop {
			return stop
		}
		left := w.observed
		w.observed = parent
		right := b.eval().(bool)
		if right != stop {
			w.observed |= left
		}
		return right
	}, live: a.live || b.live}
}

func (c *windowCompiler) bind(n ast.Node, required int) (*seriesBinding, string) {
	m, ok := n.(*ast.MemberNode)
	if !ok || m.Optional || m.Method {
		return nil, ""
	}
	id, ok := m.Node.(*ast.IdentifierNode)
	if !ok {
		return nil, ""
	}
	field, ok := m.Property.(*ast.StringNode)
	if !ok {
		return nil, ""
	}
	w := c.window
	if id.Value == "FundingRate" && field.Value == "Data" {
		w.funding = true
	} else if _, ok := w.names[id.Value]; !ok {
		return nil, ""
	}
	key := seriesField{id.Value, field.Value}
	slot := w.fields[key]
	if slot == nil {
		slot = &seriesBinding{source: w.sources[id.Value]}
		w.fields[key] = slot
	}
	slot.required = max(slot.required, required)
	return slot, id.Value
}

func (c *windowCompiler) compile(node ast.Node) windowExpr {
	outer := c.cost
	c.cost = 0
	result := c.compileNode(node)
	result.cost = max(result.cost, c.cost)
	c.cost = max(outer, result.cost)
	return result
}

func (c *windowCompiler) compileNode(node ast.Node) windowExpr {
	switch n := node.(type) {
	case *ast.IntegerNode:
		return windowExpr{eval: func() any { return n.Value }}
	case *ast.FloatNode:
		return floatExpr(func() float64 { return n.Value }, false)
	case *ast.BoolNode:
		return windowExpr{eval: func() any { return n.Value }}
	case *ast.StringNode:
		if c.window.closing {
			return windowExpr{eval: func() any { return n.Value }}
		}
	case *ast.IdentifierNode:
		if c.window.closing {
			switch n.Value {
			case "ROI":
				c.liveReads++
				return floatExpr(func() float64 { return c.window.env["ROI"].(float64) }, true)
			case "OpenStrategyHash":
				return windowExpr{eval: func() any { return c.window.position.OpenStrategyHash }}
			}
		}
		if n.Value == "NowPrice" {
			c.window.price = true
			c.liveReads++
			return floatExpr(func() float64 { c.window.observed |= liveMinute; return c.window.env["NowPrice"].(float64) }, true)
		}
		if n.Value == "NowTime" {
			c.window.clock = true
			c.liveReads++
			return windowExpr{eval: func() any { c.window.observed |= liveMinute; return c.window.now }, live: true}
		}
		v := c.locals[n.Value]
		if v.live {
			c.liveReads++
		}
		return v
	case *ast.PointerNode:
		if p := c.pointer; p != nil && n.Name == "" {
			return floatExpr(func() float64 { return *p }, true)
		}
	case *ast.VariableDeclaratorNode:
		if c.window.closing && (n.Name == "ROI" || n.Name == "Position" || n.Name == "OpenStrategyHash") {
			break
		}
		if c.pointer != nil || n.Name == "NowPrice" || n.Name == "NowTime" || n.Name == "FundingRate" {
			break
		}
		if _, ok := c.window.names[n.Name]; ok {
			break
		}
		if _, ok := c.locals[n.Name]; ok {
			break
		}
		v := c.compile(n.Value)
		if v.eval == nil {
			break
		}
		local := c.local(v)
		local.cost = v.cost
		c.locals[n.Name] = local
		body := c.compile(n.Expr)
		delete(c.locals, n.Name)
		return body
	case *ast.MemberNode:
		if id, ok := n.Node.(*ast.IdentifierNode); ok && c.window.closing && id.Value == "Position" && !n.Optional && !n.Method {
			if f, ok := n.Property.(*ast.StringNode); ok && f.Value == "EntryPrice" {
				return floatExpr(func() float64 { return c.window.position.EntryPrice }, false)
			}
		}
		idx, ok := n.Property.(*ast.IntegerNode)
		if !ok || idx.Value < 0 || idx.Value > 1<<20 || n.Optional || n.Method {
			break
		}
		slot, name := c.bind(n.Node, idx.Value+1)
		if slot == nil {
			break
		}
		if name != "FundingRate" && !strings.HasPrefix(name, "kline_") {
			c.cost = 1
		}
		live := idx.Value == 0 && name != "FundingRate"
		if live {
			c.liveReads++
			if !strings.HasPrefix(name, "kline_") {
				if !c.window.closing {
					break
				}
			} else {
				switch n.Node.(*ast.MemberNode).Property.(*ast.StringNode).Value {
				case "Amount", "Qps", "High", "Low", "TakerBuyAmount", "TakerBuyRatio":
					c.window.forming = true
				case "Close", "Open":
				default:
					return windowExpr{}
				}
			}
		}
		return floatExpr(func() float64 {
			if live {
				c.window.observed |= liveMinute
			}
			c.window.observed |= slot.source
			return slot.series()[idx.Value]
		}, live)
	case *ast.UnaryNode:
		v := c.compile(n.Node)
		if v.eval == nil {
			break
		}
		switch n.Operator {
		case "-":
			if v.number != nil {
				return floatExpr(func() float64 { return -v.number() }, v.live)
			}
			return windowExpr{eval: func() any { return rt.Negate(v.eval()) }, live: v.live}
		case "!", "not":
			return windowExpr{eval: func() any { return !v.eval().(bool) }, live: v.live}
		}
	case *ast.BinaryNode:
		if timed := c.clockGuard(n); timed.eval != nil {
			return timed
		}
		if !c.window.closing && c.pointer == nil && (n.Operator == "&&" || n.Operator == "and") {
			return c.conjunction(n)
		}
		a, b := c.compile(n.Left), c.compile(n.Right)
		if a.eval == nil || b.eval == nil {
			break
		}
		if n.Operator == "%" {
			divisor, ok := n.Right.(*ast.IntegerNode)
			if !ok || divisor.Value == 0 {
				break
			}
		}
		live := a.live || b.live
		if live {
			a, b = c.memo(a), c.memo(b)
		}
		switch n.Operator {
		case "&&", "and":
			return c.logical(a, b, false)
		case "||", "or":
			return c.logical(a, b, true)
		}
		if a.number != nil || b.number != nil {
			if op := floatBinary(n, a, b); op.eval != nil {
				return op
			}
		}
		if f := scalarOps[n.Operator]; f != nil {
			return windowExpr{eval: func() any { return f(a.eval(), b.eval()) }, live: live}
		}
	case *ast.ConditionalNode:
		cond, x, y := c.compile(n.Cond), c.compile(n.Exp1), c.compile(n.Exp2)
		if cond.eval == nil || x.eval == nil || y.eval == nil {
			break
		}
		return windowExpr{eval: func() any {
			if cond.eval().(bool) {
				return x.eval()
			}
			return y.eval()
		}, live: cond.live || x.live || y.live}
	case *ast.BuiltinNode:
		return c.call(n)
	}
	return windowExpr{}
}

var scalarOps = map[string]func(any, any) any{
	"+": rt.Add, "-": rt.Subtract, "*": rt.Multiply,
	"/":  func(a, b any) any { return rt.Divide(a, b) },
	"%":  func(a, b any) any { return rt.Modulo(a, b) },
	"==": func(a, b any) any { return rt.Equal(a, b) },
	"!=": func(a, b any) any { return !rt.Equal(a, b) },
	"<":  func(a, b any) any { return rt.Less(a, b) },
	">":  func(a, b any) any { return rt.More(a, b) },
	"<=": func(a, b any) any { return rt.LessOrEqual(a, b) },
	">=": func(a, b any) any { return rt.MoreOrEqual(a, b) },
}

func (c *windowCompiler) call(n *ast.BuiltinNode) windowExpr {
	args := n.Arguments
	if len(args) == 0 {
		return windowExpr{}
	}
	switch n.Name {
	case "len":
		if slot, _ := c.bind(args[0], 0); slot != nil && len(args) == 1 {
			return windowExpr{eval: func() any { c.window.observed |= slot.source; return len(slot.series()) }}
		}
		return windowExpr{}
	case "abs", "float":
		v := c.compile(args[0])
		if len(args) != 1 || v.eval == nil {
			return windowExpr{}
		}
		if n.Name == "abs" && v.number != nil {
			return floatExpr(func() float64 {
				x := v.number()
				if x < 0 {
					return -x
				}
				return x
			}, v.live)
		}
		f := builtin.Builtins[builtin.Index[n.Name]].Fast
		if f == nil {
			return windowExpr{}
		}
		return windowExpr{eval: func() any { return f(v.eval()) }, live: v.live}
	case "min", "max", "mean", "sum", "all":
	default:
		return windowExpr{}
	}
	if c.pointer != nil {
		return windowExpr{}
	}
	if n.Name == "all" && len(args) != 2 {
		return windowExpr{}
	}
	var values func() []float64
	live := false
	if s, ok := args[0].(*ast.SliceNode); ok {
		lo, x := s.From.(*ast.IntegerNode)
		hi, y := s.To.(*ast.IntegerNode)
		if !x || !y || lo.Value < 0 || hi.Value <= lo.Value || hi.Value > 1<<20 {
			return windowExpr{}
		}
		// Funding samples are final at publication, including index zero.
		// Other series keep a changing forming row at that index.
		slot, name := c.bind(s.Node, hi.Value)
		if slot == nil || (lo.Value == 0 && name != "FundingRate") {
			return windowExpr{}
		}
		values = func() []float64 { c.window.observed |= slot.source; return slot.series()[lo.Value:hi.Value] }
		if n.Name != "all" && len(args) != 1 {
			return windowExpr{}
		}
	} else {
		items := args
		if arr, ok := args[0].(*ast.ArrayNode); ok {
			if len(args) > 1 && n.Name != "all" {
				return windowExpr{}
			}
			items = arr.Nodes
		} else if n.Name == "all" || n.Name == "sum" {
			return windowExpr{}
		}
		if len(items) == 0 || len(items) > 128 {
			return windowExpr{}
		}
		parts := make([]windowExpr, len(items))
		buf := make([]float64, len(items))
		for i, item := range items {
			v := c.compile(item)
			if v.eval == nil {
				return windowExpr{}
			}
			parts[i] = v
			live = live || v.live
		}
		if n.Name == "min" || n.Name == "max" {
			fn := builtin.Builtins[builtin.Index[n.Name]].Func
			args := make([]any, len(parts))
			return windowExpr{eval: func() any {
				for i, part := range parts {
					args[i] = part.eval()
				}
				v, err := fn(args...)
				if err != nil {
					panic(err)
				}
				return v
			}, live: live}
		}
		values = func() []float64 {
			for i, part := range parts {
				buf[i] = part.eval().(float64)
			}
			return buf
		}
	}
	if n.Name == "all" {
		predicate, ok := args[1].(*ast.PredicateNode)
		if !ok {
			return windowExpr{}
		}
		var element float64
		before := c.liveReads
		c.pointer = &element
		test := c.compile(predicate.Node)
		c.pointer = nil
		if test.eval == nil {
			return windowExpr{}
		}
		return windowExpr{eval: func() any {
			for _, element = range values() {
				if !test.eval().(bool) {
					return false
				}
			}
			return true
		}, live: live || c.liveReads != before}
	}
	if n.Name == "sum" || n.Name == "mean" {
		return floatExpr(func() float64 {
			a := values()
			var sum float64
			for _, x := range a {
				sum += x
			}
			if n.Name == "mean" {
				return sum / float64(len(a))
			}
			return sum
		}, live)
	}
	fn := builtin.Builtins[builtin.Index[n.Name]].Func
	return windowExpr{eval: func() any {
		v, err := fn(values())
		if err != nil {
			panic(err)
		}
		return v
	}, live: live}
}

// Keep float arithmetic unboxed through local variables and comparisons.
// Integer-only and dynamically typed expressions retain Expr semantics.
func floatExpr(f func() float64, live bool) windowExpr {
	return windowExpr{number: f, live: live, eval: func() any { return f() }}
}

func floatBinary(n *ast.BinaryNode, a, b windowExpr) windowExpr {
	x, y := a.number, b.number
	if v, ok := n.Left.(*ast.IntegerNode); ok {
		x = func() float64 { return float64(v.Value) }
	}
	if v, ok := n.Right.(*ast.IntegerNode); ok {
		y = func() float64 { return float64(v.Value) }
	}
	if x == nil || y == nil {
		return windowExpr{}
	}
	live := a.live || b.live
	switch n.Operator {
	case "+":
		return floatExpr(func() float64 { return x() + y() }, live)
	case "-":
		return floatExpr(func() float64 { return x() - y() }, live)
	case "*":
		return floatExpr(func() float64 { return x() * y() }, live)
	case "/":
		return floatExpr(func() float64 { return x() / y() }, live)
	case ">":
		return windowExpr{eval: func() any { return x() > y() }, live: live}
	case "<":
		return windowExpr{eval: func() any { return x() < y() }, live: live}
	case ">=":
		return windowExpr{eval: func() any { return x() >= y() }, live: live}
	case "<=":
		return windowExpr{eval: func() any { return x() <= y() }, live: live}
	case "==":
		return windowExpr{eval: func() any { return x() == y() }, live: live}
	case "!=":
		return windowExpr{eval: func() any { return x() != y() }, live: live}
	}
	return windowExpr{}
}

// Only validated pure entry expressions reach this path. Check direct
// market fields before computing derived series. Preserve order within
// each group and keep the original VM for any unsupported operation.
func (c *windowCompiler) conjunction(root ast.Node) windowExpr {
	var cheap, derived []windowExpr
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		if n, ok := node.(*ast.BinaryNode); ok && (n.Operator == "&&" || n.Operator == "and") {
			return visit(n.Left) && visit(n.Right)
		}
		v := c.compile(node)
		if v.eval == nil {
			return false
		}
		if v.cost == 0 && !v.live {
			cheap = append(cheap, v)
		} else {
			derived = append(derived, v)
		}
		return true
	}
	if !visit(root) {
		return windowExpr{}
	}
	all := append(cheap, derived...)
	out := all[0]
	for _, v := range all[1:] {
		if out.live || v.live {
			out, v = c.memo(out), c.memo(v)
		}
		out = c.logical(out, v, false)
	}
	return out
}

// Recognize a periodic time gate. Its result remains constant until
// the threshold or the next period, even if the period is not a candle.
func (c *windowCompiler) clockGuard(n *ast.BinaryNode) windowExpr {
	if n.Operator != "<" && n.Operator != ">=" {
		return windowExpr{}
	}
	mod, ok := n.Left.(*ast.BinaryNode)
	if !ok || mod.Operator != "%" {
		return windowExpr{}
	}
	id, a := mod.Left.(*ast.IdentifierNode)
	period, b := mod.Right.(*ast.IntegerNode)
	bound, d := n.Right.(*ast.IntegerNode)
	if !a || !b || !d || id.Value != "NowTime" || bound.Value <= 0 || period.Value <= bound.Value {
		return windowExpr{}
	}
	w := c.window
	w.clock = true
	c.liveReads++
	return windowExpr{live: true, eval: func() any {
		phase := w.now % int64(period.Value)
		before := phase < int64(bound.Value)
		next := w.now - phase + int64(period.Value)
		if before {
			next = w.now - phase + int64(bound.Value)
		}
		if next <= w.now {
			w.observed |= liveMinute
		} else if w.timer == 0 || next < w.timer {
			w.timer = next
		}
		return before == (n.Operator == "<")
	}}
}
