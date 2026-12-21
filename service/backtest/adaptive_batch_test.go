package backtest

import (
	"math"
	"testing"
)

func TestAdaptiveBatchDependencyReset(t *testing.T) {
	s := &seriesBinding{required: 2, current: true, values: []float64{101, 100}}
	w := &entryWindow{env: map[string]any{}, fields: map[seriesField]*seriesBinding{{"kline_1h", "Close"}: s}}
	p := &Position{Side: "LONG", Quantity: 1, EntryPrice: 100}
	var b tickBatch
	if b.bind(w, p) {
		t.Fatal("first bind must evaluate")
	}
	s.values[0] = 98
	if !b.bind(w, p) {
		t.Fatal("forming close should be checked by bounds")
	}
	s.values[1] = math.Nextafter(100, 101)
	if b.bind(w, p) {
		t.Fatal("changed completed input")
	}
	q := *p
	if b.bind(w, &q) {
		t.Fatal("new position")
	}
	w.env = nil
	if b.bind(w, &q) {
		t.Fatal("missing environment")
	}
	w.env = map[string]any{}
	if b.bind(w, &q) {
		t.Fatal("reused invalid environment")
	}
	for _, f := range []seriesField{{"kline_1h", "High"}, {"ema_1h_3", "Data"}} {
		w.fields = map[seriesField]*seriesBinding{f: s}
		b = tickBatch{}
		if b.bind(w, p) || b.bind(w, p) {
			t.Fatal("unsafe forming dependency")
		}
	}
}

func TestAdaptiveBatchGates(t *testing.T) {
	p := &Position{Side: "LONG", Quantity: 1, EntryPrice: 100}
	c := RunConfig{Leverage: 4, StopLossPct: 6, TakeProfitPct: 8}
	ticks := &adaptiveTicks{rejected: true, price: priceWatch{upper: 110, above: true}}
	bars := make([]Bar, 34)
	for i := range bars {
		bars[i] = Bar{OpenTime: int64(i+1) * 60000, Low: 105, High: 106}
	}
	bars[2].High = 110
	bars[4].Low = 99
	b := tickBatch{}
	for i := range bars {
		b.bars = bars[i:]
		if b.covers(ticks, p, c) != (i != 2 && i != 4) {
			t.Fatalf("wrong mask at %d", i)
		}
	}
	ticks.price.upper = 106
	if b.covers(ticks, p, c) {
		t.Fatal("threshold boundary reused")
	}
	ticks.price.upper = 108
	if !b.covers(ticks, p, c) {
		t.Fatal("new bound not applied")
	}
}
