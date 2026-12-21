package backtest

import (
	"math"

	"go_binance_futures/feature/strategy/line"
)

// Each buffer belongs to a single indicator in one replay. Preserve the
// rolling seed and the chronological order used by the reference functions.
// Extending the previous window's Wilder average would change its seed.
type replayBuffer struct {
	share             bool
	published         int
	data, plus, minus []float64
	completed         int
	// Wilder state immediately before the forming sample.
	seed   [3]float64
	seeded bool
}

func resizeReplay(v []float64, n int) []float64 {
	if cap(v) < n {
		return make([]float64, n)
	}
	return v[:n]
}

func trueRangeAt(p *line.KLinePrice, i int) float64 {
	h, l := p.High[i], p.Low[i]
	if i+1 == len(p.Close) {
		return h - l
	}
	prev := p.Close[i+1]
	return max(h-l, math.Abs(h-prev), math.Abs(l-prev))
}

func (r *replayBuffer) calculate(t indicatorTask) (any, error) {
	r.seeded = false
	p, n, k := t.price, len(t.price.Close), t.item.Period
	if k < 1 || k >= n || len(p.High) != n || len(p.Low) != n {
		return calculateIndicatorValue(t)
	}
	out := line.ConfigData{KlineInterval: t.item.KlineInterval, Period: k}
	size := n - k + 1
	period := float64(k)
	switch t.group {
	case "mfi":
		if len(p.Amount) != n || p.Amount[n-1] < 0 {
			return calculateIndicatorValue(t)
		}
		r.plus = resizeReplay(r.plus, n-1)
		r.minus = resizeReplay(r.minus, n-1)
		r.data = resizeReplay(r.data, n-k)
		price := (p.High[0] + p.Low[0] + p.Close[0]) / 3
		var pos, neg float64
		for i := 0; i < n-1; i++ {
			if p.Amount[i] < 0 {
				return calculateIndicatorValue(t)
			}
			next := (p.High[i+1] + p.Low[i+1] + p.Close[i+1]) / 3
			r.plus[i], r.minus[i] = 0, 0
			if price > next {
				r.plus[i] = p.Amount[i]
			} else if price < next {
				r.minus[i] = p.Amount[i]
			}
			price = next
			if i < k {
				pos += r.plus[i]
				neg += r.minus[i]
				if i < k-1 {
					continue
				}
			} else {
				pos += r.plus[i] - r.plus[i-k]
				neg += r.minus[i] - r.minus[i-k]
			}
			v := 100.0
			switch {
			case pos == 0 && neg == 0:
				v = 50
			case pos == 0:
				v = 0
			case neg != 0:
				v = 100 - 100/(1+pos/neg)
			}
			r.data[i-k+1] = v
		}
		out.Data = r.data
		return out, nil
	case "supertrend", "kc":
		m := t.item.Multiplier
		if m < 0 || (t.group == "supertrend" && m == 0) {
			return calculateIndicatorValue(t)
		}
		atr := t
		atr.group = "atr"
		if _, err := r.calculate(atr); err != nil {
			return nil, err
		}
		r.plus = resizeReplay(r.plus, size)
		if t.group == "kc" {
			r.minus = resizeReplay(r.minus, size)
			ema := t
			ema.group = "ema"
			buf := replayBuffer{data: r.plus}
			if _, err := buf.calculate(ema); err != nil {
				return nil, err
			}
			for i, mid := range r.plus {
				width := m * r.data[i]
				r.data[i], r.minus[i] = mid+width, mid-width
			}
			out.High, out.Mid, out.Low, out.Multiplier = r.data, r.plus, r.minus, m
			return out, nil
		}
		for i, h := range p.High {
			if h < p.Low[i] {
				return calculateIndicatorValue(t)
			}
		}
		var upper, lower, trend float64
		for i := size - 1; i >= 0; i-- {
			if i == 1 {
				r.seed = [3]float64{r.data[i], 0, 0}
			}
			mid := (p.High[i] + p.Low[i]) / 2
			u, l := mid+m*r.data[i], mid-m*r.data[i]
			if i == size-1 {
				upper, lower, trend = u, l, -1
				if p.Close[i] >= mid {
					trend = 1
				}
			} else {
				if u < upper || p.Close[i+1] > upper {
					upper = u
				}
				if l > lower || p.Close[i+1] < lower {
					lower = l
				}
				if trend < 0 {
					if p.Close[i] > upper {
						trend = 1
					}
				} else if p.Close[i] < lower {
					trend = -1
				}
			}
			if i == 1 {
				r.seed[1], r.seed[2] = upper, lower
				r.seeded = true
			}
			r.data[i] = upper
			if trend > 0 {
				r.data[i] = lower
			}
			r.plus[i] = trend
		}
		return line.SupertrendConfigData{KlineInterval: t.item.KlineInterval, Period: k, Multiplier: m, Data: r.data, Trend: r.plus}, nil
	case "atr", "ema":
		r.data = resizeReplay(r.data, size)
		var v float64
		if t.group == "atr" {
			for i := n - 1; i >= size-1; i-- {
				v += trueRangeAt(&p, i)
			}
			v /= period
			r.data[size-1] = v
			for i := size - 2; i >= 0; i-- {
				v = (v*float64(k-1) + trueRangeAt(&p, i)) / period
				r.data[i] = v
			}
		} else {
			for i := n - 1; i >= size-1; i-- {
				v += p.Close[i]
			}
			v /= period
			r.data[size-1] = v
			alpha := 2 / (period + 1)
			for i := size - 2; i >= 0; i-- {
				// Round the price term first, as in the reference EMA on ARM64.
				v = float64(alpha*p.Close[i]) + (1-alpha)*v
				r.data[i] = v
			}
		}
		out.Data = r.data
		return out, nil
	case "rsi":
		r.data = resizeReplay(r.data, n-k)
		var g, l float64
		for i := n - 2; i >= 0; i-- {
			diff := p.Close[i] - p.Close[i+1]
			var up, down float64
			if diff > 0 {
				up = diff
			} else {
				down = math.Abs(diff)
			}
			if i >= n-k-1 {
				g += up
				l += down
				if i > n-k-1 {
					continue
				}
				g /= period
				l /= period
			} else {
				g = (g*float64(k-1) + up) / period
				l = (l*float64(k-1) + down) / period
			}
			if i == 1 {
				r.seed = [3]float64{g, l}
				r.seeded = true
			}
			r.data[i] = rsiValue(g, l)
		}
		out.Data = r.data
		return out, nil
	case "adx":
		if k > n/2 {
			return calculateIndicatorValue(t)
		}
		return r.adx(p, t.item.KlineInterval, k), nil
	}
	return calculateIndicatorValue(t)
}

func (r *replayBuffer) adx(p line.KLinePrice, interval string, k int) line.ADXConfigData {
	n := len(p.Close)
	period := float64(k)
	size := n - 2*k + 1
	r.data = resizeReplay(r.data, size)
	r.plus = resizeReplay(r.plus, size)
	r.minus = resizeReplay(r.minus, size)
	var tr, pos, neg, adx float64
	for i := n - 2; i >= 0; i-- {
		up, down := p.High[i]-p.High[i+1], p.Low[i+1]-p.Low[i]
		var plus, minus float64
		if up > down && up > 0 {
			plus = up
		} else if down > up && down > 0 {
			minus = down
		}
		v := trueRangeAt(&p, i)
		if i >= n-1-k {
			tr += v
			pos += plus
			neg += minus
			if i > n-1-k {
				continue
			}
			tr /= period
			pos /= period
			neg /= period
		} else {
			tr = (tr*float64(k-1) + v) / period
			pos = (pos*float64(k-1) + plus) / period
			neg = (neg*float64(k-1) + minus) / period
		}
		var a, b, dx float64
		if tr != 0 {
			a = 100 * pos / tr
			b = 100 * neg / tr
			if sum := a + b; sum > 0 {
				dx = 100 * math.Abs(a-b) / sum
			}
		}
		if i >= size-1 {
			adx += dx
			if i > size-1 {
				continue
			}
			adx /= period
		} else {
			adx = (adx*float64(k-1) + dx) / period
		}
		if i == 1 {
			r.seed = [3]float64{tr, pos, neg}
			r.seeded = true
		}
		r.data[i], r.plus[i], r.minus[i] = adx, a, b
	}
	return line.ADXConfigData{KlineInterval: interval, Period: k, ADX: r.data, PlusDI: r.plus, MinusDI: r.minus}
}

// Allocate the lookup table before any indicator workers start. No worker
// mutates the map, and duplicate names stay on the original path.
// Unique indicator names have one writer per task batch. Allocate the
// calculation workspace only when an indicator actually runs.
type replayBufferSlot struct{ buf *replayBuffer }

func (b *historicalEnvironment) prepareReplayBuffers() {
	var buffers map[string]*replayBufferSlot
	if b.scratch != nil {
		buffers = b.scratch.buffers
	} else {
		buffers = make(map[string]*replayBufferSlot)
	}
	for _, g := range b.indicatorGroupsCache {
		for _, item := range g.items {
			if !item.Enable {
				continue
			}
			if _, exists := buffers[item.Name]; exists {
				buffers[item.Name] = nil
				continue
			}
			switch g.name {
			case "atr", "ema", "rsi", "adx", "boll", "donchian", "mfi", "supertrend", "kc":
				if s := b.scratch; s != nil {
					s.slots = append(s.slots, replayBufferSlot{})
					buffers[item.Name] = &s.slots[len(s.slots)-1]
				} else {
					buffers[item.Name] = &replayBufferSlot{}
				}
			default:
				buffers[item.Name] = nil
			}
		}
	}
	b.replayBuffers = buffers
}

func (b *historicalEnvironment) replayIndicator(t indicatorTask) (any, error) {
	if slot := b.replayBuffers[t.item.Name]; slot != nil {
		if slot.buf == nil {
			slot.buf = &replayBuffer{share: b.adaptiveOptimized}
			b.scratch.reserveIndicator(slot.buf, t)
		}
		buf := slot.buf
		if (t.group == "boll" || t.group == "donchian") && t.windowStart > 0 {
			if entry, ok := b.klinePriceCache[t.item.KlineInterval]; ok && entry.windowStart == t.windowStart {
				return buf.bands(t, entry.completed)
			}
		}
		return buf.series(t)
	}
	return calculateIndicatorValue(t)
}

func bandAt(prices []float64, period int, multiplier float64) (float64, float64, float64) {
	sum := 0.0
	for i := period - 1; i >= 0; i-- {
		sum += prices[i]
	}
	middle := sum / float64(period)
	sumOfSquares := 0.0
	for i := period - 1; i >= 0; i-- {
		deviation := prices[i] - middle
		sumOfSquares += deviation * deviation
	}
	standardDeviation := math.Sqrt(sumOfSquares / float64(period))

	return middle + multiplier*standardDeviation, middle, middle - multiplier*standardDeviation
}

// A band depends only on its own fixed-length price span. Completed rows
// come from the immutable dataset. Never promote the old forming row.
func (r *replayBuffer) bands(t indicatorTask, completed int) (any, error) {
	item := t.item
	k, m := item.Period, item.StdDevMultiplier
	n := len(t.price.Close) - k + 1
	if k < 1 || n < 1 || m < 0 {
		return calculateIndicatorValue(t)
	}
	if t.group == "donchian" {
		if len(t.price.High) != len(t.price.Close) || len(t.price.Low) != len(t.price.Close) {
			return calculateIndicatorValue(t)
		}
		for i, h := range t.price.High {
			if h < t.price.Low[i] {
				return calculateIndicatorValue(t)
			}
		}
	}
	count := n
	if delta := completed - r.completed; n == len(r.data) && delta >= 0 && delta < n-1 {
		count = delta + 1
		for _, v := range [][]float64{r.plus, r.data, r.minus} {
			copy(v[count:], v[1:])
		}
	}
	r.completed = completed
	r.plus = resizeReplay(r.plus, n)
	r.data = resizeReplay(r.data, n)
	r.minus = resizeReplay(r.minus, n)
	for i := 0; i < count; i++ {
		if t.group == "donchian" {
			hi, lo := t.price.High[i], t.price.Low[i]
			for j := i + 1; j < i+k; j++ {
				if v := t.price.High[j]; v > hi {
					hi = v
				}
				if v := t.price.Low[j]; v < lo {
					lo = v
				}
			}
			r.plus[i], r.data[i], r.minus[i] = hi, (hi+lo)/2, lo
		} else {
			r.plus[i], r.data[i], r.minus[i] = bandAt(t.price.Close[i:], k, m)
		}
	}
	if t.group == "donchian" {
		m = 0
	}
	return line.ConfigData{KlineInterval: item.KlineInterval, Period: k, StdDevMultiplier: m, High: r.plus, Mid: r.data, Low: r.minus}, nil
}
