package backtest

import (
	"math/bits"
	"reflect"
	"sort"
	"strings"

	"go_binance_futures/feature/strategy/line"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/vm"
)

// One window belongs to a single replay. Entry rules may use completed
// values even when an exit rule needs the forming value of the same indicator.
type entryWindow struct {
	boundRules                     []Rule
	replay                         bool
	resets                         []func()
	plan                           *entryPlan
	prepared                       *entryPlan
	closing                        bool
	position                       *Position
	currentTasks                   []indicatorTask
	updates                        []func()
	names                          map[string]struct{}
	keys                           []string
	starts                         []int64
	env                            map[string]any
	scalarEnv                      map[string]any
	prices                         []line.KLinePrice
	generation, epoch              uint64
	programs                       map[int]*windowProgram
	exits                          [2][]*windowProgram
	fields                         map[seriesField]*seriesBinding
	clock, forming, funding, price bool
	now, nextFunding               int64
	ticker                         bool
	minute                         uint64
	readLive                       bool
	sources                        map[string]uint64
	observed, required             uint64
	aggregate                      uint64
	expires                        []int64
	end, skipUntil, timer          int64
	priceWatch                     priceWatch
	rebuild                        bool
}

type seriesField struct{ name, field string }
type seriesBinding struct {
	pending  *plannedIndicator
	index    []int
	values   []float64
	required int
	full     bool
	current  bool
	source   uint64
}

func newEntryWindow(b *historicalEnvironment, rules []Rule) *entryWindow {
	return newRuleWindow(b, rules, false)
}

func newRuleWindow(b *historicalEnvironment, rules []Rule, closing bool) *entryWindow {
	return compileRuleWindow(b, rules, closing, nil)
}

func compileRuleWindow(b *historicalEnvironment, rules []Rule, closing bool, ticks *adaptiveTicks) *entryWindow {
	if b.dataset.ExecutionInterval != "1m" || b.dataset.MarketConditionRequired {
		return nil
	}
	w := &entryWindow{replay: b.adaptiveOptimized, closing: closing, sources: map[string]uint64{}, names: map[string]struct{}{}, programs: map[int]*windowProgram{}, fields: map[seriesField]*seriesBinding{}}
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
				case "atr", "ema", "rsi", "adx", "boll", "kc", "donchian", "roc", "supertrend":
					w.currentTasks = append(w.currentTasks, indicatorTask{group: g.name, item: item})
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
			// A live indicator or a seeded volume series may need every
			// minute of the forming candle, even before the exit gate opens.
			if !b.indicatorCacheable[item.Name] || g.name == "mfi" {
				w.aggregate |= w.sources[name]
			}
			// Only cross an unobserved boundary for indicators whose validity
			// cannot depend on the forming price or volume.
			switch g.name {
			case "atr", "ema", "adx", "rsi", "boll", "ma":
			default:
				w.required |= w.sources[name]
			}
		}
	}
	if len(w.keys) == 0 && ticks == nil {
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
		var node ast.Node
		if b.bindings != nil {
			node = b.bindings.nodes[r.Code]
		}
		if node == nil {
			tree, err := parseReplayRule(r.Code)
			if err != nil {
				return nil
			}
			node = tree.Node
		}
		c := windowCompiler{window: w, locals: map[string]windowExpr{}, ticks: ticks}
		root := c.compile(node)
		if c.dynamic > 0 && !closing {
			// Preserve source-order checks for potentially invalid indices.
			c = windowCompiler{window: w, locals: map[string]windowExpr{}, ordered: true}
			root = c.compile(node)
		}
		if root.eval == nil {
			return nil
		}
		if ticks != nil && (c.liveReads != c.trackedReads || c.dynamic != 0) {
			ticks.unbounded = true
		}
		program := &windowProgram{root: c.memo(root)}
		if w.replay && !closing && c.dynamic == 0 {
			if b.bindings != nil && b.bindings.nodes[r.Code] != nil {
				program.direct = b.bindings.direct[r.Code]
			} else {
				program.direct = make(directScope).kind(node) == booleanKind
			}
		}
		w.programs[i] = program
		if closing {
			program.gate = exitBounds(node, make(map[string]roiBounds))
			side := 0
			if r.Type == "close_short" {
				side = 1
			}
			w.exits[side] = append(w.exits[side], program)
		}
	}
	tasks := w.currentTasks[:0]
	for _, task := range w.currentTasks {
		for key, slot := range w.fields {
			if key.name == task.item.Name && slot.current {
				if ticks != nil {
					switch task.group {
					case "ema", "rsi", "adx", "atr":
					default:
						return nil
					}
				}
				tasks = append(tasks, task)
				break
			}
		}
	}
	w.currentTasks = tasks
	return w
}

func (w *entryWindow) current(b *historicalEnvironment, price float64) map[string]any {
	if w.env == nil || w.rebuild {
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
		if w.plan != nil && w.plan.active && w.plan.frames[i].unused {
			continue
		}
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
	for _, update := range w.updates {
		update()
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
		w.plan.env = nil
	}
	for _, slot := range w.fields {
		slot.pending = nil
	}
	w.rebuild = false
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
	if !w.bindUpdates(b, env) {
		return
	}
	if w.funding {
		w.setFundingExpiry(b)
	}
	if !w.bindFields(env) {
		return
	}
	w.env = env
	if w.closing && len(w.fields) == 0 && !w.ticker && len(w.programs) > 0 {
		w.scalarEnv = env
	}
	if w.plan == nil {
		w.plan = w.compilePlan(b)
	}
}

func (w *entryWindow) bindFields(env map[string]any) bool {
	// Bounds are checked before lazy evaluation, including short-circuited
	// branches. If any input is missing, Expr handles that minute normally.
	for key, slot := range w.fields {
		v := reflect.ValueOf(env[key.name])
		if v.Kind() != reflect.Struct {
			return false
		}
		if slot.index == nil {
			field, ok := v.Type().FieldByName(key.field)
			if !ok || !field.IsExported() || field.Type != reflect.TypeOf([]float64(nil)) {
				return false
			}
			slot.index = field.Index
		}
		slot.values = v.FieldByIndex(slot.index).Interface().([]float64)
		if len(slot.values) < slot.required {
			return false
		}
	}
	return true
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
	gate                      roiBounds
	machine                   vm.VM
	root                      windowExpr
	checked, disabled, direct bool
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

// Reuse exit bindings only for the same position. Completed indicators
// can refresh lazily at a boundary. Live kernels need a fresh seed there.
func (w *entryWindow) currentExit(b *historicalEnvironment, pos *Position, price float64, leverage int) map[string]any {
	if w.position != pos || w.env == nil {
		return nil
	}
	if b.minuteCloseCurrentAsOf <= w.now {
		return nil
	}
	env := w.current(b, price)
	if env == nil {
		if !w.refreshPlan(b, b.minuteCloseCurrentAsOf) {
			return nil
		}
		env = w.env
	}

	env["ROI"] = grossROI(pos, price, leverage)
	return env
}

// Before the lazy plan activates, the original VM and bound expressions
// share the same output slices. Update those slices directly.
func (w *entryWindow) bindUpdates(b *historicalEnvironment, env map[string]any) bool {
	w.updates = w.updates[:0]
	for _, task := range w.currentTasks {
		name := task.item.Name
		frame := bits.TrailingZeros64(w.sources[name])
		task.windowStart = w.starts[frame]
		update := b.currentUpdate(task, env[name])
		if update == nil {
			return false
		}
		price := w.prices[frame]
		w.updates = append(w.updates, func() { update(price) })
	}
	return true
}
