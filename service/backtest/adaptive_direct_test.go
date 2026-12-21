package backtest

import (
	"context"
	"errors"
	"testing"

	"go_binance_futures/feature/strategy/line"
	hm "go_binance_futures/service/historicalmarket"

	"github.com/expr-lang/expr/vm"
)

func TestDirectAdaptiveEntryMatchesExpr(t *testing.T) {
	for _, tc := range []struct {
		code   string
		direct bool
	}{
		{"let x = mean(kline_1h.Close[1:4]); let y = x>0 ? abs(x) : 0; y > 1 && NowPrice < 20", true},
		{"NowTime % 3600000 < 120000 && all(kline_1h.Close[1:4], # > kline_1h.Close[0])", true},
		{"max([kline_1h.Close[1],kline_1h.Close[2]]) >= 2 && sum(kline_1h.Close[1:3]) > 4", true},
		{"let x = 1+2; kline_1h.Close[x]>0", false},
		{"kline_1h.Close[55] > 0", false},
		{"true || (false + kline_1h.Close[1] > 1)", false},
		{"let Positions = 2; Positions > 1", false},
	} {
		rules := []Rule{{Type: "long", Name: "test", Enable: true, Code: tc.code}}
		b, err := newHistoricalEnvironment(cacheFixtureDataset(720), cacheTechnologyJSON())
		if err != nil {
			t.Fatal(err)
		}
		b.adaptiveOptimized = true
		b.enableReplayRules(rules, strategyJSON(rules...))
		w := newEntryWindow(b, rules)
		env := map[string]any{"NowTime": int64(3600001), "Positions": []int{}, "NowPrice": 10.0, "kline_1h": line.KLinePrice{Close: []float64{1, 2, 3, 4}}}
		if w != nil {
			b.minuteCloseCurrentAsOf = env["NowTime"].(int64)
			b.minuteCloseOverlays = map[string]Bar{BarSeriesKey(b.dataset.Symbol, "1h"): {OpenTime: 3600000, Interval: "1h"}}
			w.remember(b, env)
		}
		compiled := map[int]*vm.Program{}
		_, hit, err := evaluateWindowRules(rules, "", env, compiled, false, w, nil)
		_, expected, refErr := evaluateRules(rules, "", env, map[int]*vm.Program{}, false)
		if hit != expected || (err == nil) != (refErr == nil) || (tc.direct && (len(compiled) > 0 || err != nil)) || (!tc.direct && err == nil && len(compiled) == 0) {
			t.Errorf("%s got %v %v, reference %v %v, compiled %d", tc.code, hit, err, expected, refErr, len(compiled))
		}
	}
}

func TestAdaptiveFlatBatchBoundaries(t *testing.T) {
	bars := make([]Bar, 141)
	for i := range bars {
		start := int64(i+1) * 60000
		bars[i] = Bar{Interval: "1m", OpenTime: start, CloseTime: start + 59999, Close: 10}
	}
	points := make([]EquityPoint, len(bars))
	points[0].DrawdownPct = 7
	w := entryWindow{skipUntil: bars[130].CloseTime, priceWatch: priceWatch{above: true, upper: 12}}
	check := func(want int) {
		n, err := w.flatBatch(context.Background(), bars, points, 1, 77)
		if n != want || err != nil || points[n-1] != (EquityPoint{Sequence: n, BarTime: bars[n-1].CloseTime, Cash: 77, Equity: 77, DrawdownPct: 7}) {
			t.Fatalf("end %d want %d: %v", n, want, err)
		}
	}
	check(130)
	bars[66].Close = 12
	check(66)
	bars[42].OpenTime++
	check(42)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.flatBatch(ctx, bars, points, 1, 77); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestAdaptiveRejectedLanes(t *testing.T) {
	rows := make([]hm.PublicDataTrade, 137)
	for i := range rows {
		rows[i].Price = []float64{100, 95, 106, 102}[i%4]
	}
	cfg := RunConfig{Leverage: 4, StopLossPct: 6, TakeProfitPct: 8}
	for _, side := range []string{"LONG", "SHORT"} {
		p := &Position{Side: side, EntryPrice: 100, Quantity: 0.83}
		ticks := adaptiveTicks{rejected: true}
		var want int64
		for _, row := range rows {
			if closeGateReason(grossROI(p, row.Price, cfg.Leverage), cfg) != "" {
				want++
			}
		}
		window := hm.PublicTradeWindow(rows)
		if n, ok := ticks.rejectedLanes(context.Background(), window, p, cfg); !ok || n != want {
			t.Fatalf("%s %d want %d", side, n, want)
		}
		ticks.price = priceWatch{above: true, upper: 110}
		rows[130].Price = 110
		if n, ok := ticks.rejectedLanes(context.Background(), window, p, cfg); ok || n != 0 {
			t.Fatal("committed a partial rejection")
		}
		rows[130].Price = 106
	}
}
