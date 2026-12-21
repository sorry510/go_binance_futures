package backtest

import (
	"context"
	"hash/maphash"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	strategyservice "go_binance_futures/service/strategy"
)

// Retain a bounded set of idle entry programs. Taking one out of its
// slot transfers exclusive ownership, including its closure scratch space.
// A parallel replay compiles independently instead of waiting.
type idleEntry struct {
	technology, symbol string
	rules              []Rule
	completed          map[string]bool
	ticker             bool
	intervals          []string
	window             *entryWindow
}

var entrySeed = maphash.MakeSeed()
var idleEntries [16]atomic.Pointer[idleEntry]

// The hash selects a slot only. Always verify both complete inputs.
func replaySlot(s StrategySnapshot) uint64 {
	return maphash.String(entrySeed, s.StrategyJSON) ^ maphash.String(entrySeed, s.TechnologyJSON)
}

// Different strategies may share the same entry program. Rule indexes
// must match because the VM fallback and the current audit use them.
func entryRule(r Rule) bool { return r.Enable && (r.Type == "long" || r.Type == "short") }

func entrySlot(rules []Rule) *atomic.Pointer[idleEntry] {
	var key uint64
	for i, r := range rules {
		if entryRule(r) {
			key = key*31 + uint64(i) + maphash.String(entrySeed, r.Code)
		}
	}
	return &idleEntries[key%uint64(len(idleEntries))]
}

func (p *idleEntry) matches(rules []Rule) bool {
	ticker := false
	for i, r := range rules {
		if r.Enable && (strings.Contains(r.Code, "NowSymbol") || strings.Contains(r.Code, "$")) {
			ticker = true
		}
		if entryRule(r) && (i >= len(p.rules) || !entryRule(p.rules[i]) || p.rules[i].Type != r.Type || p.rules[i].Code != r.Code) {
			return false
		}
	}
	for i, r := range p.rules {
		if entryRule(r) && (i >= len(rules) || !entryRule(rules[i])) {
			return false
		}
	}
	return p.ticker == ticker
}

func takeEntry(b *historicalEnvironment, s StrategySnapshot, rules []Rule) *entryWindow {
	d := &b.dataset
	slot := entrySlot(rules)
	p := slot.Load()
	var w *entryWindow
	if p != nil && d.ExecutionInterval == "1m" && !d.MarketConditionRequired &&
		p.symbol == d.Symbol && p.technology == s.TechnologyJSON &&
		slices.Equal(p.intervals, d.Intervals) && maps.Equal(p.completed, b.indicatorCacheable) &&
		p.matches(rules) && slot.CompareAndSwap(p, nil) {
		w = p.window
	} else {
		w = newEntryWindow(b, rules)
	}
	if w != nil {
		w.boundRules = rules
	}
	return w
}

// Compile against the same interval schema as the dataset builder. No
// dataset bars, positions, trades or signals are read during preparation.
func warmAdaptiveEntry(ctx context.Context, symbol, interval string, s StrategySnapshot) {
	if ctx.Err() != nil || interval != "1m" || len(s.StrategyJSON)+len(s.TechnologyJSON) > 64<<10 {
		return
	}
	intervals, err := strategyIntervals(interval, s.TechnologyJSON)
	if err != nil || strategyservice.StrategyUsesMarketCondition(s.StrategyJSON) {
		return
	}
	rules, b, err := initializeReplay(Dataset{Symbol: symbol, ExecutionInterval: interval, Intervals: intervals}, s, true)
	if err != nil || ctx.Err() != nil {
		return
	}
	b.adaptiveOptimized = true
	b.scratch = borrowReplayScratch()
	defer b.scratch.release(b)
	b.enableReplayRules(rules, s.StrategyJSON)
	b.prepareReplayBuffers()
	b.entry = takeEntry(b, s, rules)
	if b.entry != nil {
		b.entry.prepareDirect(b)
	}
	releaseEntry(b, s)
}

func releaseEntry(b *historicalEnvironment, s StrategySnapshot) {
	w := b.entry
	if w == nil || len(w.programs) == 0 || len(s.TechnologyJSON)+len(s.StrategyJSON) > 64<<10 || len(b.dataset.Intervals) > 64 {
		return
	}
	rules := w.boundRules
	for _, slot := range w.fields {
		slot.pending = nil
		if w.prepared == nil {
			slot.index = nil
		}
		slot.values = nil
	}
	for _, program := range w.programs {
		*program = windowProgram{root: program.root, direct: program.direct}
	}
	for _, reset := range w.resets {
		reset()
	}
	if w.prepared != nil {
		w.prepared.resetDirect()
	}
	clear(w.starts)
	clear(w.expires)
	// Retain only compilation metadata. Advance all memoization versions,
	// including the epoch used by cross-interval dependency tracking.
	*w = entryWindow{
		prepared: w.prepared, currentTasks: w.currentTasks, names: w.names, keys: w.keys, starts: w.starts,
		generation: w.generation + 1, epoch: w.epoch + 1, minute: w.minute + 1,
		programs: w.programs, fields: w.fields, clock: w.clock, forming: w.forming,
		funding: w.funding, price: w.price, ticker: w.ticker, sources: w.sources,
		required: w.required, aggregate: w.aggregate, expires: w.expires, resets: w.resets,
	}
	b.entry = nil
	entrySlot(rules).Store(&idleEntry{technology: s.TechnologyJSON, symbol: b.dataset.Symbol, rules: rules, completed: b.indicatorCacheable, intervals: slices.Clone(b.dataset.Intervals), window: w, ticker: w.ticker})
}
