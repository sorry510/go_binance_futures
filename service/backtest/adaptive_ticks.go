package backtest

import (
	"context"
	"math"
	"math/bits"
	"strings"

	"go_binance_futures/feature/strategy/line"
	"go_binance_futures/service/historicalmarket"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/vm"
)

type adaptiveFrame struct {
	intrabarPrefix
	seconds float64
}

// Track only live inputs actually reached along the short-circuit path.
// Unrecognized or indirect reads disable negative decision reuse.
type tickInputs uint8

const (
	tickPrice tickInputs = 1 << iota
	tickRange
	tickVolume
	tickQPS
)

// The intrabar window is independent of both minute-close windows.
type adaptiveTicks struct {
	currentPrice, currentROI      float64
	window                        *entryWindow
	frames                        []adaptiveFrame
	active, repeat                bool
	inputs                        tickInputs
	last                          Bar
	price, roi, qps               priceWatch
	qpsFrame                      int
	unbounded, rejected, boundary bool
}

func (t *adaptiveTicks) init(b *historicalEnvironment, rules []Rule) {
	t.window = compileRuleWindow(b, rules, true, t)
}

func (t *adaptiveTicks) bind(env map[string]any, pos *Position) {
	t.rejected, t.active, t.repeat = false, false, false
	if w := t.window; w != nil {
		w.env = nil
		if env != nil && w.bindFields(env) {
			w.position = pos
			w.epoch++
			w.generation++
			w.env = env
		}
	}
}

// A forming EMA/RSI/ADX only changes at index zero inside its interval.
// Bind once from a real observation, never from the future minute close.
// Reconstruct each later observation against the immutable minute prefix:
// replay may visit the second close before an earlier trade in that second.
func (t *adaptiveTicks) bindPartial(b *historicalEnvironment, env map[string]any, pos *Position) {
	w := t.window
	if w == nil || w.funding || w.ticker || !b.intrabarReady {
		return
	}
	w.prices = w.prices[:0]
	t.frames = t.frames[:0]
	for i, key := range w.keys {
		bar := b.intrabarOverlays[key]
		prefix, ok := b.intrabarPrefixes[bar.Interval]
		if !ok || prefix.windowStart != bar.OpenTime || bar.OpenTime <= 0 {
			return
		}
		price, ok := env["kline_"+bar.Interval].(line.KLinePrice)
		if !ok || len(price.Close) == 0 {
			return
		}
		w.starts[i] = bar.OpenTime
		w.prices = append(w.prices, price)
		t.frames = append(t.frames, adaptiveFrame{prefix, b.cachedKlineQPSDurationSeconds(bar)})
	}
	if !w.bindUpdates(b, env) {
		return
	}
	t.bind(env, pos)
	t.active = w.env != nil
}

func (t *adaptiveTicks) needsBuild(b *historicalEnvironment, bar *Bar) bool {
	return !t.active || bar.OpenTime != b.intrabarMinuteOpen || bar.Open <= 0 || bar.Close <= 0 || bar.High < bar.Low
}

func (t *adaptiveTicks) partial(b *historicalEnvironment, bar Bar, pos *Position, cash float64, cfg RunConfig, rules []Rule, compiled map[int]*vm.Program, roi float64) (Rule, bool, int, error) {
	w := t.window
	if t.needsBuild(b, &bar) {
		t.active = false
		env, condition, err := b.BuildIntrabar(bar.CloseTime, bar, pos, cash, cfg)
		if err != nil {
			return Rule{}, false, 0, err
		}
		t.bindPartial(b, env, pos)
		if !t.active {
			r, ok, err := evaluateRules(rules, pos.Side, env, compiled, true)
			return r, ok, condition, err
		}
	} else {
		if t.unchanged(bar.Close, roi) || t.sameInputs(&bar, roi) {
			return Rule{}, false, 0, nil
		}
		for i := range t.frames {
			f := &t.frames[i]
			m := bar
			if f.hasBars {
				m = f.bar
				mergeReplayMinute(&m, &bar, bar.CloseTime)
			}
			setReplayPrice(w.prices[i], 0, m, f.seconds)
		}
		// The partial kernels admitted by compileRuleWindow (EMA, RSI,
		// ADX and ATR) have no time or volume input. Compare against the
		// last evaluated observation, not a skipped intermediate trade.
		priceChanged := bar.Close != t.last.Close
		rangeChanged := bar.High != t.last.High || bar.Low != t.last.Low
		if priceChanged || rangeChanged {
			for i, update := range w.updates {
				if indicatorChanged(w.currentTasks[i].group, priceChanged, rangeChanged) {
					update()
				}
			}
		}
	}
	t.last = bar
	w.now, w.timer = bar.CloseTime, 0
	if w.clock {
		w.env["NowTime"] = bar.CloseTime
	}
	if w.price {
		w.env["NowPrice"] = bar.Close
	}
	r, ok, err := t.evaluate(rules, pos.Side, w.env, compiled, false, bar.Close, roi)
	return r, ok, 0, err
}

func (t *adaptiveTicks) sameInputs(m *Bar, roi float64) bool {
	if !t.repeat || (m.Close != t.last.Close && (t.inputs&tickPrice != 0 || t.price.changed(m.Close) || t.roi.changed(roi))) {
		return false
	}
	if t.inputs&tickRange != 0 && (m.Open != t.last.Open || m.High != t.last.High || m.Low != t.last.Low) {
		return false
	}
	if t.inputs&tickQPS != 0 {
		// Preserve the exact addition and division in setReplayPrice,
		// even when visiting an earlier trade after the second close.
		f := &t.frames[t.qpsFrame]
		volume := m.QuoteVolume
		if f.hasBars {
			volume = f.bar.QuoteVolume + volume
		}
		if !(f.seconds > 0) || t.qps.changed(volume/f.seconds) {
			return false
		}
	}
	return t.inputs&tickVolume == 0 || (m.QuoteVolume == t.last.QuoteVolume && m.TakerBuyQuoteVolume == t.last.TakerBuyQuoteVolume)
}

// Record the open interval on which a comparison has exactly the same
// truth value. Equality and non-finite boundaries always force evaluation.
// No conversion between ROI and price is needed, avoiding rounding drift.
func (c *windowCompiler) tickComparison(n *ast.BinaryNode, a, b windowExpr) windowExpr {
	compare := numericComparisons[n.Operator]
	if compare == nil {
		return windowExpr{}
	}
	t := c.ticks
	var watch *priceWatch
	frame := -1
	if id, ok := n.Left.(*ast.IdentifierNode); ok && id.Value == "ROI" {
		watch = &t.roi
	} else if isMinutePrice(n.Left) {
		watch = &t.price
	} else {
		m, ok := n.Left.(*ast.MemberNode)
		if !ok {
			return windowExpr{}
		}
		index, literal := m.Property.(*ast.IntegerNode)
		field, member := m.Node.(*ast.MemberNode)
		if !literal || index.Value != 0 || !member {
			return windowExpr{}
		}
		id, named := field.Node.(*ast.IdentifierNode)
		prop, key := field.Property.(*ast.StringNode)
		if !named || !key || prop.Value != "Qps" || !strings.HasPrefix(id.Value, "kline_") {
			return windowExpr{}
		}
		frame = bits.TrailingZeros64(c.window.sources[id.Value])
		watch = &t.qps
	}
	if frame < 0 {
		limit, literal := tickLimit(n.Right)
		if literal {
			op := tickInstruction{limit: limit, compare: compare, roi: watch == &t.roi}
			return windowExpr{live: true, eval: func() any { return op.run(t) }}
		}
	}
	return windowExpr{live: true, eval: func() any {
		// Only the comparison outcome, not the exact left value, is needed.
		parent := t.inputs
		x := a.number()
		t.inputs = parent
		if frame >= 0 {
			// Multiple intervals can have different prefixes and durations.
			// Keep an exact-volume dependency for any additional interval.
			if frame >= len(t.frames) || !t.active || (parent&tickQPS != 0 && t.qpsFrame != frame) {
				t.inputs |= tickVolume
			} else {
				t.inputs |= tickQPS
				t.qpsFrame = frame
			}
		}
		var y float64
		if b.number != nil {
			y = b.number()
		} else {
			switch v := b.eval().(type) {
			case int:
				y = float64(v)
			case float64:
				y = v
			default:
				t.boundary = true
				return scalarOps[n.Operator](x, v)
			}
		}
		t.observe(watch, x, y)
		return compare(x, y)
	}}
}

func (t *adaptiveTicks) unchanged(price, roi float64) bool {
	return t.rejected && !t.price.changed(price) && !t.roi.changed(roi)
}

func (t *adaptiveTicks) evaluate(rules []Rule, side string, env map[string]any, compiled map[int]*vm.Program, forming bool, price, roi float64) (Rule, bool, error) {
	if t.unchanged(price, roi) {
		return Rule{}, false, nil
	}
	if forming {
		updateFormingCloseEnvironment(env, price)
	}
	env["ROI"] = roi
	w := t.window
	if w == nil || w.env == nil {
		return evaluateRules(rules, side, env, compiled, true)
	}
	t.currentPrice, t.currentROI = price, roi
	t.price, t.roi, t.qps = priceWatch{}, priceWatch{}, priceWatch{}
	t.boundary = false
	t.inputs = 0
	w.minute++
	w.readLive = false
	rule, ok, err := evaluateWindowRules(rules, side, env, compiled, true, w, nil)
	// Only an unchanged short-circuit path can be reused. Trade validation,
	// funding, evidence, and the outer ROI gate still run on each observation.
	t.repeat = !ok && err == nil && !t.unbounded && !t.boundary && !w.readLive
	t.rejected = t.repeat && t.inputs == 0
	return rule, ok, err
}

// A constant-price batch can also reuse a negative branch that read the
// exact price, or a range that was already complete before this second.
// Volume and time dependencies always use chronological evaluation.
func (t *adaptiveTicks) rejectsBatch(p *Position, low, high float64, cfg RunConfig, prior *Bar) bool {
	if t.rejected {
		return t.rejectsSecond(p, low, high, cfg)
	}
	if !t.active || !t.repeat || t.inputs&(tickVolume|tickQPS) != 0 || low != high || low != t.last.Close || !(low > 0) || math.IsInf(low, 0) {
		return false
	}
	if t.inputs&tickRange != 0 {
		if prior.OpenTime == 0 || prior.Open != t.last.Open || math.Max(prior.High, high) != t.last.High || math.Min(prior.Low, low) != t.last.Low {
			return false
		}
	}
	return closeGateReason(grossROI(p, low, cfg.Leverage), cfg) != ""
}

// Bound numerator and denominator independently. Simply comparing ROI at
// the two endpoints would assume a perfectly monotone rounded quotient.
func (t *adaptiveTicks) rejectsSecond(p *Position, low, high float64, cfg RunConfig) bool {
	if !t.rejected || !(low > 0 && high >= low) || cfg.Leverage <= 0 || t.price.changed(low) || t.price.changed(high) {
		return false
	}
	lower, upper, ok := replayROIBounds(p, low, high, cfg.Leverage)
	if !ok {
		return false
	}
	if t.roi.changed(lower) || t.roi.changed(upper) {
		return false
	}
	reason := closeGateReason(lower, cfg)
	return reason != "" && reason == closeGateReason(upper, cfg)
}

func validReplaySecond(ctx context.Context, second historicalmarket.Kline, window historicalmarket.TradeWindow) bool {
	if window.Covers(second) {
		return ctx.Err() == nil
	}
	for i := 0; i < window.Len(); i++ {
		if i&1023 == 0 && ctx.Err() != nil {
			return false
		}
		r := window.At(i)
		if !(r.Price >= second.Low && r.Price <= second.High && r.TradeTime >= second.OpenTime && r.TradeTime <= second.CloseTime) {
			return false
		}
	}
	return ctx.Err() == nil
}

// Only use kernels whose forming inputs are known. Previous bars are
// immutable throughout a binding, including the previous close for ATR.
func indicatorChanged(group string, price, bounds bool) bool {
	switch group {
	case "ema", "rsi":
		return price
	case "adx", "atr":
		return bounds
	default:
		return true
	}
}

func (t *adaptiveTicks) repeatPrice() bool {
	return t.repeat && t.inputs&(tickVolume|tickQPS) == 0
}

// Only direct scalar reads can be collapsed. Arbitrary subtrees may
// perform dynamic indexing or record dependencies through let bindings.
func sameTickScalar(a, b ast.Node) bool {
	if x, ok := a.(*ast.IdentifierNode); ok {
		y, ok := b.(*ast.IdentifierNode)
		return ok && x.Value == y.Value && (x.Value == "ROI" || x.Value == "NowPrice")
	}
	if !isMinutePrice(a) || !isMinutePrice(b) {
		return false
	}
	base := func(n ast.Node) string {
		return n.(*ast.MemberNode).Node.(*ast.MemberNode).Node.(*ast.IdentifierNode).Value
	}
	return base(a) == base(b)
}

// x-x is invariant only on the finite domain. Record both open bounds
// so a non-finite observation always returns to normal evaluation.
func (c *windowCompiler) tickDifference(a windowExpr) windowExpr {
	t := c.ticks
	return floatExpr(func() float64 {
		parent := t.inputs
		x := a.number()
		t.inputs = parent
		if math.IsNaN(x) || math.IsInf(x, 0) {
			t.boundary = true
		}
		for _, watch := range []*priceWatch{&t.price, &t.roi} {
			if !watch.above {
				watch.above, watch.upper = true, math.Inf(1)
			}
			if !watch.below {
				watch.below, watch.lower = true, math.Inf(-1)
			}
		}
		return x - x
	}, true)
}

var reverseTickComparison = map[string]string{"<": ">", ">": "<", "<=": ">=", ">=": "<=", "==": "==", "!=": "!="}

// A literal guard has a fixed comparison and operand. Its execution
// records the same open interval as the generic expression compiler.
func tickLimit(node ast.Node) (float64, bool) {
	var limit float64
	literal := true
	switch v := node.(type) {
	case *ast.IntegerNode:
		limit = float64(v.Value)
	case *ast.FloatNode:
		limit = v.Value
	case *ast.UnaryNode:
		literal = v.Operator == "-"
		switch k := v.Node.(type) {
		case *ast.IntegerNode:
			limit = -float64(k.Value)
		case *ast.FloatNode:
			limit = -k.Value
		default:
			literal = false
		}
	default:
		literal = false
	}
	return limit, literal
}

type tickInstruction struct {
	limit   float64
	compare func(float64, float64) bool
	roi     bool
}

func (op tickInstruction) run(t *adaptiveTicks) bool {
	x, watch := t.currentPrice, &t.price
	if op.roi {
		x, watch = t.currentROI, &t.roi
	}
	t.observe(watch, x, op.limit)
	return op.compare(x, op.limit)
}

func (t *adaptiveTicks) observe(watch *priceWatch, x, y float64) {
	if x == y || math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		t.boundary = true
	} else if x < y {
		if !watch.above || y < watch.upper {
			watch.above, watch.upper = true, y
		}
	} else if !watch.below || y > watch.lower {
		watch.below, watch.lower = true, y
	}
}

// When the reached rule branch is invariant across the second, only
// gate statistics can vary. Keep the exact ROI arithmetic at the boundary.
// No partial candle is consumed outside the current trade loop.
func (t *adaptiveTicks) rejectedLanes(ctx context.Context, w historicalmarket.TradeWindow, p *Position, cfg RunConfig) (int64, bool) {
	var prices [64]float64
	var passes int64
	for from := 0; from < w.Len(); from += len(prices) {
		if ctx.Err() != nil {
			return 0, false
		}
		block := prices[:min(len(prices), w.Len()-from)]
		w.Prices(from, block)
		var mask uint64
		for i, price := range block {
			roi := grossROI(p, price, cfg.Leverage)
			if closeGateReason(roi, cfg) == "" {
				continue
			}
			if !t.unchanged(price, roi) {
				return 0, false
			}
			mask |= uint64(1) << i
		}
		passes += int64(bits.OnesCount64(mask))
	}
	return passes, true
}
