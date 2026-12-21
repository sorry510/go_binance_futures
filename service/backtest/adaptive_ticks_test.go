package backtest

import (
	"context"
	"math"
	"reflect"
	"testing"

	"go_binance_futures/feature/strategy/line"
	"go_binance_futures/service/historicalmarket"
	markettypes "go_binance_futures/types"

	"github.com/expr-lang/expr/vm"
)

func TestAdaptiveTickComparisonsMatchExpr(t *testing.T) {
	for _, tc := range []struct {
		code    string
		bounded bool
	}{
		{"8 <= ROI && 101 > kline_1h.Close[0]", true},
		{"(ROI-ROI) == 0 && (kline_1h.Close[0]-kline_1h.Close[0]) == 0 && ROI > 8", true},
		{"let limit = kline_1h.Close[1]; ROI >= 8 && kline_1h.Close[0] <= limit", true},
		{"ROI == -6 || (ROI > 8 && kline_1h.Close[0] != Position.EntryPrice)", true},
		{"let hit = ROI < -6; hit || kline_1h.Close[0] >= kline_1h.Close[1]", true},
		{"ROI * 2 >= 16 && kline_1h.Close[0] < kline_1h.Close[1]", false},
		{"let value = ROI; value < -6 || kline_1h.Close[0] > 101", false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rules := []Rule{{Name: "exit", Code: tc.code, Type: "close_long", Enable: true}}
			b, err := newHistoricalEnvironment(cacheFixtureDataset(720), cacheTechnologyJSON())
			if err != nil {
				t.Fatal(err)
			}
			b.enableStandardOptimizations(strategyJSON(rules...))
			var ticks adaptiveTicks
			ticks.init(b, rules)
			if ticks.window == nil || ticks.unbounded {
				t.Fatalf("unexpected tick plan: %+v", ticks)
			}
			compiled, reference := map[int]*vm.Program{}, map[int]*vm.Program{}
			for _, prior := range []float64{100, 104} {
				pos := &Position{Side: "LONG", EntryPrice: prior, Quantity: 1}
				env := map[string]any{"kline_1h": line.KLinePrice{Close: []float64{0, prior}}, "Position": markettypes.FuturesPositionCode{EntryPrice: prior}}
				ticks.bind(env, pos)
				if ticks.rejected {
					t.Fatal("stale decision crossed minute boundary")
				}
				for _, roi := range []float64{7, 7.5, math.Nextafter(8, 0), 8, math.Nextafter(8, 9), 10, -6, -6.1, -5, 9} {
					for _, price := range []float64{104, 103, 102, 101, 100, 99, 101} {
						r, ok, err := ticks.evaluate(rules, pos.Side, env, compiled, true, price, roi)
						wantEnv := map[string]any{"ROI": roi, "Position": env["Position"], "kline_1h": line.KLinePrice{Close: []float64{price, prior}}}
						ref, pass, refErr := evaluateRules(rules, pos.Side, wantEnv, reference, true)
						if err != nil || refErr != nil || ok != pass || r.Name != ref.Name {
							t.Fatalf("prior=%v roi=%v price=%v got %v/%v want %v/%v", prior, roi, price, ok, err, pass, refErr)
						}
						if !tc.bounded && ticks.rejected {
							t.Fatal("unbounded expression was skipped")
						}
					}
				}
			}
		})
	}
}

func TestAdaptiveTickPartialMatchesFreshEnvironment(t *testing.T) {
	d := cacheFixtureDataset(4800)
	rules := []Rule{{Name: "indicators", Type: "close_long", Enable: true, Code: "let trend = ema_1h_3.Data[0] < kline_1h.Close[0] && adx_1h_3.PlusDI[0] > adx_1h_3.MinusDI[0]; let impulse = rsi_1h_3.Data[0] > 50 && atr_1h_3.Data[0] > 0; (trend || impulse) && kline_1h.Qps[0] > 0 && NowPrice > 0 && NowTime > 0 && ROI >= -5"}}
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.enableStandardOptimizations(strategyJSON(rules...))
	b.adaptiveOptimized = true
	b.prepareReplayBuffers()
	var ticks adaptiveTicks
	ticks.init(b, rules)
	cfg := RunConfig{InitialEquity: 1000, Leverage: 4}
	actual, want := map[int]*vm.Program{}, map[int]*vm.Program{}
	for _, idx := range []int{4199, 4200, 4201, 4228} {
		m := d.Bars[BarSeriesKey(d.Symbol, "1m")][idx]
		p := &Position{Side: "LONG", Quantity: 2, EntryPrice: m.Open}
		ticks.bind(nil, p)
		for j, offset := range []int64{999, 10, 10, 900, 5000, 59999, 20, 30, 40} {
			bar := m
			bar.CloseTime = bar.OpenTime + offset
			bar.Close = bar.Open + float64(j%3) - 1
			bar.High = math.Max(bar.Open, bar.Close) + 0.01
			bar.Low = math.Min(bar.Open, bar.Close) - 0.01
			// Change just the bounds, then just the close within fixed bounds.
			if j >= 6 {
				bar.High, bar.Low = bar.Open+3, bar.Open-3
				if j == 6 {
					bar.Close = bar.Open + 1
				}
			}
			bar.QuoteVolume = float64(j) * 120
			bar.TakerBuyQuoteVolume = bar.QuoteVolume / 3
			env, _, err := ref.BuildIntrabar(bar.CloseTime, bar, p, 1000, cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, pass, err := evaluateRules(rules, p.Side, env, want, true)
			if err != nil {
				t.Fatal(err)
			}
			_, ok, _, err := ticks.partial(b, bar, p, 1000, cfg, rules, actual, grossROI(p, bar.Close, cfg.Leverage))
			if err != nil || ok != pass || !ticks.active || ticks.window.programs[0].disabled {
				t.Fatalf("minute=%d offset=%d got %v/%v active=%v want %v", idx, offset, ok, err, ticks.active, pass)
			}
			for _, key := range []string{"kline_1h", "ema_1h_3", "rsi_1h_3", "atr_1h_3", "adx_1h_3", "NowTime", "NowPrice", "ROI"} {
				if !reflect.DeepEqual(env[key], ticks.window.env[key]) {
					t.Fatalf("minute=%d offset=%d changed %s", idx, offset, key)
				}
			}
		}
	}
}

func TestAdaptiveTickWholeSecondBounds(t *testing.T) {
	cfg := RunConfig{TakeProfitPct: 8, StopLossPct: 6, Leverage: 4}
	for _, side := range []string{"LONG", "SHORT"} {
		for _, qty := range []float64{.001, 1, 123.456} {
			p := &Position{Side: side, Quantity: qty, EntryPrice: 100}
			ticks := adaptiveTicks{rejected: true, roi: priceWatch{below: true, above: true, lower: -15, upper: 15}}
			hits := 0
			for i := -50; i <= 50; i++ {
				lo := 100 + float64(i)/10
				hi := lo + .12
				if !ticks.rejectsSecond(p, lo, hi, cfg) {
					continue
				}
				hits++
				for j := 0; j <= 10; j++ {
					price := lo + (hi-lo)*float64(j)/10
					roi := grossROI(p, price, cfg.Leverage)
					if closeGateReason(roi, cfg) == "" || !ticks.unchanged(price, roi) {
						t.Fatalf("unsafe interval %s %g-%g roi=%g", side, lo, hi, roi)
					}
				}
			}
			if hits == 0 {
				t.Fatal("fixture did not exercise interval rejection")
			}
		}
	}
	second := historicalmarket.Kline{OpenTime: 1000, CloseTime: 1999, Low: 98, High: 103}
	rows := []historicalmarket.PublicDataTrade{{TradeTime: 1999, Price: 103}, {TradeTime: 1000, Price: 98}}
	if !validReplaySecond(context.Background(), second, historicalmarket.PublicTradeWindow(rows)) {
		t.Fatal("inclusive boundary rejected")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if validReplaySecond(ctx, second, historicalmarket.PublicTradeWindow(rows)) {
		t.Fatal("cancellation ignored")
	}
	for _, bad := range []historicalmarket.PublicDataTrade{{TradeTime: 2000, Price: 100}, {TradeTime: 1000, Price: 104}, {TradeTime: 1500, Price: math.NaN()}} {
		if validReplaySecond(context.Background(), second, historicalmarket.PublicTradeWindow(append(rows, bad))) {
			t.Fatalf("invalid row accepted: %+v", bad)
		}
	}
}

func TestAdaptiveTickSamePriceStillChecksOtherInputs(t *testing.T) {
	d := cacheFixtureDataset(4800)
	for _, tc := range []struct {
		code   string
		change func(*Bar)
	}{
		{"kline_1h.Qps[0] > 1", func(b *Bar) { b.QuoteVolume = 5000 }},
		{"kline_1h.TakerBuyRatio[0] >= 0.5", func(b *Bar) { b.TakerBuyQuoteVolume = 60 }},
		{"kline_1h.High[0] > kline_1h.Close[0]", func(b *Bar) { b.High++ }},
		{"kline_1h.Open[0] > kline_1h.Close[0]", func(b *Bar) { b.Open++; b.High++ }},
		{"NowTime % 60000 >= 500", func(b *Bar) { b.CloseTime = b.OpenTime + 501 }},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rules := []Rule{{Name: "other", Type: "close_long", Enable: true, Code: "ROI > 5 && " + tc.code}}
			b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
			if err != nil {
				t.Fatal(err)
			}
			b.enableStandardOptimizations(strategyJSON(rules...))
			b.adaptiveOptimized = true
			b.prepareReplayBuffers()
			var ticks adaptiveTicks
			ticks.init(b, rules)
			bar := d.Bars[BarSeriesKey(d.Symbol, "1m")][4200]
			bar.CloseTime = bar.OpenTime + 1
			bar.Open, bar.Close, bar.High, bar.Low = 102, 102, 102, 102
			bar.QuoteVolume, bar.TakerBuyQuoteVolume = 100, 0
			pos := &Position{Side: "LONG", EntryPrice: 100, Quantity: .5}
			cfg := RunConfig{Leverage: 4}
			compiled := map[int]*vm.Program{}
			for _, pass := range []bool{false, false, true} {
				if pass {
					tc.change(&bar)
				}
				_, ok, _, err := ticks.partial(b, bar, pos, 1000, cfg, rules, compiled, grossROI(pos, bar.Close, cfg.Leverage))
				if err != nil || !ticks.active || ok != pass {
					t.Fatalf("got %v (%v), want %v, active=%v", ok, err, pass, ticks.active)
				}
			}
		})
	}
}

// One iteration replays a full minute of ordered observations. Every
// expression eventually passes, so a stale negative result fails the run.
func BenchmarkAdaptiveTickReplay(b *testing.B) {
	d := cacheFixtureDataset(4800)
	rules := []Rule{{Name: "dynamic", Type: "close_long", Enable: true, Code: "ROI >= 6 && kline_1h.Qps[0] > 1 && ema_1h_3.Data[0] > 0 && adx_1h_3.PlusDI[0] >= 0 && rsi_1h_3.Data[0] >= 0"}}
	cfg := RunConfig{Leverage: 4}
	pos := &Position{Side: "LONG", Quantity: .01, EntryPrice: 100}
	for _, optimized := range []bool{false, true} {
		name := "rebuild"
		if optimized {
			name = "incremental"
		}
		b.Run(name, func(b *testing.B) {
			env, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
			if err != nil {
				b.Fatal(err)
			}
			env.enableStandardOptimizations(strategyJSON(rules...))
			env.adaptiveOptimized = true
			var ticks adaptiveTicks
			if optimized {
				env.prepareReplayBuffers()
				ticks.init(env, rules)
			}
			compiled := map[int]*vm.Program{}
			bar := d.Bars[BarSeriesKey(d.Symbol, "1m")][4200]
			bar.Open, bar.High, bar.Low = 102, 103, 102
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ticks.bind(nil, pos)
				for j := 0; j < 3600; j++ {
					bar.CloseTime = bar.OpenTime + int64(j*16)
					bar.Close = 102 + float64((j/7)%10)/100
					bar.QuoteVolume = float64(j + 1)
					_, ok, _, err := ticks.partial(env, bar, pos, 1000, cfg, rules, compiled, grossROI(pos, bar.Close, cfg.Leverage))
					if err != nil || ok != (j == 3599) {
						b.Fatalf("tick %d passed=%v err=%v", j, ok, err)
					}
				}
			}
		})
	}
}

func TestAdaptiveTickScalarPriceBoundary(t *testing.T) {
	d := cacheFixtureDataset(120)
	b, err := newHistoricalEnvironment(d, "{}")
	if err != nil {
		t.Fatal(err)
	}
	rules := []Rule{{Name: "price", Type: "close_short", Enable: true, Code: "ROI <= -6 && NowPrice >= 102"}}
	b.enableStandardOptimizations(strategyJSON(rules...))
	b.adaptiveOptimized = true
	var ticks adaptiveTicks
	ticks.init(b, rules)
	p := &Position{Side: "SHORT", Quantity: .5, EntryPrice: 100}
	bar := d.Bars[BarSeriesKey(d.Symbol, "1m")][100]
	bar.Open, bar.High, bar.Low = 101, 103, 100
	cfg := RunConfig{Leverage: 4}
	compiled := map[int]*vm.Program{}
	for _, price := range []float64{101.6, 101.7, math.Nextafter(102, 0), 102, 102.1} {
		bar.Close = price
		_, ok, _, err := ticks.partial(b, bar, p, 1000, cfg, rules, compiled, grossROI(p, price, cfg.Leverage))
		if err != nil || !ticks.active || ok != (price >= 102) || (price < 102 && !ticks.rejected) {
			t.Fatalf("price=%f passed=%v err=%v", price, ok, err)
		}
	}
}

func TestAdaptiveTickEnvironmentBuildStatsAndFallback(t *testing.T) {
	d := cacheFixtureDataset(4800)
	minute := d.Bars[BarSeriesKey(d.Symbol, "1m")][4200]
	at := minute.OpenTime + 400
	seconds := historicalmarket.Kline{OpenTime: minute.OpenTime, CloseTime: minute.OpenTime + 999, High: 102, Low: 102}
	provider := &intrabarFixtureProvider{trades: []historicalmarket.PublicDataTrade{
		{TradeID: 2, TradeTime: at, Price: 102, QuoteQuantity: 4000},
		{TradeID: 1, TradeTime: at, Price: 102, QuoteQuantity: 100},
	}}
	pos := &Position{Side: "LONG", EntryPrice: 100, Quantity: 1}
	cfg := RunConfig{Leverage: 4, TakeProfitPct: 6}
	for _, tc := range []struct {
		code   string
		builds int64
	}{
		{"NowPrice == 102 && kline_1h.Qps[0] > 1", 1},
		{"Position.MarkPrice == 102 && kline_1h.Qps[0] > 1", 2},
	} {
		rules := []Rule{{Name: "volume", Type: "close_long", Enable: true, Code: tc.code}}
		b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
		if err != nil {
			t.Fatal(err)
		}
		b.enableStandardOptimizations(strategyJSON(rules...))
		b.adaptiveOptimized = true
		b.prepareReplayBuffers()
		var state adaptiveRunState
		state.ticks.init(b, rules)
		got, err := state.evaluateTradeROIClose(context.Background(), provider, d, b, minute, Bar{}, seconds, pos, 1000, cfg, rules, map[int]*vm.Program{}, nil, historicalmarket.ResolutionEvidence{}, nil, 0, closeRuleROIProfile{})
		if err != nil || !got.Resolved || got.SignalTime != at || state.stats.TradeGatePasses != 2 || state.stats.TradeEnvBuilds != tc.builds {
			t.Fatalf("%s decision=%+v stats=%+v err=%v", tc.code, got, state.stats, err)
		}
	}
}

func TestAdaptiveQPSComparisonRechecksBoundaryAndReverseTime(t *testing.T) {
	d := cacheFixtureDataset(4800)
	rules := []Rule{{Name: "qps", Type: "close_long", Enable: true, Code: "ROI > 5 && kline_1h.Qps[0] >= 1 && ema_1h_3.Data[0] > 0"}}
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.enableStandardOptimizations(strategyJSON(rules...))
	b.adaptiveOptimized = true
	b.prepareReplayBuffers()
	var ticks adaptiveTicks
	ticks.init(b, rules)
	bar := d.Bars[BarSeriesKey(d.Symbol, "1m")][4200]
	bar.Open, bar.High, bar.Low = 102, 103, 101
	pos := &Position{Side: "LONG", EntryPrice: 100, Quantity: 1}
	cfg := RunConfig{Leverage: 4}
	programs := map[int]*vm.Program{}
	for i, v := range []float64{3000, 100, math.Nextafter(3599.999, 0), 3599.999, 3601, 100, 3700} {
		bar.CloseTime = bar.OpenTime + int64(999-i)
		bar.Close = 102 + float64(i)*.01
		bar.QuoteVolume = v
		_, ok, _, err := ticks.partial(b, bar, pos, 1000, cfg, rules, programs, grossROI(pos, bar.Close, cfg.Leverage))
		if err != nil || ok != (v >= 3599.999) || !ticks.active {
			t.Fatalf("volume=%g pass=%v err=%v", v, ok, err)
		}
		if i == 2 && (ticks.last.QuoteVolume != 3000 || ticks.rejected) {
			t.Fatalf("unsafe or missing volume watch %+v", ticks.qps)
		}
	}
}

func TestAdaptiveConstantPriceBatch(t *testing.T) {
	cfg := RunConfig{TakeProfitPct: 6, StopLossPct: 6, Leverage: 4}
	p := &Position{Side: "LONG", Quantity: 1, EntryPrice: 100}
	prior := Bar{OpenTime: 1, Open: 101, Low: 100, High: 103, Close: 102}
	ticks := adaptiveTicks{active: true, repeat: true, last: prior, inputs: tickPrice | tickRange}
	if !ticks.rejectsBatch(p, 102, 102, cfg, &prior) {
		t.Fatal("unchanged negative branch was lost")
	}
	if ticks.rejectsBatch(p, 102, 103, cfg, &prior) || ticks.rejectsBatch(p, 103, 103, cfg, &prior) {
		t.Fatal("changed price skipped")
	}
	for _, input := range []tickInputs{tickQPS, tickVolume} {
		ticks.inputs = tickPrice | input
		if ticks.rejectsBatch(p, 102, 102, cfg, &prior) {
			t.Fatal("volume dependency skipped")
		}
	}
	ticks.inputs = tickRange
	prior.High++
	if ticks.rejectsBatch(p, 102, 102, cfg, &prior) {
		t.Fatal("new high skipped")
	}
}

func TestAdaptiveSamePriceRunPreservesPrefix(t *testing.T) {
	d := cacheFixtureDataset(4800)
	minute := d.Bars[BarSeriesKey(d.Symbol, "1m")][4200]
	second := historicalmarket.Kline{OpenTime: minute.OpenTime, CloseTime: minute.OpenTime + 999, High: 103, Low: 101}
	pos := &Position{Side: "LONG", EntryPrice: 100, Quantity: 1}
	cfg := RunConfig{Leverage: 4, TakeProfitPct: 6}
	for _, tc := range []struct {
		code string
		at   int
	}{
		{"NowPrice > 102.5 && kline_1h.Amount[0] >= 600", 6},
		{"kline_1h.Amount[0] >= 400", 4},
		{"NowTime % 60000 >= 5", 5},
	} {
		provider := &intrabarFixtureProvider{}
		for i, price := range []float64{101, 101, 102, 102, 102, 103} {
			provider.trades = append(provider.trades, historicalmarket.PublicDataTrade{TradeID: int64(i + 1), TradeTime: minute.OpenTime + int64(i+1), Price: price, QuoteQuantity: 100})
		}
		rules := []Rule{{Name: "prefix", Type: "close_long", Enable: true, Code: tc.code}}
		b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
		if err != nil {
			t.Fatal(err)
		}
		b.enableStandardOptimizations(strategyJSON(rules...))
		b.adaptiveOptimized = true
		b.prepareReplayBuffers()
		var state adaptiveRunState
		state.ticks.init(b, rules)
		got, err := state.evaluateTradeROIClose(context.Background(), provider, d, b, minute, Bar{}, second, pos, 1000, cfg, rules, map[int]*vm.Program{}, nil, historicalmarket.ResolutionEvidence{}, nil, 0, closeRuleROIProfile{})
		if err != nil || !got.Resolved || got.SignalTime != minute.OpenTime+int64(tc.at) || state.stats.TradeGatePasses != int64(tc.at-2) || state.stats.TradeRowsVisited != int64(tc.at) {
			t.Fatalf("%s: %+v %+v %v", tc.code, got, state.stats, err)
		}
	}
}

func TestMinuteGateBlockNeverMasksCandidate(t *testing.T) {
	cfg := RunConfig{TakeProfitPct: 8, StopLossPct: 6, Leverage: 4}
	for _, side := range []string{"LONG", "SHORT"} {
		p := &Position{Side: side, EntryPrice: 100, Quantity: 0.03}
		bars := make([]Bar, 96)
		for i := range bars {
			bars[i] = Bar{High: 100.1, Low: 99.9}
		}
		bars[63].High = 104
		bars[95].Low = 96
		var block minuteGateBlock
		for i, b := range bars {
			skip := block.excludes(bars, i, p, cfg)
			if skip && DetectROICandidate(p, b, cfg).Required || i < 32 && !skip {
				t.Fatalf("%s index %d excluded=%v", side, i, skip)
			}
		}
		block = minuteGateBlock{}
		block.excludes(bars, 0, p, cfg)
		other := &Position{Side: side, EntryPrice: 80, Quantity: 1}
		if block.excludes(bars, 1, other, cfg) {
			t.Fatal("gate proof reused across positions")
		}
	}
}

func TestAdaptiveDifferenceOnlyReusesFiniteInputs(t *testing.T) {
	b, err := newHistoricalEnvironment(cacheFixtureDataset(720), cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	rules := []Rule{{Name: "finite", Type: "close_long", Enable: true, Code: "(ROI - ROI) != 0 || 110 < kline_1h.Close[0]"}}
	b.enableStandardOptimizations(strategyJSON(rules...))
	var ticks adaptiveTicks
	ticks.init(b, rules)
	p := &Position{Side: "LONG", Quantity: 1, EntryPrice: 100}
	env := map[string]any{"kline_1h": line.KLinePrice{Close: []float64{100, 99}}}
	ticks.bind(env, p)
	cache := map[int]*vm.Program{}
	_, hit, err := ticks.evaluate(rules, p.Side, env, cache, true, 100, 1)
	if err != nil || hit || !ticks.unchanged(101, 2) || ticks.unchanged(110, 2) || ticks.unchanged(100, math.Inf(1)) || ticks.unchanged(100, math.NaN()) {
		t.Fatalf("incorrect finite guard %+v err=%v", ticks, err)
	}
	_, hit, err = ticks.evaluate(rules, p.Side, env, cache, true, 101, math.Inf(1))
	if err != nil || !hit {
		t.Fatalf("nonfinite arithmetic was skipped: %v", err)
	}
}
