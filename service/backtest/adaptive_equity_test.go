package backtest

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
)

func TestAdaptiveEquityOwnership(t *testing.T) {
	if equityClass(16385) != nil || equityClass(0) != nil {
		t.Fatal("unbounded curve pool")
	}
	for _, n := range []int{50, 2048, 2049, 4320, 8192, 8193, 16384} {
		a := takeReplayEquity(n)
		for i := range a {
			if a[i] != (EquityPoint{}) {
				t.Fatal("previous result leaked")
			}
			a[i] = EquityPoint{Sequence: i + 1, PositionSide: "SHORT", UnrealizedPnL: 123, Cash: 89}
		}
		releaseReplayEquity(a)
	}
	d := cacheFixtureDataset(720)
	d.StartTime = d.Bars[BarSeriesKey(d.Symbol, "1m")][600].OpenTime
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(Rule{Enable: true, Type: "long", Code: "ema_1h_3.Data[1] < 0"})}
	run := func(cash float64) Result {
		cfg := DefaultRunConfig()
		cfg.InitialEquity = cash
		got, err := (Engine{}).RunWithResolution(context.Background(), d, s, cfg, ResolutionModeAdaptive, nil)
		if err != nil {
			t.Fatal(err)
		}
		want, err := (Engine{disableAdaptiveOptimizations: true}).RunWithResolution(context.Background(), d, s, cfg, ResolutionModeAdaptive, nil)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("result mismatch: %v", err)
		}
		return got
	}
	first := run(1000)
	saved := slices.Clone(first.Equity)
	for i := 0; i < 4; i++ {
		other := run(float64(2000 + i))
		releaseReplayEquity(other.Equity)
	}
	if !slices.Equal(saved, first.Equity) {
		t.Fatal("result overwritten by another caller")
	}
}

func TestAdaptiveConcurrentNumericScratch(t *testing.T) {
	s := borrowReplayScratch()
	defer s.release(&historicalEnvironment{})
	var tasks [12]replayBuffer
	var wg sync.WaitGroup
	for i := range tasks {
		wg.Go(func() {
			task := indicatorTask{group: "adx"}
			task.price.Close = make([]float64, 40)
			s.reserveIndicator(&tasks[i], task)
			r := &tasks[i]
			r.data = resizeReplay(r.data, 40)
			r.plus = resizeReplay(r.plus, 40)
			r.minus = resizeReplay(r.minus, 40)
			r.data[1], r.plus[1], r.minus[1] = float64(i), float64(i+100), float64(i+200)
		})
	}
	wg.Wait()
	for i, r := range tasks {
		if r.data[1] != float64(i) || r.plus[1] != float64(i+100) || r.minus[1] != float64(i+200) {
			t.Fatal("numeric buffers overlap")
		}
	}
}

func TestReplaySetupRequiresMatchingIntervals(t *testing.T) {
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(Rule{Enable: true, Type: "long", Code: "ema_1h_3.Data[1] < -99"})}
	d := Dataset{Intervals: []string{"1m", "1h"}}
	_, a, err := initializeReplay(d, s, true)
	if err != nil {
		t.Fatal(err)
	}
	d.Intervals[1] = "4h"
	_, b, err := initializeReplay(d, s, true)
	if err != nil || a.intervalMillis["1h"] != 3600000 || b.intervalMillis["4h"] != 14400000 || b.intervalMillis["1h"] != 0 {
		t.Fatal("cross-dataset interval metadata")
	}
}
