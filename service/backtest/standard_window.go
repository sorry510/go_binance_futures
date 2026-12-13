package backtest

import (
	"math/bits"
	"reflect"
	"sort"
	"strings"

	"go_binance_futures/feature/strategy/line"

	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/vm"
)

// One window belongs to one Standard run. Entry rules may use completed
// values even when an exit rule needs the forming value of the same indicator.
type entryWindow struct {
	plan                           *entryPlan
	closing                        bool
	position                       *Position
	currentTasks                   []indicatorTask
	updates                        []func()
	names                          map[string]struct{}
	keys                           []string
	starts                         []int64
	env                            map[string]any
	prices                         []line.KLinePrice
	generation, epoch              uint64
	programs                       map[int]*windowProgram
	fields                         map[seriesField]*seriesBinding
	clock, forming, funding, price bool
	now, nextFunding               int64
	ticker                         bool
	minute                         uint64
	readLive                       bool
	sources                        map[string]uint64
	observed, required             uint64
	expires                        []int64
	end, skipUntil, timer          int64
}

type seriesField struct{ name, field string }
type seriesBinding struct {
	pending  *plannedIndicator
	index    []int
	values   []float64
	required int
	source   uint64
}

func newEntryWindow(b *historicalEnvironment, rules []Rule) *entryWindow {
	return newRuleWindow(b, rules, false)
}

func newRuleWindow(b *historicalEnvironment, rules []Rule, closing bool) *entryWindow {
	if b.dataset.ExecutionInterval != "1m" || b.dataset.MarketConditionRequired {
		return nil
	}
	w := &entryWindow{closing: closing, sources: map[string]uint64{}, names: map[string]struct{}{}, programs: map[int]*windowProgram{}, fields: map[seriesField]*seriesBinding{}}
	for _, g := range b.indicatorGroupsCache {
		for _, item := range g.items {
			if !item.Enable {
				continue
			}
			if closing && (item.Name == "ROI" || item.Name == "Position" || item.Name == "OpenStrategyHash") {
				return nil
			}
			if strings.HasPrefix(item.Name, "kline_") || item.Name == "NowPrice" || item.Name == "NowTime" || item.Name == "FundingRate" || item.KlineInterval == "1m" || b.intervalMillis[item.KlineInterval] <= 0 {
				return nil
			}
			if !b.indicatorCacheable[item.Name] {
				// These incremental paths retain the completed tail during the window.
				switch g.name {
				case "ema", "rsi", "adx", "boll", "kc", "donchian", "roc", "supertrend":
					if closing {
						w.currentTasks = append(w.currentTasks, indicatorTask{group: g.name, item: item})
					}
				default:
					return nil
				}
			}
			if _, exists := w.names[item.Name]; exists {
				return nil
			}
			w.names[item.Name] = struct{}{}
			name := "kline_" + item.KlineInterval
			if _, ok := w.names[name]; !ok {
				if len(w.keys) >= 63 {
					return nil
				}
				w.sources[name] = uint64(1) << len(w.keys)
				w.names[name] = struct{}{}
				w.keys = append(w.keys, BarSeriesKey(b.dataset.Symbol, item.KlineInterval))
			}
			w.sources[item.Name] = w.sources[name]
			// Only cross an unobserved boundary for indicators whose validity
			// cannot depend on the forming price or volume.
			switch g.name {
			case "atr", "ema", "adx", "rsi", "boll", "ma":
			default:
				w.required |= w.sources[name]
			}
		}
	}
	if len(w.keys) == 0 {
		return nil
	}
	w.starts = make([]int64, len(w.keys))
	w.expires = make([]int64, len(w.keys))
	for i, r := range rules {
		// Keep ticker state for direct references and dynamic environment access.
		if r.Enable && (strings.Contains(r.Code, "NowSymbol") || strings.Contains(r.Code, "$")) {
			w.ticker = true
		}
		eligible := r.Type == "long" || r.Type == "short"
		if closing {
			eligible = r.Type == "close_long" || r.Type == "close_short"
		}
		if !r.Enable || !eligible {
			continue
		}
		tree, err := parser.Parse(r.Code)
		if err != nil {
			return nil
		}
		c := windowCompiler{window: w, locals: map[string]windowExpr{}}
		root := c.compile(tree.Node)
		if root.eval == nil {
			return nil
		}
		w.programs[i] = &windowProgram{root: c.memo(root)}
	}
	return w
}

func (w *entryWindow) current(b *historicalEnvironment, price float64) map[string]any {
	if w.env == nil {
		return nil
	}
	if b.minuteCloseCurrentAsOf <= w.now {
		return nil
	}
	w.timer = 0
	w.now = b.minuteCloseCurrentAsOf
	w.minute++
	if w.funding && w.nextFunding != 0 && w.now >= w.nextFunding {
		return nil
	}
	for i, key := range w.keys {
		bar := b.minuteCloseOverlays[key]
		if bar.OpenTime != w.starts[i] {
			return nil
		}
		p := w.prices[i]
		p.Close[0] = price
		if w.forming || len(w.currentTasks) > 0 {
			setReplayPrice(p, 0, bar, b.cachedKlineQPSDurationSeconds(bar))
		}
	}
	if w.price {
		w.env["NowPrice"] = price
	}
	if w.clock {
		w.env["NowTime"] = w.now
	}
	return w.env
}

func (w *entryWindow) remember(b *historicalEnvironment, env map[string]any) {
	if w.plan != nil {
		w.plan.active = false
	}
	for _, slot := range w.fields {
		slot.pending = nil
	}
	w.epoch++
	w.generation++
	w.minute++
	w.env = nil
	w.timer = 0
	w.now = b.minuteCloseCurrentAsOf
	w.prices = w.prices[:0]
	w.end = 0
	for i, key := range w.keys {
		bar, ok := b.minuteCloseOverlays[key]
		if !ok || bar.OpenTime <= 0 {
			return
		}
		w.starts[i] = bar.OpenTime
		w.expires[i] = bar.OpenTime + b.intervalMillis[bar.Interval]
		if end := w.expires[i]; w.end == 0 || end < w.end {
			w.end = end
		}
		p, ok := env["kline_"+bar.Interval].(line.KLinePrice)
		if !ok || len(p.Close) == 0 {
			return
		}
		w.prices = append(w.prices, p)
	}
	if w.closing && !w.bindUpdates(b) {
		return
	}
	if w.funding {
		w.setFundingExpiry(b)
	}
	// Bounds are checked before lazy evaluation, including short-circuited
	// branches. If any input is missing, Expr handles that minute normally.
	for key, slot := range w.fields {
		v := reflect.ValueOf(env[key.name])
		if v.Kind() != reflect.Struct {
			return
		}
		if slot.index == nil {
			field, ok := v.Type().FieldByName(key.field)
			if !ok || !field.IsExported() || field.Type != reflect.TypeOf([]float64(nil)) {
				return
			}
			slot.index = field.Index
		}
		slot.values = v.FieldByIndex(slot.index).Interface().([]float64)
		if len(slot.values) < slot.required {
			return
		}
	}
	w.env = env
	if !w.closing && w.plan == nil {
		w.plan = w.compilePlan(b)
	}
}
func (w *entryWindow) setFundingExpiry(b *historicalEnvironment) {
	rows := b.dataset.Funding
	end := sort.Search(len(rows), func(i int) bool { return rows[i].FundingTime > w.now })
	w.nextFunding = 0
	if end < len(rows) {
		w.nextFunding = rows[end].FundingTime
		w.end = min(w.end, w.nextFunding)
	}
}

type windowProgram struct {
	machine           vm.VM
	root              windowExpr
	checked, disabled bool
}

func (w *entryWindow) run(index int, p *vm.Program, env map[string]any) (any, error) {
	state := w.programs[index]
	if state == nil {
		w.readLive = true
		return vm.Run(p, env)
	}
	if w.env == nil || state.disabled {
		w.readLive = true
		return state.machine.Run(p, env)
	}
	// The original program is compiled lazily by evaluateWindowRules. Check
	// the first reached result before switching to the bound expression.
	if !state.checked {
		expected, err := state.machine.Run(p, env)
		if err != nil {
			return nil, err
		}
		want, ok := expected.(bool)
		if !ok {
			return expected, nil
		}
		state.checked = true
		got, ok := state.evaluate()
		state.disabled = !ok || got != want
		w.readLive = w.readLive || state.disabled
		return expected, nil
	}
	if v, ok := state.evaluate(); ok {
		return v, nil
	}
	state.disabled = true
	w.materialize()
	w.readLive = true
	return state.machine.Run(p, env)
}

func (s *windowProgram) evaluate() (value, ok bool) {
	// Expr reports invalid operations with source locations. Defer to it
	// whenever the runtime values fall outside the supported scalar subset.
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	value, ok = s.root.eval().(bool)
	return
}

// Only a completed, negative entry decision can be reused. A short-circuited
// branch remains unreachable until a value actually read by the rule changes.
func (w *entryWindow) cacheNegative() {
	if w.env == nil || w.ticker || w.readLive || w.observed&liveMinute != 0 {
		return
	}
	w.skipUntil = w.deadline(w.observed | w.required)
	if w.timer > 0 && w.timer < w.skipUntil {
		w.skipUntil = w.timer
	}
}

func (w *entryWindow) deadline(inputs uint64) int64 {
	until := w.nextFunding
	for m := inputs &^ liveMinute; m != 0; m &= m - 1 {
		t := w.expires[bits.TrailingZeros64(m)]
		if until == 0 || t < until {
			until = t
		}
	}
	if until == 0 {
		until = w.end
	}
	return until
}

// Reuse the checked exit environment only for the same position and
// interval. Live indicator kernels update the bound slices in place.
func (w *entryWindow) currentExit(b *historicalEnvironment, pos *Position, price float64, leverage int) map[string]any {
	if w.position != pos || w.env == nil {
		return nil
	}
	env := w.current(b, price)
	if env == nil {
		return nil
	}
	for _, update := range w.updates {
		update()
	}
	env["ROI"] = grossROI(pos, price, leverage)
	return env
}

// Retain the validated rolling state until the next boundary. Each kernel
// writes only index zero of the same slices already bound to the exit VM.
func (w *entryWindow) bindUpdates(b *historicalEnvironment) bool {
	w.updates = w.updates[:0]
	for _, task := range w.currentTasks {
		name := task.item.Name
		frame := bits.TrailingZeros64(w.sources[name])
		price, start := w.prices[frame], w.starts[frame]
		switch task.group {
		case "ema":
			e := b.currentEMACache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "rsi":
			e := b.currentRSICache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "adx":
			e := b.currentADXCache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "boll":
			e := b.currentBOLLCache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "donchian":
			e := b.currentDonchianCache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "kc":
			e := b.currentKCCache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "supertrend":
			e := b.currentSupertrendCache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		case "roc":
			e := b.currentROCCache[name]
			if e.windowStart != start {
				return false
			}
			w.updates = append(w.updates, func() { e.update(price) })
		default:
			return false
		}
	}
	return true
}
