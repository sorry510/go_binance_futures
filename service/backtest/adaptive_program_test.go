package backtest

import (
	"sync"
	"testing"

	"github.com/expr-lang/expr/vm"
)

func TestTickProgramMixedBranches(t *testing.T) {
	for _, code := range []string{
		"(ROI >= 8 || ROI < -6) && (ROI != 10 && ROI != -7 || ROI == 12)",
		"let limit = 8; let loss = ROI <= -6; (ROI >= limit && ROI < 10) || (loss && ROI > -9)",
		"ROI <= -6 || ROI > 8 && (ROI < 11 || ROI == 12)",
	} {
		rules := []Rule{{Type: "close_long", Code: code, Enable: true}}
		b, err := newHistoricalEnvironment(cacheFixtureDataset(720), cacheTechnologyJSON())
		if err != nil {
			t.Fatal(err)
		}
		b.enableStandardOptimizations(strategyJSON(rules...))
		var ticks adaptiveTicks
		ticks.init(b, rules)
		if ticks.window == nil {
			t.Fatal("missing branch program")
		}
		env := map[string]any{}
		ticks.bind(env, &Position{Side: "LONG", Quantity: 1, EntryPrice: 100})
		programs, reference := map[int]*vm.Program{}, map[int]*vm.Program{}
		for _, roi := range []float64{0, 1, 7.5, 8, 9, 10, 11, 12, -6, -7, -8, -9, 9, 0} {
			_, hit, err := ticks.evaluate(rules, "LONG", env, programs, false, 100, roi)
			_, want, refErr := evaluateRules(rules, "LONG", map[string]any{"ROI": roi}, reference, true)
			if hit != want || err != nil || refErr != nil || ticks.window.programs[0].disabled {
				t.Fatalf("%s roi %g hit=%v want=%v err=%v ref=%v", code, roi, hit, want, err, refErr)
			}
		}
	}
}

func TestReplaySyntaxIsolation(t *testing.T) {
	const code = "ROI > 8 && ROI < 12"
	tree, err := parseReplayRule(code)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Go(func() {
			got, err := parseReplayRule(code)
			if err != nil || got != tree {
				t.Error("syntax was not reused")
			}
			b, err := newHistoricalEnvironment(cacheFixtureDataset(120), cacheTechnologyJSON())
			if err != nil {
				t.Error(err)
				return
			}
			rules := []Rule{{Type: "close_long", Code: code, Enable: true}}
			b.enableStandardOptimizations(strategyJSON(rules...))
			var ticks adaptiveTicks
			ticks.init(b, rules)
			ticks.bind(map[string]any{}, &Position{Side: "LONG"})
			_, ok, err := ticks.evaluate(rules, "LONG", ticks.window.env, map[int]*vm.Program{}, false, 100, float64(i))
			if err != nil || ok != (i > 8) {
				t.Errorf("input %d inherited another run: %v", i, err)
			}
		})
	}
	wg.Wait()
}

func TestReplayDefinitionChanges(t *testing.T) {
	for _, code := range []string{"ROI > 0", "ROI < 0", "ROI > 0"} {
		raw := strategyJSON(Rule{Type: "close_long", Enable: true, Code: code})
		for i := 0; i < 2; i++ {
			got, err := decodeReplayRules(raw)
			if err != nil || len(got) != 1 || got[0].Code != code {
				t.Fatalf("wrong definition %v %v", got, err)
			}
		}
		if _, err := decodeReplayRules(raw + "!"); err == nil {
			t.Fatal("malformed definition accepted")
		}
	}
}
