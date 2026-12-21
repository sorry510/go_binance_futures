package backtest

import (
	"strings"

	"github.com/expr-lang/expr/ast"
	rt "github.com/expr-lang/expr/vm/runtime"
)

// A bound series keeps its length for the current window. Dynamic reads
// retain the whole series, including the forming sample when accessible.
func (c *windowCompiler) access(node ast.Node, required int, current, dynamic bool) (*seriesBinding, bool) {
	s, name := c.bind(node, required)
	if s == nil {
		return nil, false
	}
	if dynamic {
		s.full = true
		c.dynamic++
	}
	if name == "FundingRate" {
		return s, false
	}
	candle := strings.HasPrefix(name, "kline_")
	if !candle {
		c.cost = 1
	}
	if !current {
		return s, false
	}
	c.liveReads++
	s.current = true
	if candle {
		field := node.(*ast.MemberNode).Property.(*ast.StringNode).Value
		switch field {
		case "Open", "Close":
		case "High", "Low", "Amount", "Qps", "TakerBuyAmount", "TakerBuyRatio":
			c.window.forming = true
			c.window.aggregate |= s.source
		default:
			return nil, false
		}
	}
	return s, true
}

func (c *windowCompiler) indexed(n *ast.MemberNode) windowExpr {
	if n.Optional || n.Method {
		return windowExpr{}
	}
	w := c.window
	if i, ok := n.Property.(*ast.IntegerNode); ok && i.Value >= 0 && i.Value <= 1<<20 {
		slot, live := c.access(n.Node, i.Value+1, i.Value == 0, false)
		if slot == nil {
			return windowExpr{}
		}
		if t := c.ticks; t != nil && live {
			field := n.Node.(*ast.MemberNode)
			input := tickPrice | tickRange
			if strings.HasPrefix(field.Node.(*ast.IdentifierNode).Value, "kline_") {
				switch field.Property.(*ast.StringNode).Value {
				case "Close":
					input = tickPrice
				case "Open", "High", "Low":
					input = tickRange
				default:
					input = tickVolume
				}
			}
			if input == tickPrice|tickRange {
				name := field.Node.(*ast.IdentifierNode).Value
				for _, task := range w.currentTasks {
					if task.item.Name == name {
						if !indicatorChanged(task.group, false, true) {
							input = tickPrice
						} else if !indicatorChanged(task.group, true, false) {
							input = tickRange
						}
						break
					}
				}
			}
			c.trackedReads++
			return floatExpr(func() float64 {
				t.inputs |= input
				return slot.values[0]
			}, true)
		}
		return floatExpr(func() float64 {
			if live {
				w.observed |= liveMinute
			}
			w.observed |= slot.source
			return slot.series()[i.Value]
		}, live)
	}
	slot, current := c.access(n.Node, 0, true, true)
	if slot == nil {
		return windowExpr{}
	}
	index := c.compile(n.Property)
	if index.eval == nil {
		return windowExpr{}
	}
	return floatExpr(func() float64 {
		i := rt.ToInt(index.eval())
		values := slot.series()
		if i < 0 {
			i += len(values)
		}
		if current && i == 0 {
			w.observed |= liveMinute
		}
		w.observed |= slot.source
		// A failed bound check is retried by the original Expr program.
		return values[i]
	}, current || index.live)
}

func (c *windowCompiler) slice(s *ast.SliceNode) (func() []float64, bool) {
	lo, a := s.From.(*ast.IntegerNode)
	hi, b := s.To.(*ast.IntegerNode)
	w := c.window
	if a && b && lo.Value >= 0 && hi.Value > lo.Value && hi.Value <= 1<<20 {
		slot, live := c.access(s.Node, hi.Value, lo.Value == 0, false)
		if slot == nil {
			return nil, false
		}
		return func() []float64 {
			w.observed |= slot.source
			if live {
				w.observed |= liveMinute
			}
			return slot.series()[lo.Value:hi.Value]
		}, live
	}
	slot, current := c.access(s.Node, 0, !a || lo.Value <= 0, true)
	if slot == nil {
		return nil, false
	}
	var x, y windowExpr
	if s.From != nil {
		x = c.compile(s.From)
		if x.eval == nil {
			return nil, false
		}
	}
	if s.To != nil {
		y = c.compile(s.To)
		if y.eval == nil {
			return nil, false
		}
	}
	return func() []float64 {
		v := slot.series()
		start, end := 0, len(v)
		if x.eval != nil {
			start = rt.ToInt(x.eval())
		}
		if y.eval != nil {
			end = rt.ToInt(y.eval())
		}
		w.observed |= slot.source
		if current && start <= 0 {
			w.observed |= liveMinute
		}
		if 0 <= start && start <= end && end <= len(v) {
			return v[start:end]
		}
		return rt.Slice(v, start, end).([]float64)
	}, current || x.live || y.live
}

// A failed price comparison remains false until the close crosses the
// threshold or one of the threshold inputs expires. Intersect all such
// ranges across rules. Recheck equality and non-finite inputs normally.
type priceWatch struct {
	lower, upper float64
	below, above bool
}

func (p *priceWatch) changed(close float64) bool {
	return (p.below && !(close > p.lower)) || (p.above && !(close < p.upper))
}

func isMinutePrice(n ast.Node) bool {
	if id, ok := n.(*ast.IdentifierNode); ok {
		return id.Value == "NowPrice"
	}
	m, ok := n.(*ast.MemberNode)
	if !ok {
		return false
	}
	idx, ok := m.Property.(*ast.IntegerNode)
	if !ok || idx.Value != 0 {
		return false
	}
	col, ok := m.Node.(*ast.MemberNode)
	if !ok {
		return false
	}
	id, a := col.Node.(*ast.IdentifierNode)
	field, b := col.Property.(*ast.StringNode)
	return a && b && strings.HasPrefix(id.Value, "kline_") && field.Value == "Close"
}

func (c *windowCompiler) priceComparison(op string, price, limit windowExpr) windowExpr {
	w := c.window
	cmp := scalarOps[op]
	return windowExpr{live: true, priceTest: true, eval: func() any {
		parent := w.observed
		spot := price.number()
		w.observed = parent
		var threshold float64
		if limit.number != nil {
			threshold = limit.number()
		} else {
			bound := limit.eval()
			var ok bool
			threshold, ok = bound.(float64)
			if !ok {
				w.observed |= liveMinute
				return cmp(spot, bound)
			}
		}
		watch := &w.priceWatch
		if op == ">" && spot < threshold {
			if !watch.above || threshold < watch.upper {
				watch.above, watch.upper = true, threshold
			}
			return false
		}
		if op == "<" && spot > threshold {
			if !watch.below || threshold > watch.lower {
				watch.below, watch.lower = true, threshold
			}
			return false
		}
		w.observed |= liveMinute
		return (op == ">" && spot > threshold) || (op == "<" && spot < threshold)
	}}
}

func (c *windowCompiler) seriesValues(node ast.Node) (func() []float64, bool) {
	if n, ok := node.(*ast.BuiltinNode); ok {
		return c.transform(n)
	}
	if id, ok := node.(*ast.IdentifierNode); ok {
		local := c.locals[id.Value]
		if local.series != nil && local.live {
			c.liveReads++
		}
		return local.series, local.live
	}
	if s, ok := node.(*ast.SliceNode); ok {
		return c.slice(s)
	}
	if _, ok := node.(*ast.MemberNode); !ok {
		return nil, false
	}
	slot, live := c.access(node, 0, true, false)
	if slot == nil {
		return nil, false
	}
	slot.full = true
	return func() []float64 {
		c.window.observed |= slot.source
		if live {
			c.window.observed |= liveMinute
		}
		return slot.series()
	}, live
}

// Each transform owns its scratch space. Evaluate the full input before
// its consumer, so short-circuiting never hides an invalid mapped read.
func (c *windowCompiler) transform(n *ast.BuiltinNode) (func() []float64, bool) {
	if c.pointer != nil || (n.Name != "map" && n.Name != "filter") || len(n.Arguments) != 2 {
		return nil, false
	}
	predicate, ok := n.Arguments[1].(*ast.PredicateNode)
	if !ok {
		return nil, false
	}
	input, live := c.seriesValues(n.Arguments[0])
	if input == nil {
		return nil, false
	}
	before := c.liveReads
	var buf []float64
	if !c.window.closing {
		c.window.resets = append(c.window.resets, func() { buf = nil })
	}
	if n.Name == "filter" {
		match := c.collectionMatcher(predicate.Node)
		if match == nil {
			return nil, false
		}
		return func() []float64 {
			values := input()
			buf = buf[:0]
			for i, x := range values {
				if match(x, i == 0) {
					buf = append(buf, x)
				}
			}
			return buf
		}, live || c.liveReads != before
	}
	var element float64
	c.pointer = &element
	mapper := c.compile(predicate.Node)
	c.pointer = nil
	if mapper.number == nil {
		return nil, false
	}
	return func() []float64 {
		values := input()
		buf = resizeReplay(buf, len(values))
		for i, x := range values {
			element = x
			buf[i] = mapper.number()
		}
		return buf
	}, live || c.liveReads != before
}
