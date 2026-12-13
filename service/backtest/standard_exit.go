package backtest

import (
	"math"

	markettypes "go_binance_futures/types"

	"github.com/expr-lang/expr/ast"
)

// Each bound describes an open interval around zero where a rule cannot
// pass. Unknown expressions contribute no restriction. Only direct constant
// comparisons qualify, so dynamic thresholds still run through Expr.
type roiBounds struct{ loss, profit float64 }

func exitBounds(node ast.Node, locals map[string]roiBounds) roiBounds {
	switch n := node.(type) {
	case *ast.VariableDeclaratorNode:
		locals[n.Name] = exitBounds(n.Value, locals)
		v := exitBounds(n.Expr, locals)
		delete(locals, n.Name)
		return v
	case *ast.IdentifierNode:
		return locals[n.Value]
	case *ast.BinaryNode:
		switch n.Operator {
		case "and", "&&", "or", "||":
			a, b := exitBounds(n.Left, locals), exitBounds(n.Right, locals)
			if n.Operator == "and" || n.Operator == "&&" {
				return roiBounds{max(a.loss, b.loss), max(a.profit, b.profit)}
			}
			return roiBounds{min(a.loss, b.loss), min(a.profit, b.profit)}
		}
		id, ok := n.Left.(*ast.IdentifierNode)
		if !ok || id.Value != "ROI" {
			return roiBounds{}
		}
		literal, sign := n.Right, 1.0
		if u, ok := literal.(*ast.UnaryNode); ok && u.Operator == "-" {
			literal, sign = u.Node, -1
		}
		var limit float64
		switch v := literal.(type) {
		case *ast.IntegerNode:
			limit = sign * float64(v.Value)
		case *ast.FloatNode:
			limit = sign * v.Value
		default:
			return roiBounds{}
		}
		if (n.Operator == ">=" || n.Operator == ">") && limit > 0 {
			return roiBounds{math.Inf(1), limit}
		}
		if (n.Operator == "<=" || n.Operator == "<") && limit < 0 {
			return roiBounds{-limit, math.Inf(1)}
		}
	}
	return roiBounds{}
}

func (b *historicalEnvironment) skipExit(p *Position, price float64, asOf int64, config RunConfig) bool {
	roi := grossROI(p, price, config.Leverage)
	if closeGateReason(roi, config) == "" {
		return b.entry != nil || b.canSkipIndicators(asOf)
	}
	if b.entry == nil || b.exit == nil {
		return false
	}
	rules := b.exit.sidePrograms(p.Side)
	if len(rules) == 0 {
		return false
	}
	for _, rule := range rules {
		if !rule.checked || rule.disabled || !(roi > -rule.gate.loss && roi < rule.gate.profit) {
			return false
		}
	}
	return true
}

func (w *entryWindow) sidePrograms(side string) []*windowProgram {
	if side == "SHORT" {
		return w.exits[1]
	}
	return w.exits[0]
}

// A rule with no series bindings reads only scalar position, clock and
// price fields. Keep normal indicator seeding in advanceClosedGate.
func (w *entryWindow) scalarReady(side string) bool {
	rules := w.sidePrograms(side)
	for _, rule := range rules {
		if !rule.checked || rule.disabled {
			return false
		}
	}
	return len(rules) > 0
}

func (w *entryWindow) scalarExit(pos *Position, m Bar, leverage int) map[string]any {
	env := w.scalarEnv
	if w.position != pos || w.env == nil {
		w.position = pos
		w.epoch++
		w.generation++
		env["Position"] = markettypes.FuturesPositionCode{EntryPrice: pos.EntryPrice, Leverage: int64(leverage)}
		env["OpenStrategyHash"] = pos.OpenStrategyHash
	}
	w.env = env
	w.minute++
	w.now, w.timer = m.CloseTime, 0
	if w.price {
		env["NowPrice"] = m.Close
	}
	if w.clock {
		env["NowTime"] = m.CloseTime
	}
	env["ROI"] = grossROI(pos, m.Close, leverage)
	return env
}
