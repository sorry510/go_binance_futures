package backtest

import (
	"math"
	"sync/atomic"

	"go_binance_futures/feature/strategy/line"
)

// Each slot holds one immutable completed series and its exact input
// window. The forming bar is never part of a shared result. Verify every
// relevant input bit, even if the caller reuses a dataset ID or timestamp.
type historySeries struct {
	group, interval                     string
	start                               int64
	period                              int
	multiplier                          float64
	close, high, low, data, plus, minus []float64
	seed                                [3]float64
}

var historySlots [1024]atomic.Pointer[historySeries]

func historySlot(t indicatorTask) *atomic.Pointer[historySeries] {
	n := uint64(t.windowStart/60000)*0x9e3779b97f4a7c15 ^ uint64(t.item.Period)*0xd6e8feb86659fd93
	for i := 0; i < len(t.group); i++ {
		n = (n ^ uint64(t.group[i])) * 1099511628211
	}
	for i := range len(t.item.KlineInterval) {
		n = (n ^ uint64(t.item.KlineInterval[i])) * 1099511628211
	}
	return &historySlots[n>>54]
}

func equalHistory(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i, x := range a {
		if math.Float64bits(x) != math.Float64bits(b[i]) {
			return false
		}
	}
	return true
}

func (s *historySeries) matches(t indicatorTask) bool {
	p := t.price
	return s != nil && s.group == t.group && s.interval == t.item.KlineInterval && s.period == t.item.Period && s.start == t.windowStart &&
		(t.group != "supertrend" || math.Float64bits(s.multiplier) == math.Float64bits(t.item.Multiplier)) &&
		equalHistory(s.close, p.Close[1:]) && (t.group != "adx" && t.group != "atr" && t.group != "supertrend" || equalHistory(s.high, p.High[1:]) && equalHistory(s.low, p.Low[1:]))
}

func (r *replayBuffer) series(t indicatorTask) (any, error) {
	p, n, k := t.price, len(t.price.Close), t.item.Period
	if !r.share || t.windowStart <= 0 || n > 512 || k < 1 || k >= n-1 || len(p.High) != n || len(p.Low) != n {
		return r.calculate(t)
	}
	switch t.group {
	case "ema", "rsi", "atr":
	case "supertrend":
		if !(t.item.Multiplier > 0) || p.High[0] < p.Low[0] {
			return r.calculate(t)
		}
	case "adx":
		if k > (n-1)/2 {
			return r.calculate(t)
		}
	default:
		return r.calculate(t)
	}
	slot := historySlot(t)
	if s := slot.Load(); s.matches(t) {
		r.data = resizeReplay(r.data, len(s.data)+1)
		copy(r.data[1:], s.data)
		r.seed, r.seeded = s.seed, t.group == "rsi" || t.group == "adx" || t.group == "supertrend"
		v := line.ConfigData{Period: k, KlineInterval: t.item.KlineInterval, Data: r.data}
		switch t.group {
		case "supertrend":
			r.plus = resizeReplay(r.plus, len(r.data))
			copy(r.plus[1:], s.plus)
			a := cachedCurrentSupertrend{period: k, multiplier: s.multiplier, previousClose: p.Close[1], previousATR: s.seed[0], previousFinalUpper: s.seed[1], previousFinalLower: s.seed[2], previousTrend: r.plus[1], value: line.SupertrendConfigData{Period: k, KlineInterval: s.interval, Multiplier: s.multiplier, Data: r.data, Trend: r.plus}}
			a.update(p)
			return a.value, nil
		case "adx":
			r.plus = resizeReplay(r.plus, len(r.data))
			r.minus = resizeReplay(r.minus, len(r.data))
			copy(r.plus[1:], s.plus)
			copy(r.minus[1:], s.minus)
			a := cachedCurrentADX{period: k, previousHigh: p.High[1], previousLow: p.Low[1], previousClose: p.Close[1], previousADX: r.data[1], smoothedTR: s.seed[0], smoothedPlusDM: s.seed[1], smoothedMinusDM: s.seed[2], value: line.ADXConfigData{Period: k, KlineInterval: s.interval, ADX: r.data, PlusDI: r.plus, MinusDI: r.minus}}
			a.update(p)
			return a.value, nil
		case "rsi":
			a := cachedCurrentRSI{period: k, previousClose: p.Close[1], avgGain: s.seed[0], avgLoss: s.seed[1], value: v}
			a.update(p)
		case "ema":
			a := cachedCurrentEMA{period: k, value: v}
			a.update(p)
		case "atr":
			r.data[0] = (r.data[1]*float64(k-1) + trueRangeAt(&p, 0)) / float64(k)
		}
		return v, nil
	}
	v, err := r.calculate(t)
	if err != nil || len(r.data) < 2 || (t.group == "supertrend" && !r.seeded) {
		return v, err
	}
	// Keep publication bounded on long, one-off scans.
	if r.published >= 128 {
		return v, nil
	}
	r.published++
	width := 2
	if t.group == "atr" {
		width = 4
	} else if t.group == "adx" {
		width = 6
	} else if t.group == "supertrend" {
		width = 5
	}
	buf := make([]float64, width*(n-1))
	save := func(a []float64) []float64 {
		l := len(a) - 1
		v := buf[:l:l]
		copy(v, a[1:])
		buf = buf[l:]
		return v
	}
	s := &historySeries{group: t.group, interval: t.item.KlineInterval, start: t.windowStart, period: k, seed: r.seed, multiplier: t.item.Multiplier, close: save(p.Close), data: save(r.data)}
	if t.group == "atr" || t.group == "adx" || t.group == "supertrend" {
		s.high = save(p.High)
		s.low = save(p.Low)
	}
	if t.group == "adx" || t.group == "supertrend" {
		s.plus = save(r.plus)
	}
	if t.group == "adx" {
		s.minus = save(r.minus)
	}
	slot.Store(s)
	return v, nil
}
