package backtest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestAdaptiveQuietSpanFundingAndFinalMark(t *testing.T) {
	d := cacheFixtureDataset(4800)
	bars := d.Bars[BarSeriesKey(d.Symbol, "1m")]
	d.StartTime, d.EndTime = bars[4200].CloseTime, bars[4330].CloseTime
	for i := 4200; i <= 4330; i++ {
		b := &bars[i]
		b.Open, b.High, b.Low, b.Close = 100, 101, 99, 100+float64(i%3)/4
	}
	d.Funding = []Funding{{FundingTime: bars[4233].OpenTime + 250, FundingRate: .001, MarkPrice: 100}, {FundingTime: bars[4264].CloseTime, FundingRate: -.002}}
	d.DatasetSpecHash, d.DataHash = DatasetSpecHash(d), DatasetDataHash(d)
	strategy := StrategySnapshot{TechnologyJSON: cacheTechnologyJSON(), StrategyJSON: strategyJSON(
		Rule{Name: "open", Enable: true, Type: "long", Code: "kline_1h.Close[1] > 0"},
		Rule{Name: "close", Enable: true, Type: "close_long", Code: "ROI >= 8 || ROI <= -6"})}
	cfg := RunConfig{InitialEquity: 1000, PositionSizePct: 1, Leverage: 2, TakeProfitPct: 8, StopLossPct: 6}
	run := func(disable bool) Result {
		calls := 0
		r, err := (Engine{disableAdaptiveOptimizations: disable}).RunWithResolution(context.Background(), d, strategy, cfg, ResolutionModeAdaptive, func(i, n int) {
			if i != calls {
				t.Fatalf("progress %d, want %d", i, calls)
			}
			calls++
		})
		if err != nil || len(r.Trades) != 1 || len(r.Equity) != 131 || calls != 132 {
			t.Fatalf("calls=%d trades=%d points=%d err=%v", calls, len(r.Trades), len(r.Equity), err)
		}
		return r
	}
	if !reflect.DeepEqual(run(false), run(true)) {
		t.Fatal("span changed execution, funding or equity")
	}
}

func TestAdaptiveEvidencePrefixOrder(t *testing.T) {
	for _, size := range []int{8191, 8192, 30999} {
		rows := make([]string, size)
		for i := range rows {
			rows[i] = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(i%8100))))
		}
		for _, fallback := range []bool{false, true} {
			if fallback {
				rows[0] = ""
				rows[2] = " irregular "
				rows[3] = strings.Repeat("f", 9000)
			}
			want := append([]string(nil), rows...)
			for i, v := range want {
				want[i] = strings.TrimSpace(v)
			}
			sort.Strings(want)
			h := sha256.New()
			fmt.Fprint(h, "base:sample\n")
			last := ""
			for _, s := range want {
				if s != last {
					fmt.Fprintf(h, "evidence:%s\n", s)
					last = s
				}
			}
			if mergeEvidenceHashes("sample", rows) != fmt.Sprintf("%x", h.Sum(nil)) || !reflect.DeepEqual(rows, want) {
				t.Fatalf("order changed size=%d fallback=%v", size, fallback)
			}
		}
	}
}
