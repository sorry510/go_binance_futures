package backtest

import (
	"math/bits"
	"reflect"

	"go_binance_futures/feature/strategy/line"
)

// A plan is installed only after an ordinary environment has established
// field types, validated parameters, and produced full-length windows.
// The VM remains authoritative for first use, invalid data and fallback.
type entryPlan struct {
	frames  []entryFrame
	funding *seriesBinding
	active  bool
}

type entryFrame struct {
	interval   string
	columns    []priceColumn
	indicators []*plannedIndicator
	checkRange bool
}

type priceColumn struct {
	slot         *seriesBinding
	selectColumn func(line.KLinePrice) []float64
}

func priceSelector(field string) func(line.KLinePrice) []float64 {
	switch field {
	case "Open":
		return func(p line.KLinePrice) []float64 { return p.Open }
	case "Close":
		return func(p line.KLinePrice) []float64 { return p.Close }
	case "High":
		return func(p line.KLinePrice) []float64 { return p.High }
	case "Low":
		return func(p line.KLinePrice) []float64 { return p.Low }
	case "Amount":
		return func(p line.KLinePrice) []float64 { return p.Amount }
	case "Qps":
		return func(p line.KLinePrice) []float64 { return p.Qps }
	case "TakerBuyAmount":
		return func(p line.KLinePrice) []float64 { return p.TakerBuyAmount }
	case "TakerBuyRatio":
		return func(p line.KLinePrice) []float64 { return p.TakerBuyRatio }
	}
	return nil
}

type plannedIndicator struct {
	task      indicatorTask
	buffer    replayBuffer
	completed int
	slots     []*seriesBinding
	value     any
	eager     bool
}

func (s *seriesBinding) series() []float64 {
	if x := s.pending; x != nil {
		if !x.load() {
			panic("invalid deferred indicator")
		}
	}
	return s.values
}

func (x *plannedIndicator) load() bool {
	if x.value == nil {
		var v any
		var err error
		if x.task.group == "boll" || x.task.group == "donchian" {
			v, err = x.buffer.bands(x.task, x.completed)
		} else {
			v, err = x.buffer.calculate(x.task)
		}
		if err != nil {
			return false
		}
		x.value = v
	}
	for _, s := range x.slots {
		s.values = reflect.ValueOf(x.value).FieldByIndex(s.index).Interface().([]float64)
		s.pending = nil
	}
	return true
}

func (w *entryWindow) compilePlan(b *historicalEnvironment) *entryPlan {
	if b.replayBuffers == nil || len(w.programs) == 0 {
		return nil
	}
	for _, p := range w.prices {
		if len(p.Close) != b.warmupBars {
			return nil
		}
	}
	plan := &entryPlan{frames: make([]entryFrame, len(w.keys)), funding: w.fields[seriesField{"FundingRate", "Data"}]}
	for _, g := range b.indicatorGroupsCache {
		for _, item := range g.items {
			if !item.Enable {
				continue
			}
			f := &plan.frames[bits.TrailingZeros64(w.sources[item.Name])]
			f.interval = item.KlineInterval
			x := &plannedIndicator{task: indicatorTask{group: g.name, item: item}}
			switch g.name {
			case "ma", "ema", "rsi", "adx", "atr", "boll", "kc":
			case "donchian", "supertrend":
				f.checkRange = true
			case "mfi", "roc":
				// Preserve data-dependent errors and the cached MFI seed.
				if g.name == "mfi" && !b.indicatorCacheable[item.Name] {
					return nil
				}
				x.eager = true
			default:
				return nil
			}
			for key, slot := range w.fields {
				if key.name == item.Name {
					x.slots = append(x.slots, slot)
				}
			}
			if x.eager || len(x.slots) > 0 {
				f.indicators = append(f.indicators, x)
			}
		}
	}
	for i := range plan.frames {
		f := &plan.frames[i]
		for key, slot := range w.fields {
			if key.name != "kline_"+f.interval {
				continue
			}
			selector := priceSelector(key.field)
			if selector == nil {
				return nil
			}
			f.columns = append(f.columns, priceColumn{slot, selector})
		}
	}
	return plan
}

func (w *entryWindow) refreshPlan(b *historicalEnvironment, asOf int64) bool {
	p := w.plan
	if p == nil || w.env == nil {
		return false
	}
	if !p.active {
		for _, s := range w.programs {
			if !s.checked || s.disabled {
				return false
			}
		}
	}
	w.generation++
	w.end = 0
	for i, key := range w.keys {
		bar := b.minuteCloseOverlays[key]
		if bar.OpenTime <= 0 {
			return false
		}
		f := &p.frames[i]
		if !p.active || w.starts[i] != bar.OpenTime {
			price := b.cachedKlinePriceSeries(f.interval, asOf)
			if len(price.Close) != b.warmupBars {
				return false
			}
			if f.checkRange {
				for j, h := range price.High {
					if h < price.Low[j] {
						return false
					}
				}
			}
			w.starts[i] = bar.OpenTime
			w.expires[i] = bar.OpenTime + b.intervalMillis[f.interval]
			w.prices[i] = price
			for _, c := range f.columns {
				c.slot.values = c.selectColumn(price)
			}
			for _, x := range f.indicators {
				x.task.price = price
				x.completed = b.klinePriceCache[f.interval].completed
				x.value = nil
				if x.eager {
					name := x.task.item.Name
					cached := b.indicatorCache[name]
					if cached.windowStart != bar.OpenTime {
						v, err := b.replayIndicator(x.task)
						if err != nil {
							return false
						}
						cached = cachedIndicatorValue{windowStart: bar.OpenTime, value: v}
						b.indicatorCache[name] = cached
					}
					x.value = cached.value
				}
				for _, slot := range x.slots {
					slot.pending = x
				}
			}
		} else {
			setReplayPrice(w.prices[i], 0, bar, b.cachedKlineQPSDurationSeconds(bar))
		}
		if w.end == 0 || w.expires[i] < w.end {
			w.end = w.expires[i]
		}
	}
	if p.funding != nil && w.nextFunding != 0 && asOf >= w.nextFunding {
		rates := b.fundingRateData(asOf, 16)
		w.env["FundingRate"] = rates
		p.funding.values = rates.Data
		if len(rates.Data) < p.funding.required {
			return false
		}
		w.setFundingExpiry(b)
	}
	if w.clock {
		w.env["NowTime"] = asOf
	}
	if w.price {
		w.env["NowPrice"] = b.minuteCloseCurrentBar.Close
	}
	p.active = true
	return true
}

// Reconstruct VM inputs if a bound expression leaves the scalar subset.
func (w *entryWindow) materialize() {
	if w.plan == nil || !w.plan.active {
		return
	}
	for i, f := range w.plan.frames {
		w.env["kline_"+f.interval] = w.prices[i]
		for _, x := range f.indicators {
			if x.load() {
				w.env[x.task.item.Name] = x.value
			}
		}
	}
	w.plan = nil
}

// Each column has a spare prefix. Advance the view instead of moving all
// historical values on every tick. Compact once the prefix is exhausted.
type replayColumns struct {
	data []float64
	head int
}

func (c *replayColumns) advance(prev line.KLinePrice, delta int) line.KLinePrice {
	n := len(prev.Close)
	if c.data == nil {
		c.data = make([]float64, 16*n)
	}
	compact := c.head < delta
	if compact {
		c.head = n
	}
	c.head -= delta
	next := func(column int, old []float64) []float64 {
		offset := 2*n*column + c.head
		v := c.data[offset : offset+n : offset+n]
		if compact {
			copy(v[delta+1:], old[1:])
		}
		return v
	}
	return line.KLinePrice{Open: next(0, prev.Open), High: next(1, prev.High), Low: next(2, prev.Low), Close: next(3, prev.Close), Amount: next(4, prev.Amount), Qps: next(5, prev.Qps), TakerBuyAmount: next(6, prev.TakerBuyAmount), TakerBuyRatio: next(7, prev.TakerBuyRatio)}
}
