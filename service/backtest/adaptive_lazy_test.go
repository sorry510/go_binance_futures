package backtest

import (
	"reflect"
	"strconv"
	"sync"
	"testing"

	"github.com/expr-lang/expr/vm"
	"go_binance_futures/feature/strategy/line"
)

func TestAdaptiveRestoredLazyWindow(t *testing.T) {
	d := cacheFixtureDataset(840)
	code := "kline_1h.Close[1] < 0 && dc_1h_3.High[2] > ema_1h_3.Data[1]"
	rules := []Rule{{Enable: true, Type: "long", Code: code}, {Enable: true, Type: "short", Code: "false"}}
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.adaptiveOptimized = true
	b.warmupBars = 10
	b.scratch = borrowReplayScratch()
	defer b.scratch.release(b)
	b.enableReplayRules(rules, strategyJSON(rules...))
	b.prepareReplayBuffers()
	plan := prepareBindings(rules, 4096)
	plan.completed = b.indicatorCacheable
	b.bindings = decodeBindings(plan.encode(rules), rules)
	if b.bindings == nil || !b.bindings.direct[code] {
		t.Fatal("missing direct classification")
	}
	w := newEntryWindow(b, rules)
	b.entry = w
	m := d.Bars[BarSeriesKey(d.Symbol, "1m")][660]
	env, _, err := b.BuildMinuteClose(m.CloseTime, m, nil, 100, DefaultRunConfig())
	if err != nil || w == nil || w.plan == nil || !w.plan.active {
		t.Fatalf("initial plan: %v", err)
	}
	cache := map[int]*vm.Program{}
	_, hit, err := evaluateWindowRules(rules, "", env, cache, false, w, nil)
	if hit || err != nil || len(cache) != 0 {
		t.Fatalf("unexpected decision %v %v", hit, err)
	}
	slot := w.fields[seriesField{"dc_1h_3", "High"}]
	if slot.pending == nil || slot.pending.value != nil {
		t.Fatal("computed unreachable band")
	}
	got := slot.series()
	if len(got) != 3 {
		t.Fatalf("bounded output %d", len(got))
	}
	w.materialize()
	full := env["dc_1h_3"].(line.ConfigData).High
	if len(full) != 8 || !reflect.DeepEqual(full[:3], got) {
		t.Fatal("fallback did not restore full series")
	}
}

func TestAdaptivePlanFallbackAndScratchIsolation(t *testing.T) {
	rules := []Rule{{Enable: true, Type: "long", Code: "let i=1; dc_1h_3.High[i]>0"}, {Enable: false, Code: "("}}
	plan := prepareBindings(rules, 4096)
	if plan == nil || plan.direct[rules[0].Code] {
		t.Fatal("dynamic index used static path")
	}
	rules[1].Enable = true
	if prepareBindings(rules, 4096) != nil {
		t.Fatal("partial plan for invalid rule")
	}
	var s replayScratch
	a, b := s.floats(32), s.floats(32)
	a[0] = 9
	if b[0] != 0 {
		t.Fatal("overlapping replay columns")
	}
	if cap(s.floats(16384)) != 16384 || s.used != 2 {
		t.Fatal("oversized block retained")
	}
}

func TestAdaptiveEvidenceIsolation(t *testing.T) {
	// Alternate large and small inputs. Reused storage must neither lose
	// duplicate evidence during collection nor carry previous inputs over.
	var wg sync.WaitGroup
	for run := 0; run < 6; run++ {
		wg.Go(func() {
			for _, count := range []int{4000, 1, 300, 0} {
				var state adaptiveRunState
				var want []string
				for i := 0; i < count; i++ {
					value := strconv.Itoa(run) + "-" + strconv.Itoa(i%317)
					state.appendEvidence(value)
					want = append(want, value)
				}
				if !reflect.DeepEqual(state.evidence, want) {
					t.Error("cross-run evidence during collection")
				}
				result := Result{DataHash: "source"}
				state.finalize(&result)
				state.close()
				if state.evidence != nil || result.DataHash != mergeEvidenceHashes("source", want) {
					t.Error("changed evidence digest")
				}
			}
		})
	}
	wg.Wait()
}

func TestDeferredExitMFIReads(t *testing.T) {
	d := cacheFixtureDataset(2400)
	tech := `{"mfi":[{"enable":true,"name":"flow","kline_interval":"1h","period":3}]}`
	for _, tc := range []struct {
		code string
		rows int
	}{
		{"Position.EntryPrice>0 && flow.Data[4]>0", 5},
		{"len(flow.Data)>3 && flow.Data[2]>0", 13},
		{"flow.Data[NowTime%2]>0", 13},
		{"let series=flow.Data; series[3]>0", 13},
		{"flow.Data[1:4][2]>0", 13},
		{"flow.Data[0]>0", 13},
		{"$env.flow.Data[4]>0", 13},
	} {
		t.Run(tc.code, func(t *testing.T) {
			rules := []Rule{{Enable: true, Type: "long", Code: "flow.Data[1]>=0"}, {Enable: true, Type: "close_long", Code: tc.code}}
			s := StrategySnapshot{TechnologyJSON: tech, StrategyJSON: strategyJSON(rules...)}
			rr, b, err := initializeReplay(d, s, true)
			if err != nil {
				t.Fatal(err)
			}
			b.adaptiveOptimized = true
			b.warmupBars = 16
			b.enableReplayRules(rr, s.StrategyJSON)
			b.prepareReplayBuffers()
			b.entry = newEntryWindow(b, rr)
			p := b.klinePriceSeries(d.Symbol, "1h", d.EndTime, 16)
			task := indicatorTask{group: "mfi", item: b.technology.MFI[0], price: p}
			full, err := calculateIndicatorValue(task)
			if err != nil {
				t.Fatal(err)
			}
			got, err := b.plannedValue(task)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.(line.ConfigData).Data, full.(line.ConfigData).Data[:tc.rows]) {
				t.Fatalf("wrong deferred MFI prefix: %v", got)
			}
			p.Amount[len(p.Amount)-1] = -1
			if _, err = b.plannedValue(task); err == nil {
				t.Fatal("negative amount in unobserved tail")
			}
		})
	}
}

func TestPreparedLayoutDropsReplayState(t *testing.T) {
	d := cacheFixtureDataset(840)
	rules := []Rule{{Enable: true, Type: "long", Code: "ema_1h_3.Data[1]>0 && kline_1h.Close[1]<0"}}
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(rules...)}
	rr, b, err := initializeReplay(d, s, true)
	if err != nil {
		t.Fatal(err)
	}
	b.adaptiveOptimized = true
	b.scratch = borrowReplayScratch()
	defer b.scratch.release(b)
	b.enableReplayRules(rr, s.StrategyJSON)
	b.prepareReplayBuffers()
	b.entry = takeEntry(b, s, rr)
	layout := b.entry.prepareDirect(b)
	if layout == nil || len(layout.frames) == 0 || len(layout.frames[0].indicators) == 0 {
		t.Fatal("missing typed layout")
	}
	f := &layout.frames[0]
	x := f.indicators[0]
	layout.active, layout.env = true, map[string]any{"NowPrice": 1}
	f.validated = 100
	x.value = 42
	x.task.price.Close = []float64{1}
	x.buffer.data = []float64{2}
	releaseEntry(b, s)
	w := takeEntry(b, s, rr)
	if w.prepared != layout || w.plan != nil || layout.active || layout.env != nil || f.validated != 0 || x.value != nil || x.task.price.Close != nil || x.buffer.data != nil {
		t.Fatal("layout retained replay data")
	}
}
