package backtest

import (
	"fmt"
	"slices"
	"sync/atomic"

	"go_binance_futures/service/strategy"
	"go_binance_futures/technology"
)

// Only immutable configuration may cross replay boundaries. Warmup
// availability, prices, positions and all mutable buffers are dataset-local.
type replaySetup struct {
	rawRules, rawTechnology string
	rules                   []Rule
	config                  technology.TechnologyConfig
	limit                   int
	completed               map[string]bool
	plan                    *bindingPlan
	intervals               []string
	millis                  map[string]int64
	groups                  []indicatorGroup
}

// Intervals depend on the dataset schema. Never reuse readiness, bars,
// or a previous dataset reference with otherwise identical rules.
func (s *replaySetup) environment(d Dataset) *historicalEnvironment {
	if s.millis != nil && slices.Equal(s.intervals, d.Intervals) {
		return &historicalEnvironment{dataset: d, technology: s.config, warmupBars: s.limit, intervalMillis: s.millis, indicatorGroupsCache: s.groups}
	}
	return bindReplayDataset(d, s.config, s.limit)
}

var replaySetups [16]atomic.Pointer[replaySetup]

func initializeReplay(d Dataset, s StrategySnapshot, adaptive bool) ([]Rule, *historicalEnvironment, error) {
	var slot *atomic.Pointer[replaySetup]
	if adaptive {
		slot = &replaySetups[replaySlot(s)%uint64(len(replaySetups))]
		if saved := slot.Load(); saved != nil && saved.rawRules == s.StrategyJSON && saved.rawTechnology == s.TechnologyJSON {
			b := saved.environment(d)
			b.indicatorCacheable = saved.completed
			b.bindings = saved.plan
			return saved.rules, b, nil
		}
	}
	rules, err := decodeReplayRules(s.StrategyJSON)
	if err != nil {
		return nil, nil, fmt.Errorf("decode strategy rules: %w", err)
	}
	// Different rule sets often share an identical validated indicator
	// configuration. Always bind the actual dataset and recalculate warmup.
	var b *historicalEnvironment
	if adaptive {
		for i := range replaySetups {
			if old := replaySetups[i].Load(); old != nil && old.rawTechnology == s.TechnologyJSON {
				b = old.environment(d)
				break
			}
		}
	}
	if b == nil {
		b, err = newHistoricalEnvironment(d, s.TechnologyJSON)
		if err != nil {
			return nil, nil, err
		}
	}
	if adaptive && len(s.StrategyJSON)+len(s.TechnologyJSON) <= 128<<10 && len(rules) <= 512 {
		id := "direct-v3\x00" + s.TechnologyJSON + "\x00" + s.StrategyJSON
		b.bindings = decodeBindings(strategy.ReplayPlan(id), rules)
		if b.bindings != nil {
			b.indicatorCacheable = b.bindings.completed
		} else {
			plan := prepareBindings(rules, len(s.StrategyJSON))
			completed := bindingCacheability(rules, s.StrategyJSON, b.technology, plan)
			b.indicatorCacheable = completed
			if plan != nil {
				plan.completed = completed
				b.bindings = plan
				strategy.SaveReplayPlan(id, func() []byte { return plan.encode(rules) })
			}
		}
		if b.bindings != nil && len(b.technology.MFI) > 0 {
			b.bindings.mfiRows = boundedMFI(b.bindings, b.technology)
		}
		if b.indicatorGroupsCache == nil {
			b.indicatorGroupsCache = b.indicatorGroups()
		}
		setup := &replaySetup{rawRules: s.StrategyJSON, rawTechnology: s.TechnologyJSON, rules: rules, config: b.technology, limit: b.warmupBars, completed: b.indicatorCacheable, plan: b.bindings, groups: b.indicatorGroupsCache}
		if len(d.Intervals) <= 64 {
			setup.intervals = slices.Clone(d.Intervals)
			setup.millis = b.intervalMillis
		}
		slot.Store(setup)
	}
	return rules, b, nil
}

// The close window is intentionally deferred until the first position.
// Prove bounds over both sides here, before shortening the shared MFI seed.
func boundedMFI(plan *bindingPlan, config technology.TechnologyConfig) map[string]int {
	names := make(map[string]struct{})
	safe := make(map[string]bool)
	for _, item := range config.MFI {
		if item.Enable && plan.completed[item.Name] {
			names[item.Name] = struct{}{}
			safe[item.Name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	rows := make(map[string]int)
	for _, node := range plan.nodes {
		inspectIndicatorNode(node, names, safe, rows)
	}
	for name := range rows {
		if !safe[name] {
			delete(rows, name)
		}
	}
	return rows
}
