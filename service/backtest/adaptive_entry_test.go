package backtest

import (
	"context"
	"reflect"
	"sync"
	"testing"
)

func TestAdaptiveEntryOwnership(t *testing.T) {
	d := cacheFixtureDataset(720)
	rules := []Rule{{Name: "long", Type: "long", Code: "ema_1h_3.Data[1] > 0 && NowPrice > 0", Enable: true}}
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(rules...)}
	b, err := newHistoricalEnvironment(d, s.TechnologyJSON)
	if err != nil {
		t.Fatal(err)
	}
	b.enableReplayRules(rules, s.StrategyJSON)
	b.prepareReplayBuffers()
	if b.currentEMACache != nil || b.replayBuffers["ema_1h_3"].buf != nil {
		t.Fatal("allocated unused indicator")
	}
	w := takeEntry(b, s, rules)
	if w == nil {
		t.Fatal("missing entry")
	}
	b.entry = w
	w.env = map[string]any{"NowPrice": -1.0}
	w.plan = &entryPlan{active: true}
	w.skipUntil = 12345
	w.programs[0].disabled = true
	releaseEntry(b, s)
	if takeEntry(b, s, rules) != w || w.env != nil || w.plan != nil || w.skipUntil != 0 || w.programs[0].disabled {
		t.Fatal("stale execution state")
	}
	if takeEntry(b, s, rules) == w {
		t.Fatal("concurrent owner")
	}
	b.entry = w
	releaseEntry(b, s)
	b.dataset.MarketConditionRequired = true
	if takeEntry(b, s, rules) != nil {
		t.Fatal("incompatible dataset")
	}
}

func TestAdaptiveEntryReuseDifferentBars(t *testing.T) {
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(Rule{Name: "long", Type: "long", Code: "ema_1h_3.Data[1] > 0 && kline_1h.Close[1] > 0 && NowPrice < 0", Enable: true})}
	run := func(n int) {
		d := cacheFixtureDataset(n)
		d.StartTime = d.Bars[BarSeriesKey("BTCUSDT", "1m")][600].OpenTime
		cfg := DefaultRunConfig()
		baseline, err := (Engine{disableAdaptiveOptimizations: true}).RunWithResolution(context.Background(), d, s, cfg, ResolutionModeAdaptive, nil)
		if err != nil {
			t.Error(err)
			return
		}
		got, err := (Engine{}).RunWithResolution(context.Background(), d, s, cfg, ResolutionModeAdaptive, nil)
		if err != nil || !reflect.DeepEqual(got, baseline) {
			t.Errorf("replay mismatch %d: %v", n, err)
		}
	}
	run(720)
	run(960)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() { run(720 + i*60) })
	}
	wg.Wait()
}

func TestSetupUsesExactConfiguration(t *testing.T) {
	s := StrategySnapshot{Version: "unchanged", TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(Rule{Name: "long", Type: "long", Code: "ema_1h_3.Data[1]>0", Enable: true})}
	_, a, err := initializeReplay(Dataset{}, s, true)
	if err != nil || !a.indicatorCacheable["ema_1h_3"] {
		t.Fatal(err)
	}
	_, b, err := initializeReplay(cacheFixtureDataset(120), s, true)
	if err != nil || b.dataset.Symbol != "BTCUSDT" || b == a || b.intervalMillis["1h"] != 3600000 {
		t.Fatal("dataset was not rebound")
	}
	s.StrategyJSON = strategyJSON(Rule{Name: "long", Type: "long", Code: "ema_1h_3.Data[0]>0", Enable: true})
	_, c, err := initializeReplay(Dataset{}, s, true)
	if err != nil || c.indicatorCacheable["ema_1h_3"] {
		t.Fatal("stale dependencies")
	}
	s.TechnologyJSON = "{"
	if _, _, err = initializeReplay(Dataset{}, s, true); err == nil {
		t.Fatal("invalid technology accepted")
	}
}

func TestWarmAdaptiveEntryAcrossStrategies(t *testing.T) {
	rules := []Rule{
		{Name: "entry", Type: "long", Code: "ema_1h_3.Data[1] > 0 && NowPrice > 0", Enable: true},
		{Name: "exit", Type: "close_long", Code: "NowPrice < 99", Enable: true},
	}
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(rules...)}
	slot := entrySlot(rules)
	old := slot.Swap(nil)
	defer slot.Store(old)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	warmAdaptiveEntry(ctx, "BTCUSDT", "1m", s)
	if slot.Load() != nil {
		t.Fatal("prepared cancelled run")
	}
	warmAdaptiveEntry(context.Background(), "BTCUSDT", "1m", s)
	saved := slot.Load()
	if saved == nil {
		t.Fatal("missing precompiled window")
	}
	rules[0].Name = "renamed"
	rules[1].Code = "NowPrice < 100"
	s.StrategyJSON = strategyJSON(rules...)
	d := Dataset{Symbol: "BTCUSDT", ExecutionInterval: "1m", Intervals: saved.intervals}
	rr, b, err := initializeReplay(d, s, true)
	if err != nil {
		t.Fatal(err)
	}
	b.adaptiveOptimized = true
	b.enableReplayRules(rr, s.StrategyJSON)
	b.prepareReplayBuffers()
	if w := takeEntry(b, s, rr); w != saved.window || w.boundRules[0].Name != "renamed" {
		t.Fatal("compatible entry was not reused")
	}
	rules[1].Code = "NowSymbol == 'BTCUSDT'"
	if saved.matches(rules) {
		t.Fatal("ticker dependency changed")
	}
	rules[1].Code = "NowPrice < 100"
	rules[0].Type = "short"
	if saved.matches(rules) {
		t.Fatal("direction changed")
	}
	rules[0].Type = "long"
	rules[0], rules[1] = rules[1], rules[0]
	if saved.matches(rules) {
		t.Fatal("index changed")
	}
}
