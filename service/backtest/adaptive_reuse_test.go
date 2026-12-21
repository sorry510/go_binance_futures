package backtest

import (
	"reflect"
	"sync"
	"testing"
)

func encodeBindings(rules []Rule, completed map[string]bool) []byte {
	p := prepareBindings(rules, 0)
	if p == nil {
		return nil
	}
	p.completed = completed
	return p.encode(rules)
}

func TestAdaptiveBindingPlanRoundTrip(t *testing.T) {
	rules := []Rule{
		{Enable: true, Code: "let a = [1,2,3]; any(a[1:], {# > 1}) && (price > 0.125 ? true : false)"},
		{Code: "bad("},
		{Enable: true, Code: "!position.open || position.name == 'test'"},
	}
	deps := map[string]bool{"ema": true, "atr": false}
	b := encodeBindings(rules, deps)
	got := decodeBindings(b, rules)
	if got == nil || len(got.nodes) != 2 || !reflect.DeepEqual(deps, got.completed) {
		t.Fatalf("plan: %+v", got)
	}
	for code, n := range got.nodes {
		tree, err := parseReplayRule(code)
		if err != nil || n.String() != tree.Node.String() {
			t.Fatalf("rule changed: %s", code)
		}
	}
	for _, bad := range [][]byte{b[:len(b)-1], append(b, 0), {0, 120}} {
		if decodeBindings(bad, rules) != nil {
			t.Error("accepted invalid plan")
		}
	}
	if encodeBindings([]Rule{{Enable: true, Code: "nil"}}, nil) != nil {
		t.Error("expected fallback")
	}
}

func TestAdaptiveSeriesIsolation(t *testing.T) {
	for _, group := range []string{"ema", "rsi", "adx", "atr", "supertrend"} {
		t.Run(group, func(t *testing.T) {
			task := indicatorTask{group: group, windowStart: 1700000000000}
			task.item.Period = 14
			task.item.Multiplier = 2.5
			task.item.KlineInterval = "1h"
			for i := 0; i < 100; i++ {
				v := float64(80+i*i%19) / 3.1
				task.price.Close = append(task.price.Close, v)
				task.price.High = append(task.price.High, v+2)
				task.price.Low = append(task.price.Low, v-1)
			}
			check := func(task indicatorTask) *replayBuffer {
				r := &replayBuffer{share: true}
				got, err := r.series(task)
				ref := new(replayBuffer)
				want, e := ref.calculate(task)
				if err != nil || e != nil || !reflect.DeepEqual(got, want) || ref.seed != r.seed || ref.seeded != r.seeded {
					t.Errorf("series mismatch: %v %v", err, e)
				}
				return r
			}
			historySlot(task).Store(nil)
			r := check(task)
			r.data[1] = -100
			task.price.Close[0] += 7
			task.price.High[0] += 7
			if check(task).published != 0 {
				t.Fatal("forming bar caused miss")
			}
			if group == "supertrend" {
				task.item.Multiplier = 1.75
				if check(task).published != 1 {
					t.Fatal("stale Supertrend multiplier")
				}
				task.price.High[2] += 3
				if check(task).published != 1 {
					t.Fatal("stale Supertrend high")
				}
				task.price.Low[3] -= 1
				if check(task).published != 1 {
					t.Fatal("stale Supertrend low")
				}
				task.price.Close[0] -= 30
				task.price.Low[0] -= 30
				if check(task).published != 0 {
					t.Fatal("forming reversal missed")
				}
			}
			task.price.Close[1] += 9
			if check(task).published != 1 {
				t.Fatal("stale history")
			}
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Go(func() {
					q := task
					q.price.Close = append([]float64(nil), task.price.Close...)
					q.price.Close[2] += float64(i)
					check(q)
				})
			}
			wg.Wait()
		})
	}
}

func TestSharedAdaptiveBindingImage(t *testing.T) {
	r := Rule{Enable: true, Type: "long", Code: "NowPrice > 1234.25"}
	rules := []Rule{r}
	image := encodeBindings(rules, nil)
	one := decodeBindings(image, rules)
	rules[0].Name = "different strategy"
	two := decodeBindings(image, rules)
	if one == nil || two == nil || one.nodes[r.Code] != two.nodes[r.Code] || !two.direct[r.Code] {
		t.Fatal("shared expression not restored")
	}
	if p := prepareBindings(rules, 0); p.nodes[r.Code] != two.nodes[r.Code] || !p.direct[r.Code] {
		t.Fatal("static check not reused")
	}
	broken := append([]byte(nil), image...)
	broken[2]++
	if decodeBindings(broken, rules) != nil {
		t.Fatal("accepted invalid node length")
	}
	rules[0].Type = "close_long"
	if prepareBindings(rules, 0).direct[r.Code] {
		t.Fatal("opening eligibility leaked")
	}
}
