package backtest

import (
	markettypes "go_binance_futures/types"
	"go_binance_futures/utils"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/builtin"
	rt "github.com/expr-lang/expr/vm/runtime"
)

// Only pure scalar operations with validated inputs are eligible. The
// language's own numeric helpers preserve mixed int/float comparisons.
type windowExpr struct {
	eval      func() any
	live      bool
	number    func() float64
	series    func() []float64
	cost      int
	guards    []windowExpr
	priceTest bool
}

type windowCompiler struct {
	window       *entryWindow
	locals       map[string]windowExpr
	pointer      *float64
	liveReads    int
	ticks        *adaptiveTicks
	trackedReads int
	dynamic      int
	ordered      bool
	cost         int
}

const liveMinute uint64 = 1 << 63

// Save dependencies with the value. Another branch may read a cached
// variable without visiting the original fields again.
func (c *windowCompiler) cached(e windowExpr, version *uint64) windowExpr {
	w := c.window
	if e.series != nil {
		read := cachedValue(w, version, e.series)
		return windowExpr{series: read, live: e.live, eval: func() any { return read() }}
	}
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
	if _, series := any(value).([]float64); series && !w.closing {
		w.resets = append(w.resets, func() { var zero T; value = zero })
	}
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
		if c.ordered || right != stop {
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
		if n.Value == "SystemStartTime" && c.locals[n.Value].eval == nil {
			if _, shadow := c.window.names[n.Value]; !shadow {
				return windowExpr{eval: func() any { return c.window.env["SystemStartTime"].(int64) }}
			}
		}
		if c.window.closing {
			switch n.Value {
			case "ROI":
				c.liveReads++
				if t := c.ticks; t != nil {
					c.trackedReads++
					return floatExpr(func() float64 {
						t.inputs |= tickPrice
						return t.window.env["ROI"].(float64)
					}, true)
				}
				return floatExpr(func() float64 { return c.window.env["ROI"].(float64) }, true)
			case "OpenStrategyHash":
				return windowExpr{eval: func() any { return c.window.position.OpenStrategyHash }}
			}
		}
		if n.Value == "NowPrice" {
			c.window.price = true
			c.liveReads++
			if t := c.ticks; t != nil {
				c.trackedReads++
				return floatExpr(func() float64 {
					t.inputs |= tickPrice
					return t.window.env["NowPrice"].(float64)
				}, true)
			}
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
			c.trackedReads++ // The initializer accounts for its own dependencies.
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
		before := c.dynamic
		v := c.compile(n.Value)
		if v.eval == nil {
			break
		}
		local := c.local(v)
		local.cost = v.cost
		local.guards = v.guards
		c.locals[n.Name] = local
		check := c.dynamic != before
		body := c.compile(n.Expr)
		delete(c.locals, n.Name)
		if check && body.eval != nil {
			// Expr evaluates let bindings even when their uses short-circuit.
			return windowExpr{eval: func() any { local.eval(); return body.eval() }, live: local.live || body.live}
		}
		return body
	case *ast.MemberNode:
		if id, ok := n.Node.(*ast.IdentifierNode); ok && c.window.closing && id.Value == "Position" && !n.Optional && !n.Method {
			if f, ok := n.Property.(*ast.StringNode); ok {
				switch f.Value {
				case "EntryPrice":
					return floatExpr(func() float64 { return c.window.position.EntryPrice }, false)
				case "Leverage":
					return windowExpr{eval: func() any { return c.window.env["Position"].(markettypes.FuturesPositionCode).Leverage }}
				}
			}
		}
		return c.indexed(n)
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
		if c.ticks != nil && c.pointer == nil && tickLogical(n) {
			return c.tickProgram(n)
		}
		if n.Operator == "in" {
			left := c.compile(n.Left)
			right, live := c.seriesValues(n.Right)
			if left.eval == nil || right == nil {
				return windowExpr{}
			}
			return windowExpr{live: left.live || live, eval: func() any {
				needle := left.eval()
				for _, v := range right() {
					if rt.Equal(v, needle) {
						return true
					}
				}
				return false
			}}
		}
		if timed := c.clockGuard(n); timed.eval != nil {
			return timed
		}
		if !c.ordered && !c.window.closing && c.pointer == nil && (n.Operator == "&&" || n.Operator == "and") {
			return c.conjunction(n)
		}
		a, b := c.compile(n.Left), c.compile(n.Right)
		if a.eval == nil || b.eval == nil {
			break
		}
		if n.Operator == "**" || n.Operator == "^" {
			return floatExpr(func() float64 { return rt.Exponent(a.eval(), b.eval()) }, a.live || b.live)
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
		if c.ticks != nil && c.pointer == nil && n.Operator == "-" && a.number != nil && b.number != nil && sameTickScalar(n.Left, n.Right) {
			return c.tickDifference(a)
		}
		// Reverse literal comparisons only. Evaluating a general right
		// operand first could change the order of runtime errors.
		if c.ticks != nil && c.pointer == nil && b.number != nil && b.live {
			switch n.Left.(type) {
			case *ast.IntegerNode, *ast.FloatNode:
				if op := reverseTickComparison[n.Operator]; op != "" {
					reversed := &ast.BinaryNode{Left: n.Right, Right: n.Left, Operator: op}
					if cmp := c.tickComparison(reversed, b, a); cmp.eval != nil {
						return cmp
					}
				}
			}
		}
		if c.ticks != nil && c.pointer == nil && !b.live && a.number != nil {
			if cmp := c.tickComparison(n, a, b); cmp.eval != nil {
				return cmp
			}
		}
		if !c.window.closing && !c.ordered && c.pointer == nil && !b.live && (n.Operator == ">" || n.Operator == "<") && isMinutePrice(n.Left) {
			return c.priceComparison(n.Operator, a, b)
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
	case *ast.CallNode:
		id, ok := n.Callee.(*ast.IdentifierNode)
		if !ok || len(n.Arguments) != 1 || c.pointer != nil || c.locals[id.Value].eval != nil {
			break
		}
		if _, shadowed := c.window.names[id.Value]; shadowed {
			break
		}
		var f func([]float64) bool
		switch id.Value {
		case "IsAsc":
			f = utils.IsAsc
		case "IsDesc":
			f = utils.IsDesc
		default:
			return windowExpr{}
		}
		values, live := c.seriesValues(n.Arguments[0])
		if values == nil {
			break
		}
		return windowExpr{live: live, eval: func() any { return f(values()) }}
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
	case "map", "filter":
		values, live := c.transform(n)
		if values == nil {
			return windowExpr{}
		}
		return windowExpr{series: values, live: live, eval: func() any { return values() }}
	case "first", "last":
		values, live := c.seriesValues(args[0])
		if values == nil || len(args) != 1 {
			return windowExpr{}
		}
		return windowExpr{live: live, eval: func() any {
			row := values()
			if len(row) == 0 {
				return nil
			}
			if n.Name == "first" {
				return row[0]
			}
			return row[len(row)-1]
		}}
	case "len":
		if _, member := args[0].(*ast.MemberNode); !member && len(args) == 1 {
			values, live := c.seriesValues(args[0])
			if values == nil {
				return windowExpr{}
			}
			return windowExpr{live: live, eval: func() any { return len(values()) }}
		}
		if slot, _ := c.bind(args[0], 0); slot != nil && len(args) == 1 {
			slot.full = true
			return windowExpr{eval: func() any { c.window.observed |= slot.source; return len(slot.series()) }}
		}
		return windowExpr{}
	case "abs", "float", "int", "ceil", "floor", "round":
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
	case "min", "max", "mean", "sum", "median", "all", "any", "none", "one", "count":
	default:
		return windowExpr{}
	}
	if c.pointer != nil {
		return windowExpr{}
	}
	pred := n.Name == "all" || n.Name == "any" || n.Name == "none" || n.Name == "one" || n.Name == "count"
	if pred && len(args) != 2 {
		return windowExpr{}
	}
	var values func() []float64
	live := false
	if len(args) == 1 || pred {
		values, live = c.seriesValues(args[0])
	}
	if values == nil {
		items := args
		if arr, ok := args[0].(*ast.ArrayNode); ok {
			if len(args) > 1 && !pred {
				return windowExpr{}
			}
			items = arr.Nodes
		} else if pred || n.Name == "sum" {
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
	if pred {
		predicate, ok := args[1].(*ast.PredicateNode)
		if !ok {
			return windowExpr{}
		}
		before := c.liveReads
		match := c.collectionMatcher(predicate.Node)
		if match == nil {
			return windowExpr{}
		}
		return windowExpr{eval: func() any {
			hits := 0
			for i, element := range values() {
				if !match(element, i == 0) {
					if n.Name == "all" {
						return false
					}
					continue
				}
				hits++
				switch n.Name {
				case "any":
					return true
				case "none":
					return false
				case "one":
					if hits > 1 {
						return false
					}
				}
			}
			switch n.Name {
			case "count":
				return hits
			case "one":
				return hits == 1
			default:
				return n.Name != "any"
			}
		}, live: live || c.liveReads != before}
	}
	if n.Name == "sum" || n.Name == "mean" {
		return floatExpr(func() float64 {
			a := values()
			var sum float64
			for _, x := range a {
				sum += x
			}
			if n.Name == "mean" && len(a) > 0 {
				return sum / float64(len(a))
			}
			return sum
		}, live)
	}
	if n.Name == "min" || n.Name == "max" {
		high := n.Name == "max"
		return floatExpr(func() float64 {
			row := values()
			best := row[0]
			for _, v := range row[1:] {
				if (high && v > best) || (!high && v < best) {
					best = v
				}
			}
			return best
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
// market fields before computing derived series. Keep live guards
// ahead of the expensive terms they protect.
func (c *windowCompiler) conjunction(root ast.Node) windowExpr {
	var cheap, prices, derived []windowExpr
	split := -1
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		if n, ok := node.(*ast.BinaryNode); ok && (n.Operator == "&&" || n.Operator == "and") {
			return visit(n.Left) && visit(n.Right)
		}
		v := c.compile(node)
		if v.eval == nil {
			return false
		}
		if v.live && split < 0 {
			split = len(derived)
		}
		if len(v.guards) > 0 {
			for _, part := range v.guards {
				if part.cost == 0 {
					cheap = append(cheap, part)
				} else {
					derived = append(derived, part)
				}
			}
		} else if v.priceTest {
			prices = append(prices, v)
		} else if !v.live && v.cost == 0 {
			cheap = append(cheap, v)
		} else {
			derived = append(derived, v)
		}
		return true
	}
	if !visit(root) {
		return windowExpr{}
	}
	// Keep stable rejections ahead of price tests, and price tests
	// ahead of live indicator work.
	if len(prices) > 0 {
		derived = append(derived[:split:split], append(prices, derived[split:]...)...)
	}
	terms := append(cheap, derived...)
	// Expose pure let-bound conjunctions to their parent. This allows
	// inexpensive price checks across different variables to run before
	// either variable requests an indicator. Keep live guards in place.
	var guards []windowExpr
	if len(terms) <= 64 {
		guards = append([]windowExpr(nil), terms...)
	}
	var out windowExpr
	for len(terms) > 0 {
		end := 1
		for end < len(terms) && !terms[0].live && !terms[end].live {
			end++
		}
		v := c.predicateGroup(terms[:end])
		if out.eval == nil {
			out = v
		} else {
			out = c.logical(c.memo(out), c.memo(v), false)
		}
		terms = terms[end:]
	}
	if !out.live {
		out.guards = guards
	}
	return out
}

// A failed predicate alone proves the conjunction false. Try that
// predicate first on the next evaluation, retaining only its dependencies.
// The ordering belongs to this compiled rule and this replay only.
func (c *windowCompiler) predicateGroup(terms []windowExpr) windowExpr {
	if len(terms) == 1 {
		return terms[0]
	}
	w := c.window
	var original []windowExpr
	w.resets = append(w.resets, func() {
		if original != nil {
			copy(terms, original)
		}
	})
	return windowExpr{eval: func() any {
		parent := w.observed
		var passed uint64
		for i, term := range terms {
			w.observed = parent
			if !term.eval().(bool) {
				if i > 0 {
					if original == nil {
						original = append([]windowExpr(nil), terms...)
					}
					terms[0], terms[i] = term, terms[0]
				}
				return false
			}
			passed |= w.observed
		}
		w.observed = passed
		return true
	}}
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

// Evaluate a numeric comparison bound once per non-empty collection.
// More complex predicates retain the normal per-element evaluation.
func (c *windowCompiler) collectionMatcher(node ast.Node) func(float64, bool) bool {
	var element float64
	c.pointer = &element
	defer func() { c.pointer = nil }()
	if n, ok := node.(*ast.BinaryNode); ok {
		ptr, left := n.Left.(*ast.PointerNode)
		other := n.Right
		if !left {
			ptr, _ = n.Right.(*ast.PointerNode)
			other = n.Left
		}
		if ptr != nil && ptr.Name == "" && scalarBound(other) {
			if compare := numericComparisons[n.Operator]; compare != nil {
				read := c.compile(other).number
				if v, ok := other.(*ast.IntegerNode); ok {
					read = func() float64 { return float64(v.Value) }
				}
				if read != nil {
					var bound float64
					return func(value float64, first bool) bool {
						if first {
							bound = read()
						}
						if left {
							return compare(value, bound)
						}
						return compare(bound, value)
					}
				}
			}
		}
	}
	test := c.compile(node)
	if test.eval == nil {
		return nil
	}
	return func(value float64, _ bool) bool { element = value; return test.eval().(bool) }
}

func scalarBound(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.IntegerNode, *ast.FloatNode, *ast.IdentifierNode:
		return true
	case *ast.MemberNode:
		return scalarBound(n.Node) && scalarBound(n.Property)
	case *ast.StringNode:
		return true
	case *ast.BinaryNode:
		return scalarBound(n.Left) && scalarBound(n.Right)
	}
	return false
}

var numericComparisons = map[string]func(float64, float64) bool{
	"<":  func(a, b float64) bool { return a < b },
	">":  func(a, b float64) bool { return a > b },
	"<=": func(a, b float64) bool { return a <= b },
	">=": func(a, b float64) bool { return a >= b },
	"==": func(a, b float64) bool { return a == b },
	"!=": func(a, b float64) bool { return a != b },
}
