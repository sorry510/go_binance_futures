package backtest

import (
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"os"
	"testing"
	"time"

	"go_binance_futures/service/strategy"
)

// Run in a fresh test process for each snapshot. Input files stay local.
func TestStandardReplayTiming(t *testing.T) {
	file := os.Getenv("BT_SNAPSHOT")
	if file == "" {
		t.Skip("set BT_SNAPSHOT and BT_DATASET for local measurements")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var pair []json.RawMessage
	if err = json.Unmarshal(raw, &pair); err != nil || len(pair) != 2 {
		t.Fatal("expected [technology, rules]")
	}
	s := StrategySnapshot{TechnologyJSON: string(pair[0]), StrategyJSON: string(pair[1])}
	s.Version = strategy.StrategySnapshotHash(s.TechnologyJSON, s.StrategyJSON)
	f, err := os.Open(os.Getenv("BT_DATASET"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var d Dataset
	if err = gob.NewDecoder(f).Decode(&d); err != nil {
		t.Fatal(err)
	}
	if d.DataHash != DatasetDataHash(d) || d.DatasetSpecHash != DatasetSpecHash(d) {
		t.Fatal("dataset hash mismatch")
	}
	cfg := RunConfig{InitialEquity: 1000, PositionMode: PositionModeFixedMargin, FixedMarginUSDT: 20, QuantityStepSize: "0.001", PositionSizePct: 1, Leverage: 4, FeeRate: 0.0005, SlippageBps: 5, TakeProfitPct: 8}
	// The turnover stress profile keeps collateral available throughout
	// the replay and uses tighter gates. Apply it identically to both builds.
	stress := os.Getenv("BT_TURNOVER") == "1"
	if stress {
		cfg.InitialEquity = 100000
		cfg.TakeProfitPct = 0.05
	}
	for _, stop := range []float64{6, 5} {
		cfg.StopLossPct = stop
		if stress {
			cfg.StopLossPct = stop / 100
		}
		start := time.Now()
		r, err := (Engine{}).Run(context.Background(), d, s, cfg)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		enc := json.NewEncoder(h)
		for _, p := range r.Equity {
			if err = enc.Encode(p); err != nil {
				t.Fatal(err)
			}
		}
		n := len(r.Equity)
		r.Equity = nil
		if err = enc.Encode(r); err != nil {
			t.Fatal(err)
		}
		t.Logf("sample %s %s %s %g %d %d %d %x", file, s.Version, d.DataHash, cfg.StopLossPct, elapsed.Milliseconds(), n, len(r.Trades), h.Sum(nil))
	}
}
