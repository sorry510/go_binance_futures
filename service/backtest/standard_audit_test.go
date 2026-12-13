package backtest

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"runtime"
	"testing"
)

func TestStandardAuditEncoding(t *testing.T) {
	var audit replayAudit
	name := "策略<>\n\"&\u2028"
	check := func(data, reference any) {
		t.Helper()
		expected, _ := json.Marshal(reference)
		got := audit.encode(data)
		if string(got) != string(expected) || cap(got) != len(got) {
			t.Fatalf("%T got %q, want %q", data, got, expected)
		}
	}
	for _, v := range []float64{0, math.Copysign(0, -1), 3.14159, -1e-7, 1e-6, 1e21, math.MaxFloat64, math.NaN(), math.Inf(1)} {
		check(closedPnL(v), map[string]any{"net_pnl": v})
		check(closeSignal{name, v, "take_profit"}, map[string]any{"gate_reason": "take_profit", "roi": v, "strategy_name": name})
	}
	check(openSignal{name, -2}, map[string]any{"market_condition": -2, "strategy_name": name})
	for _, at := range []int64{1, 0, -20, math.MaxInt64} {
		p := PendingAction{SignalTime: at, StrategyName: name, MarketCondition: 3}
		check(p, p)
	}
	one, other := audit.encode(nil), audit.encode(nil)
	one[0] = 'x'
	if string(other) != "null" {
		t.Fatal("events share writable bytes")
	}
}

func TestStandardTurnover(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(3))
	d := cacheFixtureDataset(66000)
	d.DataHash = DatasetDataHash(d)
	d.DatasetSpecHash = DatasetSpecHash(d)
	snap := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(
		Rule{Name: "sell<&>", Type: "short", Enable: true, Code: "NowTime % 900000 < 60000 && NowPrice > 0"},
		Rule{Name: "exit", Type: "close_short", Enable: true, Code: "ROI <= 0 || ROI > 0"})}
	cfg := DefaultRunConfig()
	cfg.InitialEquity = 100000
	cfg.PositionMode = PositionModeFixedMargin
	cfg.QuantityStepSize = "0.001"
	cfg.FixedMarginUSDT = 20
	cfg.TakeProfitPct, cfg.StopLossPct = 0.01, 0.01
	ref, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, snap, cfg)
	if err != nil || len(ref.Trades) < 2048 {
		t.Fatalf("reference trades %d, err %v", len(ref.Trades), err)
	}
	got, err := (Engine{}).Run(context.Background(), d, snap, cfg)
	if err != nil || !reflect.DeepEqual(got, ref) {
		t.Fatalf("turnover mismatch: trades %d/%d, events %d/%d, err %v", len(got.Trades), len(ref.Trades), len(got.Events), len(ref.Events), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = (Engine{}).RunWithProgress(ctx, d, snap, cfg, func(done, total int) {
		if done == 50000 {
			cancel()
		}
	})
	if err != context.Canceled {
		t.Fatal(err)
	}
}
