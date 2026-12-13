package backtest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"testing"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

func TestEntryWindowParity(t *testing.T) {
	d := cacheFixtureDataset(1200)
	d.StartTime = d.Bars[BarSeriesKey("BTCUSDT", "1m")][600].OpenTime
	for _, tc := range []struct {
		name, code string
		eligible   bool
	}{
		{"static", "ema_1h_3.Data[1] > 0", true},
		{"live", `let a=mean(kline_1h.Close[1:4]);let b=kline_1h.Close[0];let c=a>0?min([a,ema_1h_3.Data[1]]):0; b>c && NowTime % 3600000 >= 1800000`, true},
		{"price", "NowPrice > 0", true},
		{"start", "SystemStartTime > 0", true},
		{"dynamic", "kline_1h.Close[NowTime % 2] > 0", true},
		{"current", "ema_1h_3.Data[0] > 0", true},
		{"slice", "mean(kline_1h.Close[0:3]) > 0", true},
		{"ticker", "NowSymbolHigh > 0", false},
		{"high", "kline_1h.High[0] > 0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := []Rule{{Name: "first", Type: "short", Enable: true, Code: "kline_1h.Close[1]<0"}, {Name: "open", Type: "long", Enable: true, Code: tc.code}, {Name: "close", Type: "close_long", Enable: true, Code: "ROI > 0"}}
			raw, _ := json.Marshal(rules)
			s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: string(raw)}
			b, err := newHistoricalEnvironment(d, s.TechnologyJSON)
			if err != nil {
				t.Fatal(err)
			}
			b.enableStandardOptimizations(s.StrategyJSON)
			if (newEntryWindow(b, rules) != nil) != tc.eligible {
				t.Fatal("unexpected entry window selection")
			}
			cfg := DefaultRunConfig()
			cfg.TakeProfitPct = 0.1
			want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			got, err := (Engine{}).Run(context.Background(), d, s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if len(want.Trades) == 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("replay mismatch, trades got %d want %d", len(got.Trades), len(want.Trades))
			}
		})
	}
}

func TestWindowProgramIsolation(t *testing.T) {
	env := map[string]any{"NowTime": int64(1)}
	code := "let a=NowTime>1;let b=2+3; a && b==5"
	p, err := expr.Compile(code, expr.Env(env))
	if err != nil {
		t.Fatal(err)
	}
	original := append([]vm.Opcode(nil), p.Bytecode...)
	b, err := newHistoricalEnvironment(cacheFixtureDataset(600), cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.enableStandardOptimizations("[]")
	w := newEntryWindow(b, []Rule{{Enable: true, Type: "long", Code: code}})
	if w == nil {
		t.Fatal("expected window compiler")
	}
	w.env = env
	w.generation = 1
	for i := int64(1); i <= 3; i++ {
		env["NowTime"] = i
		w.now = i
		w.minute++
		v, err := w.run(0, p, env)
		if err != nil || v != (i > 1) {
			t.Fatalf("minute %d: %v %v", i, v, err)
		}
	}
	if !w.programs[0].checked || w.programs[0].disabled {
		t.Fatal("unexpected VM fallback")
	}
	if !reflect.DeepEqual(original, p.Bytecode) {
		t.Fatal("shared program modified")
	}
}

func TestWindowRefreshAndLazyRuleCompilation(t *testing.T) {
	d := cacheFixtureDataset(1200)
	d.StartTime = d.Bars[BarSeriesKey("BTCUSDT", "1m")][600].OpenTime
	rules := []Rule{
		{Name: "entry", Type: "long", Enable: true, Code: "let prevClose=kline_1h.Close[1]; let threshold=prevClose+3; kline_1h.Close[0]>threshold"},
		{Name: "close", Type: "close_long", Enable: true, Code: "ROI>0"},
	}
	raw, _ := json.Marshal(rules)
	cfg := DefaultRunConfig()
	cfg.TakeProfitPct = 0.1
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: string(raw)}
	want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got, err := (Engine{}).Run(context.Background(), d, s, cfg)
		if err != nil || len(got.Trades) < 2 || !reflect.DeepEqual(want, got) {
			t.Fatalf("window refresh failed: %v", err)
		}
	}
	rules[0].Code = "true"
	rules[1] = Rule{Name: "unreachable", Type: "short", Enable: true, Code: "invalid("}
	raw, _ = json.Marshal(rules)
	s.StrategyJSON = string(raw)
	if _, err := (Engine{}).Run(context.Background(), d, s, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestStandardWindowFundingAndPredicate(t *testing.T) {
	d := cacheFixtureDataset(1500)
	m := d.Bars[BarSeriesKey("BTCUSDT", "1m")]
	d.StartTime = m[600].OpenTime
	d.Funding = []Funding{{FundingTime: m[500].CloseTime, FundingRate: -0.001}, {FundingTime: m[623].CloseTime, FundingRate: 0.001}, {FundingTime: m[833].CloseTime, FundingRate: -0.001}}
	rules := []Rule{
		{Name: "live", Enable: true, Type: "long", Code: `let a=kline_1h.Close[0]; let b=a+a; let c=b+b; let rate=FundingRate.Data[0]; len(ema_1h_3.Data)>3 && rate>0 && all(kline_1h.Close[1:4],{#<a}) && c==a*4 && kline_1h.Amount[0]>0 && kline_1h.Qps[0]>0 && NowTime%3600000>300000`},
		{Name: "exit", Enable: true, Type: "close_long", Code: "ema_1h_3.Data[0]>0 && NowSymbolHigh>0 && ROI>0"}}
	raw, _ := json.Marshal(rules)
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: string(raw)}
	cfg := DefaultRunConfig()
	cfg.TakeProfitPct = 0.2
	want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (Engine{}).Run(context.Background(), d, s, cfg)
	if err != nil || len(got.Trades) == 0 || got.Trades[0].EntryTime != m[624].OpenTime || !reflect.DeepEqual(want, got) {
		t.Fatalf("funding boundary mismatch: %v, got %d trades, want %d", err, len(got.Trades), len(want.Trades))
	}
}

func TestRollingCanonicalWindow(t *testing.T) {
	d := cacheFixtureDataset(840)
	key := BarSeriesKey("BTCUSDT", "1h")
	d.Bars[key][8].High += 30
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.warmupBars = 5
	b.enableStandardOptimizations("[]")
	b.entry = newEntryWindow(b, nil)
	for _, idx := range []int{360, 420, 479, 480, 502, 540, 720, 780} {
		m := d.Bars[BarSeriesKey("BTCUSDT", "1m")][idx]
		b.overlays, err = buildIntrabarOverlays(d, m, m.CloseTime)
		if err != nil {
			t.Fatal(err)
		}
		got := b.cachedKlinePriceSeries("1h", m.CloseTime)
		want := b.klinePriceSeries("BTCUSDT", "1h", m.CloseTime, 5)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("canonical window mismatch at %d", idx)
		}
	}
}

func TestBoundExpressionsMatchExprEachMinute(t *testing.T) {
	d := cacheFixtureDataset(960)
	bars := d.Bars[BarSeriesKey("BTCUSDT", "1m")]
	d.Funding = []Funding{{FundingTime: bars[490].CloseTime, FundingRate: -0.001}, {FundingTime: bars[500].CloseTime, FundingRate: -0.001}, {FundingTime: bars[610].CloseTime, FundingRate: -0.001}, {FundingTime: bars[623].CloseTime, FundingRate: 0.003}}
	codes := []string{
		`let prices=map(kline_1h.Close[0:4], #*NowPrice); first(prices)>=last(prices) && len(prices)==4`,
		`let lows=filter(kline_1h.Low[0:6], #<NowPrice); len(lows)>0 && mean(map(lows,#*1.001))>0`,
		`NowPrice in kline_1h.Close[0:3] && (kline_1h.Close[1] ** 2)>0`,
		`len(filter(kline_1h.Close[1:4], #<0))==0 && SystemStartTime<NowTime`,
		`count(map(kline_1h.High[0:4], #*0.99), #>NowPrice)>1`,
		`let p=NowPrice; count(kline_1h.Close[0:5], p*0.98<=#)==count(kline_1h.Close[0:5], #>=p*0.98)`,
		`all(kline_1h.High[1:1], #>kline_1h.Low[NowTime%2+999]) && none(kline_1h.Low[2:2], #!=NowPrice)`,
		`any(kline_1h.Low[0:4], # > #*0.99) && one(kline_1h.High[0:1], # > 1)`,
		`let i=NowTime%3; count(ema_1h_3.Data[0:4], #>ema_1h_3.Data[i])>0 && rsi_1h_3.Data[i]>5`,
		`let i = kline_1h.Close[0]>kline_1h.Open[0]?0:2; ema_1h_3.Data[i] >= kline_1h.Close[i+1]`,
		`let i=NowTime%7; mean(kline_1h.Close[i:i+3])>median(kline_1h.Close[0:3])`,
		`let i=NowTime%3; count(kline_1h.High[0:5], #>kline_1h.Close[i])>1 && any(kline_1h.Low[1:4], #<=NowPrice)`,
		`none(kline_1h.Close[1:4], # < 0) && one(kline_1h.Close[0:1], #==NowPrice)`,
		`round(kline_1h.Close[0]) >= ceil(kline_1h.Open[0]) && int(floor(kline_1h.Close[0]))>0`,
		`IsAsc(kline_1h.Low[0:3]) || IsDesc(ema_1h_3.Data[0:4])`,
		`mean(ema_1h_3.Data)>kline_1h.Close[-1] && len(kline_1h.Close[2:])>1`,
		`atr_1h_3.Data[0]>0 && rsi_1h_3.Data[0]>30 && adx_1h_3.ADX[0]>=0 && dc_1h_3.High[0]>=NowPrice`,
		`let i = NowTime%4; mean(kline_1h.Close[2:i])>=0 && sum(kline_1h.Close[-3:])>0`,
		`mean(FundingRate.Data[0:2]) > 0`,
		`NowPrice == kline_1h.Close[0] && NowPrice > (kline_1h.High[0]+kline_1h.Low[0])/2 && kline_1h.TakerBuyRatio[0]>=0`,
		`let a=kline_1h.Close[0]; let b=a+a; let v=b+b; all(kline_1h.High[1:4],{# < a}) && v==4*a`,
		`len(FundingRate.Data)>0 && FundingRate.Data[0]>0 && kline_1h.Qps[0]>1`,
		`let a=kline_1h.Close[1]; let b=kline_1h.Open[0]; let c=mean(kline_1h.High[1:4]); max([a,b])>c && min(kline_1h.Low[1:4])<b`,
		`let s=sum(kline_1h.Amount[1:3]); let m=NowTime%3600000; s>0 && (m>1800000 ? abs(kline_1h.Close[0]-kline_1h.Open[0])>0.5 : false)`,
		`let x=float(NowTime%3600000)/3600000; x>0.2 && x<0.8 && all(kline_1h.Amount[1:5], #>0)`,
	}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			r := Rule{Type: "long", Enable: true, Code: code}
			b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
			if err != nil {
				t.Fatal(err)
			}
			ref, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
			if err != nil {
				t.Fatal(err)
			}
			b.enableStandardOptimizations(strategyJSON(r))
			b.warmupBars, ref.warmupBars = 9, 9
			b.prepareReplayBuffers()
			b.entry = newEntryWindow(b, []Rule{r})
			if b.entry == nil {
				t.Fatal("expected bound expression")
			}
			var p *vm.Program
			for i := 600; i < 840; i++ {
				if i == 669 {
					continue
				}
				bar := bars[i]
				full, _, err := ref.BuildMinuteClose(bar.CloseTime, bar, nil, 1000, DefaultRunConfig())
				if err != nil {
					t.Fatal(err)
				}
				env, _, err := b.BuildMinuteClose(bar.CloseTime, bar, nil, 1000, DefaultRunConfig())
				if err != nil {
					t.Fatal(err)
				}
				if p == nil {
					p, err = expr.Compile(code, expr.Env(full))
					if err != nil {
						t.Fatal(err)
					}
				}
				want, err := expr.Run(p, full)
				if err != nil {
					t.Fatal(err)
				}
				got, err := b.entry.run(0, p, env)
				if err != nil || got != want {
					t.Fatalf("minute %d got %v want %v error %v", i, got, want, err)
				}
			}
			if state := b.entry.programs[0]; !state.checked || state.disabled {
				t.Fatal("unexpected VM fallback")
			}
		})
	}
}

func TestEntryDecisionExpiryAndOverlayCatchup(t *testing.T) {
	d := cacheFixtureDataset(1200)
	m := d.Bars[BarSeriesKey("BTCUSDT", "1m")]
	d.StartTime = m[600].OpenTime
	d.Funding = []Funding{{FundingTime: m[500].CloseTime, FundingRate: -1}, {FundingTime: m[633].CloseTime, FundingRate: 0.001}}
	d.Intervals = append(d.Intervals, "15m")
	key := BarSeriesKey("BTCUSDT", "15m")
	for i := 0; i < len(m); i += 15 {
		d.Bars[key] = append(d.Bars[key], aggregatePartialBars("BTCUSDT", "15m", m[i].OpenTime, m[i+14].CloseTime, m[i:i+15]))
	}
	tech := `{"ema":[{"name":"hourly","enable":true,"kline_interval":"1h","period":3},{"name":"quarter","enable":true,"kline_interval":"15m","period":3}]}`
	rules := []Rule{
		{Name: "entry", Type: "long", Enable: true, Code: `FundingRate.Data[0]>0 && quarter.Data[1]>0 && hourly.Data[1]>0 && kline_1h.Amount[0]>0`},
		{Name: "exit", Type: "close_long", Enable: true, Code: `ROI>0`}}
	cfg := DefaultRunConfig()
	cfg.TakeProfitPct = 0.1
	s := StrategySnapshot{TechnologyJSON: tech, StrategyJSON: strategyJSON(rules...)}
	b, err := newHistoricalEnvironment(d, tech)
	if err != nil {
		t.Fatal(err)
	}
	b.enableStandardOptimizations(s.StrategyJSON)
	b.entry = newEntryWindow(b, rules)
	if b.entry == nil {
		t.Fatal("expected window")
	}
	for _, i := range []int{600, 615, 630, 633} {
		if i != 600 {
			prev := i - 15
			if i == 633 {
				prev = 630
			}
			b.catchUpOverlays(m[prev+1:i], m[i])
		}
		env, _, e := b.BuildMinuteClose(m[i].CloseTime, m[i], nil, 1000, cfg)
		if e != nil {
			t.Fatal(e)
		}
		want, err := buildIntrabarOverlays(d, m[i], m[i].CloseTime)
		if err != nil || !reflect.DeepEqual(want, b.minuteCloseOverlays) {
			t.Fatalf("overlay mismatch at %d: %v", i, err)
		}
		b.entry.readLive = false
		b.entry.observed = 0
		_, ok, err := evaluateWindowRules(rules, "", env, map[int]*vm.Program{}, false, b.entry, nil)
		if err != nil || ok != (i == 633) {
			t.Fatalf("signal mismatch at %d: %v", i, err)
		}
		if !ok {
			b.entry.cacheNegative()
			if b.entry.skipUntil <= m[i].CloseTime || b.entry.skipUntil > m[633].CloseTime {
				t.Fatal("invalid decision expiry")
			}
		}
	}
	want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (Engine{}).Run(context.Background(), d, s, cfg)
	if err != nil || len(got.Trades) == 0 || got.Trades[0].EntryTime != m[634].OpenTime || !reflect.DeepEqual(want, got) {
		t.Fatalf("catch-up replay mismatch: %v", err)
	}
}

func TestEntryDecisionDependencies(t *testing.T) {
	w := &entryWindow{env: map[string]any{}, expires: []int64{15, 60}, end: 15, generation: 1}
	c := windowCompiler{window: w}
	live := windowExpr{eval: func() any { w.observed |= liveMinute; return true }, live: true}
	fixed := c.memo(windowExpr{eval: func() any { w.observed |= 2; return false }})
	for _, tc := range []struct {
		expr           windowExpr
		required, want uint64
	}{
		{c.logical(live, fixed, false), 0, 60},
		{c.logical(live, fixed, false), 1, 15},
		{c.logical(fixed, live, true), 0, 0},
	} {
		w.required, w.observed, w.skipUntil = tc.required, 0, 0
		if !tc.expr.eval().(bool) {
			w.cacheNegative()
		}
		if w.skipUntil != int64(tc.want) {
			t.Fatalf("expiry %d want %d", w.skipUntil, tc.want)
		}
	}
}

func TestStandardWindowMinuteFallback(t *testing.T) {
	d := cacheFixtureDataset(1200)
	m := d.Bars[BarSeriesKey("BTCUSDT", "1m")]
	d.StartTime = m[600].OpenTime
	s := StrategySnapshot{
		TechnologyJSON: `{"boll":[{"name":"bands","enable":true,"kline_interval":"1m","period":20,"std_dev_multiplier":2}],"mfi":[{"name":"flow","enable":true,"kline_interval":"1h","period":3}]}`,
		StrategyJSON: strategyJSON(
			Rule{Enable: true, Name: "open", Type: "long", Code: "NowPrice>bands.Mid[NowTime%3] && flow.Data[1]>0"},
			Rule{Enable: true, Name: "exit", Type: "close_long", Code: "ROI>0 && bands.High[0]>0 && NowSymbolHigh>=NowPrice"}),
	}
	cfg := DefaultRunConfig()
	cfg.TakeProfitPct = 2
	want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (Engine{}).Run(context.Background(), d, s, cfg)
	if err != nil || len(got.Trades) < 2 || !reflect.DeepEqual(want, got) {
		t.Fatalf("minute strategy mismatch: trades %d/%d, error %v", len(got.Trades), len(want.Trades), err)
	}
}

func TestStandardWindowDeferredReads(t *testing.T) {
	d := cacheFixtureDataset(2200)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	rule := Rule{Type: "long", Enable: true, Code: "NowPrice > 170 && ema_1h_3.Data[1]>0 && dc_1h_3.High[1]>0"}
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.warmupBars = 9
	b.enableStandardOptimizations(strategyJSON(rule))
	b.prepareReplayBuffers()
	b.entry = newEntryWindow(b, []Rule{rule})
	compiled := map[int]*vm.Program{}
	for _, i := range []int{600, 660, 702, 780, 1200, 1260, 1800} {
		bar := bars[i]
		env, _, err := b.BuildMinuteClose(bar.CloseTime, bar, nil, 1000, DefaultRunConfig())
		if err != nil {
			t.Fatal(err)
		}
		_, ok, err := evaluateWindowRules([]Rule{rule}, "", env, compiled, false, b.entry, nil)
		if err != nil || ok != (bar.Close > 170) {
			t.Fatalf("signal %d %v %v", i, ok, err)
		}
		if i == 600 {
			continue
		}
		if b.entry.plan == nil || !b.entry.plan.active {
			t.Fatal("inactive plan")
		}
		slot := b.entry.fields[seriesField{"ema_1h_3", "Data"}]
		if (slot.pending != nil) != (!ok) {
			t.Fatalf("deferred input at %d", i)
		}
		if !ok {
			continue
		}
		ref, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
		if err != nil {
			t.Fatal(err)
		}
		ref.warmupBars = b.warmupBars
		full, _, err := ref.BuildMinuteClose(bar.CloseTime, bar, nil, 1000, DefaultRunConfig())
		if err != nil {
			t.Fatal(err)
		}
		for key, s := range b.entry.fields {
			want := reflect.ValueOf(full[key.name]).FieldByName(key.field).Interface().([]float64)
			if !reflect.DeepEqual(s.values[1:], want[1:]) {
				t.Fatalf("completed values %v at %d", key, i)
			}
		}
	}
}

func TestStandardWindowExitRefresh(t *testing.T) {
	d := cacheFixtureDataset(1800)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	rule := Rule{Type: "close_long", Enable: true, Code: `ROI>0 && Position.EntryPrice>0 && OpenStrategyHash!="" && ema_1h_3.Data[0]>0 && rsi_1h_3.Data[0]>0 && adx_1h_3.PlusDI[0]>0`}
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.enableStandardOptimizations(strategyJSON(rule))
	b.prepareReplayBuffers()
	b.exit = newRuleWindow(b, []Rule{rule}, true)
	if b.exit == nil {
		t.Fatal("missing exit plan")
	}
	compiled := map[int]*vm.Program{}
	pos := &Position{Side: "LONG", EntryPrice: 150, Quantity: 1, OpenStrategyHash: "a"}
	for _, i := range []int{600, 601, 603, 659, 660, 661, 672, 673, 721} {
		if i == 672 {
			pos = &Position{Side: "LONG", EntryPrice: 170, Quantity: 2, OpenStrategyHash: "b"}
		}
		bar := bars[i]
		env, _, e := b.BuildMinuteClose(bar.CloseTime, bar, pos, 1000, DefaultRunConfig())
		full, _, err := ref.BuildMinuteClose(bar.CloseTime, bar, pos, 1000, DefaultRunConfig())
		if err != nil || e != nil {
			t.Fatalf("env %v / %v", err, e)
		}
		_, ok, err := evaluateWindowRules([]Rule{rule}, pos.Side, env, compiled, true, b.exit, nil)
		if err != nil || ok != (bar.Close > pos.EntryPrice) || len(b.exit.updates) != 3 {
			t.Fatalf("exit at %d %v %v", i, ok, err)
		}
		for _, key := range []string{"ROI", "ema_1h_3", "rsi_1h_3", "adx_1h_3"} {
			if !reflect.DeepEqual(env[key], full[key]) {
				t.Fatalf("exit input %s at %d", key, i)
			}
		}
	}
}

func TestStandardWindowFlatEvents(t *testing.T) {
	d := cacheFixtureDataset(1200)
	key := BarSeriesKey(d.Symbol, "1m")
	bars := d.Bars[key]
	d.StartTime = bars[600].OpenTime
	d.Bars[key] = append(bars[:623:623], bars[624:]...)
	d.Funding = []Funding{{FundingTime: bars[490].CloseTime, FundingRate: -0.001}, {FundingTime: bars[500].CloseTime, FundingRate: -0.001}, {FundingTime: bars[610].CloseTime, FundingRate: 0.03}}
	s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(Rule{Type: "long", Enable: true, Code: "ema_1h_3.Data[1]<0"})}
	var calls int
	cfg := DefaultRunConfig()
	want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (Engine{}).RunWithProgress(context.Background(), d, s, cfg, func(done, total int) {
		if done != calls {
			t.Fatalf("progress %d/%d", done, total)
		}
		calls++
	})
	if err != nil || calls != len(want.Equity)+1 || !reflect.DeepEqual(want, got) {
		t.Fatalf("flat replay mismatch %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = (Engine{}).RunWithProgress(ctx, d, s, cfg, func(done, total int) {
		if done == 13 {
			cancel()
		}
	})
	if err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
}

func TestWindowProgramCacheLifetime(t *testing.T) {
	w := &entryWindow{plan: &entryPlan{active: true}, epoch: 1, generation: 1, expires: []int64{15, 60}, now: 1, nextFunding: 45}
	c := windowCompiler{window: w}
	calls := 0
	expr := c.memo(floatExpr(func() float64 { calls++; w.observed |= 2; return float64(calls) }, false))
	for _, tc := range []struct {
		now  int64
		want int
	}{{1, 1}, {15, 1}, {30, 1}, {45, 2}, {60, 3}, {61, 4}} {
		w.now = tc.now
		w.generation++
		w.observed = 0
		if tc.now == 45 {
			w.nextFunding = 100
		}
		if tc.now == 60 {
			w.expires[1] = 120
		}
		if tc.now == 61 {
			w.epoch++
		}
		if v := expr.number(); v != float64(tc.want) || w.observed != 2 {
			t.Fatalf("time %d, value %v, dependencies %x", tc.now, v, w.observed)
		}
	}
}

func TestStandardWindowPeriodicGate(t *testing.T) {
	d := cacheFixtureDataset(1440)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	d.StartTime = bars[600].OpenTime
	// The gate changes mid-candle. Funding becomes visible between ticks.
	d.Funding = []Funding{{FundingTime: bars[581].CloseTime, FundingRate: -0.1}, {FundingTime: bars[590].CloseTime, FundingRate: -0.2}, {FundingTime: bars[628].OpenTime + 500, FundingRate: 0.4}}
	for _, op := range []string{"<", ">="} {
		rule := Rule{Name: "time-entry", Type: "long", Enable: true, Code: `let ready=NowTime%1020000 ` + op + ` 180000; ready && mean(FundingRate.Data[0:2])>0 && ema_1h_3.Data[1]>0`}
		s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(rule, Rule{Name: "time-exit", Type: "close_long", Enable: true, Code: "ROI>0"})}
		cfg := DefaultRunConfig()
		cfg.TakeProfitPct = 0.2
		want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
		if err != nil {
			t.Fatal(err)
		}
		got, err := (Engine{}).Run(context.Background(), d, s, cfg)
		if err != nil || len(got.Trades) == 0 || !reflect.DeepEqual(want, got) {
			t.Fatalf("time gate %s mismatch %v", op, err)
		}
	}
}

func TestStandardWindowRollingColumns(t *testing.T) {
	bars := optimizationFixtureBars(540)
	n := 32
	p := toKLinePrice(bars[500 : 500+n])
	var columns replayColumns
	start := 500
	for i := 0; i < 80; i++ {
		delta := 1 + (i % 9)
		start -= delta
		p = columns.advance(p, delta)
		for j := 0; j <= delta; j++ {
			b := bars[start+j]
			setReplayPrice(p, j, b, klineQPSDurationSeconds(b))
		}
		if want := toKLinePrice(bars[start : start+n]); !reflect.DeepEqual(want, p) {
			t.Fatalf("column mismatch %d", i)
		}
	}
}

func TestStandardWindowPureGuardOrder(t *testing.T) {
	d := cacheFixtureDataset(900)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	b, err := newHistoricalEnvironment(d, cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	b.warmupBars = 8
	rule := Rule{Enable: true, Type: "long", Code: "let t=adx_1h_3.ADX[1]>0; t && kline_1h.Close[1]<0"}
	b.enableStandardOptimizations(strategyJSON(rule))
	b.prepareReplayBuffers()
	b.entry = newEntryWindow(b, []Rule{rule})
	vmCache := map[int]*vm.Program{}
	for _, i := range []int{600, 660, 720} {
		bar := bars[i]
		env, _, e := b.BuildMinuteClose(bar.CloseTime, bar, nil, 1000, DefaultRunConfig())
		if e != nil {
			t.Fatal(e)
		}
		_, signal, e := evaluateWindowRules([]Rule{rule}, "", env, vmCache, false, b.entry, nil)
		if e != nil || signal {
			t.Fatalf("guard %d %v", i, e)
		}
		if i > 600 && b.entry.fields[seriesField{"adx_1h_3", "ADX"}].pending == nil {
			t.Fatal("unnecessary ADX evaluation")
		}
	}
}

func TestStandardExitGate(t *testing.T) {
	b, err := newHistoricalEnvironment(cacheFixtureDataset(1200), cacheTechnologyJSON())
	if err != nil {
		t.Fatal(err)
	}
	rules := []Rule{
		{Type: "close_long", Enable: true, Code: "let a=ROI>=16 && Position.Leverage>0;let b=ROI<=-12 && ema_1h_3.Data[1]>0; a || b || ROI<=-20"},
		{Type: "close_short", Enable: true, Code: "ROI>=20 || ROI<=-9 || NowPrice>99"},
	}
	b.enableStandardOptimizations(strategyJSON(rules...))
	b.entry = newEntryWindow(b, rules)
	b.exit = newRuleWindow(b, rules, true)
	if b.entry == nil || b.exit == nil {
		t.Fatal("missing windows")
	}
	long, short := b.exit.programs[0], b.exit.programs[1]
	if long.gate != (roiBounds{12, 16}) || short.gate != (roiBounds{}) {
		t.Fatalf("bounds %+v %+v", long.gate, short.gate)
	}
	cfg := DefaultRunConfig()
	cfg.Leverage = 1
	cfg.TakeProfitPct, cfg.StopLossPct = 3, 3
	p := &Position{EntryPrice: 90, Side: "LONG", Quantity: 1}
	if b.skipExit(p, 100, 1, cfg) {
		t.Fatal("unchecked rule skipped")
	}
	long.checked, short.checked = true, true
	for _, tc := range []struct {
		entry float64
		side  string
		skip  bool
	}{
		{90, "LONG", true}, {84, "LONG", false}, {112, "LONG", false}, {110, "LONG", true}, {90, "SHORT", false},
	} {
		p.EntryPrice, p.Side = tc.entry, tc.side
		if b.skipExit(p, 100, 1, cfg) != tc.skip {
			t.Fatalf("gate %+v, ROI %v", tc, grossROI(p, 100, 1))
		}
	}
	long.disabled = true
	p.Side = "LONG"
	if b.skipExit(p, 100, 1, cfg) {
		t.Fatal("disabled rule skipped")
	}
}

func TestStandardMFIPrefix(t *testing.T) {
	d := cacheFixtureDataset(2400)
	tech := `{"mfi":[{"enable":true,"name":"flow","kline_interval":"1h","period":3}]}`
	for _, test := range []struct {
		code string
		rows int
	}{
		{"Position.Leverage>0 && flow.Data[4]>0", 5},
		{"len(flow.Data)>3 && flow.Data[2]>0", 13},
		{"flow.Data[NowTime%2]>0", 13},
	} {
		b, err := newHistoricalEnvironment(d, tech)
		if err != nil {
			t.Fatal(err)
		}
		b.warmupBars = 16
		rules := []Rule{{Type: "long", Enable: true, Code: "flow.Data[1]>=0"}, {Type: "close_long", Enable: true, Code: test.code}}
		b.enableStandardOptimizations(strategyJSON(rules...))
		b.prepareReplayBuffers()
		b.entry, b.exit = newEntryWindow(b, rules), newRuleWindow(b, rules, true)
		p := b.klinePriceSeries(d.Symbol, "1h", d.EndTime, 16)
		task := indicatorTask{group: "mfi", item: b.technology.MFI[0], price: p}
		want, err := calculateIndicatorValue(task)
		if err != nil {
			t.Fatal(err)
		}
		got, err := b.plannedValue(task)
		if err != nil {
			t.Fatal(err)
		}
		values := reflect.ValueOf(got).FieldByName("Data")
		ref := reflect.ValueOf(want).FieldByName("Data")
		if values.Len() != test.rows || !reflect.DeepEqual(values.Interface(), ref.Slice(0, test.rows).Interface()) {
			t.Fatalf("MFI prefix %s: %v vs %v", test.code, values, ref)
		}
		p.Amount[len(p.Amount)-1] = -1
		if _, err := b.plannedValue(task); err == nil {
			t.Fatal("invalid MFI tail ignored")
		}
	}
}

func TestStandardStableGuards(t *testing.T) {
	w := &entryWindow{}
	c := windowCompiler{window: w}
	var calls int
	pass := false
	test := c.predicateGroup([]windowExpr{
		{eval: func() any { calls++; w.observed |= 1; return true }},
		{eval: func() any { w.observed |= 2; return pass }},
	})
	for i := 0; i < 3; i++ {
		pass = i == 2
		w.observed = 4
		if test.eval() != pass || (!pass && w.observed != 6) || (pass && w.observed != 7) {
			t.Fatalf("dependencies: %d", w.observed)
		}
	}
	if calls != 2 {
		t.Fatalf("first term called %d times", calls)
	}
}

func TestStandardExitLazyBoundary(t *testing.T) {
	d := cacheFixtureDataset(2400)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	tech := `{"ema":[{"name":"avg","enable":true,"kline_interval":"1h","period":3}],"mfi":[{"name":"flow","enable":true,"kline_interval":"1h","period":3}]}`
	rules := []Rule{
		{Type: "close_long", Enable: true, Code: "Position.Leverage==4 && ROI>=0 && flow.Data[2]>=0 && avg.Data[1]>0"},
		{Type: "close_short", Enable: true, Code: "ROI<0 && avg.Data[2]>0"},
	}
	b, err := newHistoricalEnvironment(d, tech)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := newHistoricalEnvironment(d, tech)
	if err != nil {
		t.Fatal(err)
	}
	b.warmupBars, ref.warmupBars = 10, 10
	b.enableStandardOptimizations(strategyJSON(rules...))
	b.prepareReplayBuffers()
	b.entry, b.exit = newEntryWindow(b, rules), newRuleWindow(b, rules, true)
	cfg := DefaultRunConfig()
	cfg.Leverage = 4
	pos := &Position{Side: "LONG", EntryPrice: 140, Quantity: 1}
	cache, reference := map[int]*vm.Program{}, map[int]*vm.Program{}
	for _, i := range []int{600, 660, 678, 900, 960, 1020, 1740} {
		if i == 960 {
			pos = &Position{Side: "SHORT", EntryPrice: 130, Quantity: 2}
		}
		bar := bars[i]
		env, _, err := b.BuildMinuteClose(bar.CloseTime, bar, pos, 1000, cfg)
		if err != nil {
			t.Fatal(err)
		}
		full, _, err := ref.BuildMinuteClose(bar.CloseTime, bar, pos, 1000, cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, ok, e := evaluateWindowRules(rules, pos.Side, env, cache, true, b.exit, nil)
		_, want, err := evaluateRules(rules, pos.Side, full, reference, true)
		if e != nil || err != nil || ok != want {
			t.Fatalf("exit at %d: %v %v %v %v", i, ok, want, e, err)
		}
		if b.exit.plan == nil || b.exit.plan.active != (i != 600 && i != 960) {
			t.Fatalf("unexpected plan at %d", i)
		}
	}
}

func TestStandardDynamicBoundsErrors(t *testing.T) {
	d := cacheFixtureDataset(1260)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	d.StartTime = bars[600].OpenTime
	for _, code := range []string{
		"let i=NowTime<" + fmt.Sprint(bars[702].CloseTime) + "?1:999; let p=kline_1h.Close[i]; false && p>0",
		"let i=NowTime<" + fmt.Sprint(bars[702].CloseTime) + "?1:-999; ema_1h_3.Data[i]<0",
		"let i=NowTime<" + fmt.Sprint(bars[702].CloseTime) + "?1:999; kline_1h.Close[i]<0 && kline_1h.Close[1]<0",
	} {
		r := Rule{Name: "dynamic", Type: "long", Enable: true, Code: code}
		s := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(r)}
		_, ref := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, DefaultRunConfig())
		_, got := (Engine{}).Run(context.Background(), d, s, DefaultRunConfig())
		if ref == nil || got == nil || got.Error() != ref.Error() {
			t.Fatalf("%s: %v / %v", code, ref, got)
		}
	}
}

func TestStandardPriceCrossingAndLivePlan(t *testing.T) {
	d := cacheFixtureDataset(3600)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	d.StartTime = bars[600].OpenTime
	for _, code := range []string{
		"ema_1h_3.Data[0]>ema_1h_3.Data[1] && NowPrice>kline_1h.Close[1]+0.7 && mean(kline_1h.Amount[0:2])>=0",
		"NowPrice<kline_1h.Close[1]-10 || (NowPrice>kline_1h.Close[1]+0.9 && adx_1h_3.ADX[0]>=0)",
		"let i=NowTime%3; kline_1h.Close[i]>kline_1h.Open[i] && count(kline_1h.Close[0:i+2], #>0)>0",
	} {
		rules := []Rule{{Name: "enter", Type: "long", Enable: true, Code: code}, {Name: "exit", Type: "close_long", Enable: true, Code: "ROI>0 && Position.EntryPrice>0"}}
		cfg := DefaultRunConfig()
		cfg.TakeProfitPct = 0.3
		snap := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(rules...)}
		want, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, snap, cfg)
		if err != nil {
			t.Fatal(err)
		}
		got, err := (Engine{}).Run(context.Background(), d, snap, cfg)
		if err != nil || len(want.Trades) < 2 || !reflect.DeepEqual(want, got) {
			t.Fatalf("%s trades %d/%d: %v", code, len(got.Trades), len(want.Trades), err)
		}
	}
}

// Keep the timing fixtures executable without the local market database.
// The first 200 four-hour candles provide the same full rolling window as
// the full-history replay. Compare every output, including each minute.
func TestStandardReplayScenarios(t *testing.T) {
	d := cacheFixtureDataset(240 * 210)
	rows := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	d.StartTime = rows[240*200].OpenTime
	for interval, n := range map[string]int{"15m": 15, "4h": 240} {
		d.Intervals = append(d.Intervals, interval)
		key := BarSeriesKey(d.Symbol, interval)
		for i := 0; i+n <= len(rows); i += n {
			d.Bars[key] = append(d.Bars[key], aggregatePartialBars(d.Symbol, interval, rows[i].OpenTime, rows[i+n-1].CloseTime, rows[i:i+n]))
		}
	}
	d.DataHash = DatasetDataHash(d)
	d.DatasetSpecHash = DatasetSpecHash(d)
	for _, name := range []string{"dynamic", "predicates", "live", "series", "frequent"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/standard_1m/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var pair []json.RawMessage
			if err := json.Unmarshal(raw, &pair); err != nil || len(pair) != 2 {
				t.Fatal("invalid scenario")
			}
			s := StrategySnapshot{TechnologyJSON: string(pair[0]), StrategyJSON: string(pair[1])}
			b, err := newHistoricalEnvironment(d, s.TechnologyJSON)
			if err != nil {
				t.Fatal(err)
			}
			var rules []Rule
			if err := json.Unmarshal(pair[1], &rules); err != nil {
				t.Fatal(err)
			}
			b.enableStandardOptimizations(s.StrategyJSON)
			if newEntryWindow(b, rules) == nil || newRuleWindow(b, rules, true) == nil {
				t.Fatal("unexpected fallback")
			}
			cfg := DefaultRunConfig()
			ref, err := (Engine{disableStandardOptimizations: true}).Run(context.Background(), d, s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			got, err := (Engine{}).Run(context.Background(), d, s, cfg)
			if err != nil || !reflect.DeepEqual(ref, got) {
				t.Fatalf("result mismatch for %s: %v", name, err)
			}
		})
	}
}

func TestStandardEquityPipeline(t *testing.T) {
	// Use the same optimized rule path with and without the writer.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	d := cacheFixtureDataset(66007)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	for i := 19000; i < len(bars); i += 791 {
		d.Funding = append(d.Funding, Funding{FundingTime: bars[i].CloseTime, FundingRate: 0.001})
	}
	d.DataHash = DatasetDataHash(d)
	d.DatasetSpecHash = DatasetSpecHash(d)
	snap := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(Rule{Name: "short", Type: "short", Enable: true, Code: fmt.Sprintf("NowPrice>%g", bars[36000].Close)})}
	cfg := DefaultRunConfig()
	want, err := (Engine{}).Run(context.Background(), d, snap, cfg)
	if err != nil || len(want.Trades) != 1 || want.Trades[0].FundingPnL == 0 || want.Trades[0].ExitReason != "end_of_data" {
		t.Fatalf("invalid reference: %v, trades %v", err, want.Trades)
	}
	runtime.GOMAXPROCS(2)
	next := 0
	got, err := (Engine{}).RunWithProgress(context.Background(), d, snap, cfg, func(done, total int) {
		if done != next || total != len(bars) {
			t.Fatalf("progress %d/%d, expected %d", done, total, next)
		}
		next++
	})
	if err != nil || next != len(bars)+1 || !reflect.DeepEqual(want, got) {
		t.Fatalf("equity pipeline mismatch: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = (Engine{}).RunWithProgress(ctx, d, snap, cfg, func(done, total int) {
		if done == 41500 {
			cancel()
		}
	})
	if err != context.Canceled {
		t.Fatalf("cancellation: %v", err)
	}
}
