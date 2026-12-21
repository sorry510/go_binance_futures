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
	env     map[string]any
}

type entryFrame struct {
	interval    string
	columns     []priceColumn
	indicators  []*plannedIndicator
	checkRange  bool
	checkAmount bool
	validated   int
	unused      bool
	forming     bool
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
	scratch   *replayScratch
	task      indicatorTask
	buffer    replayBuffer
	completed int
	bandRows  int
	slots     []*seriesBinding
	value     any
	eager     bool
	live      *historicalEnvironment
	update    func(line.KLinePrice)
	asOf      int64
	ema       cachedCurrentEMA
	rsi       cachedCurrentRSI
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
	if x.live != nil && x.value != nil {
		if x.asOf != x.live.minuteCloseCurrentAsOf {
			x.update(x.task.price)
			x.asOf = x.live.minuteCloseCurrentAsOf
		}
		return true
	}
	if x.value == nil {
		if x.live == nil {
			x.scratch.reserveIndicator(&x.buffer, x.task)
		}
		var v any
		var err error
		if x.live != nil {
			if x.task.group == "ema" || x.task.group == "rsi" {
				return x.loadMovingAverage()
			}
			v, err = x.live.currentIndicator(x.task)
			if err == nil {
				x.update = x.live.currentUpdate(x.task, v)
				if x.update == nil {
					return false
				}
				x.asOf = x.live.minuteCloseCurrentAsOf
			}
		} else if x.task.group == "boll" || x.task.group == "donchian" {
			task := x.task
			// Independent windows need only the furthest statically read
			// band plus its lookback. refreshPlan validates the full range.
			if x.bandRows > 0 {
				end := x.bandRows + task.item.Period - 1
				p := &task.price
				if end > 0 && end < len(p.Close) && len(p.High) == len(p.Close) && len(p.Low) == len(p.Close) {
					p.Close, p.Low, p.High = p.Close[:end], p.Low[:end], p.High[:end]
				}
			}
			v, err = x.buffer.bands(task, x.completed)
		} else {
			v, err = x.buffer.series(x.task)
		}
		if err != nil {
			return false
		}
		x.value = v
	}
	for _, s := range x.slots {
		s.values = reflect.ValueOf(x.value).FieldByIndex(s.index).Interface().([]float64)
		if !s.current || x.live == nil {
			s.pending = nil
		}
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
			x := &plannedIndicator{buffer: replayBuffer{share: b.adaptiveOptimized}, task: indicatorTask{group: g.name, item: item}}
			switch g.name {
			case "ma", "ema", "rsi", "adx", "atr", "boll", "kc":
			case "donchian", "supertrend":
				f.checkRange = true
			case "mfi", "roc":
				// Preserve data-dependent errors and the cached MFI seed.
				if g.name == "mfi" && !b.indicatorCacheable[item.Name] {
					return nil
				}
				if g.name == "mfi" && b.unreadMFI(item.Name) {
					f.checkAmount = true
					continue
				}
				x.eager = true
			default:
				return nil
			}
			for key, slot := range w.fields {
				if key.name == item.Name {
					x.slots = append(x.slots, slot)
					if slot.current {
						x.live = b
						f.forming = true
						x.eager = false
					}
				}
			}
			if b.adaptiveOptimized && !w.closing && x.live == nil && (g.name == "boll" || g.name == "donchian") {
				for _, slot := range x.slots {
					if slot.full {
						x.bandRows = 0
						break
					}
					x.bandRows = max(x.bandRows, slot.required)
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
			if slot.current && key.field != "Close" && key.field != "Open" {
				f.forming = true
			}
		}
		f.unused = len(f.columns) == 0 && len(f.indicators) == 0 && !f.checkRange && !f.checkAmount && w.required&(1<<i) == 0
	}
	return plan
}

// Reuse only the typed bindings after a position change. The price
// buffers may have been advanced by the other window; rebind every frame
// and invalidate all expression caches before evaluating any rule.
func (w *entryWindow) resumePlan(b *historicalEnvironment, asOf int64) bool {
	p := w.plan
	if w.env != nil || p == nil || p.env == nil || w.rebuild || asOf <= w.now {
		return false
	}
	w.env = p.env
	w.now, w.timer = asOf, 0
	w.epoch++
	w.minute++
	p.active = false
	if !w.refreshPlan(b, asOf) {
		w.env = nil
		p.env = nil
		return false
	}
	return true
}

func (w *entryWindow) refreshPlan(b *historicalEnvironment, asOf int64) bool {
	p := w.plan
	if p == nil || w.env == nil {
		return false
	}
	if !p.active {
		if w.closing {
			for _, s := range w.sidePrograms(w.position.Side) {
				if !s.checked || s.disabled {
					return false
				}
			}
		} else {
			for _, s := range w.programs {
				if !s.checked || s.disabled {
					return false
				}
			}
		}
	}
	w.generation++
	w.end = 0
	for i, key := range w.keys {
		if p.frames[i].unused {
			continue
		}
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
			completed := b.klinePriceCache[f.interval].completed
			// Completed rows are immutable. Only the newly published
			// prefix and the forming sample require validation.
			count := len(price.Close)
			if completed >= f.validated && f.validated > 0 {
				count = min(count, completed-f.validated+1)
			}
			if f.checkRange {
				for j, h := range price.High[:count] {
					if h < price.Low[j] {
						return false
					}
				}
			}
			if f.checkAmount {
				for _, amount := range price.Amount[:count] {
					if amount < 0 {
						return false
					}
				}
			}
			f.validated = completed
			w.starts[i] = bar.OpenTime
			w.expires[i] = bar.OpenTime + b.intervalMillis[f.interval]
			w.prices[i] = price
			for _, c := range f.columns {
				c.slot.values = c.selectColumn(price)
			}
			for _, x := range f.indicators {
				x.scratch = b.scratch
				x.task.price = price
				x.task.windowStart = bar.OpenTime
				x.completed = completed
				x.value = nil
				if x.eager {
					name := x.task.item.Name
					cached := b.indicatorCache[name]
					if cached.windowStart != bar.OpenTime {
						v, err := b.plannedValue(x.task)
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
	w.updates = w.updates[:0]
	p.active = true
	p.env = w.env
	return true
}

// Reconstruct VM inputs if a bound expression leaves the scalar subset.
func (w *entryWindow) materialize() {
	if w.plan == nil || !w.plan.active {
		return
	}
	for i, f := range w.plan.frames {
		if f.unused {
			continue
		}
		w.env["kline_"+f.interval] = w.prices[i]
		for _, x := range f.indicators {
			if x.bandRows > 0 {
				x.bandRows = 0
				x.value = nil
			}
			if x.load() {
				w.env[x.task.item.Name] = x.value
			}
		}
	}
	w.plan = nil
	w.rebuild = true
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

// MFI accumulates from newest to oldest. A prefix of N outputs needs
// exactly N+period inputs, in the same order as the full calculation.
// Only shrink the cache if both rule sets have statically bounded reads.
// Validate the unused tail too, since negative amounts are errors.
func (b *historicalEnvironment) plannedValue(task indicatorTask) (any, error) {
	p := task.price
	if task.group != "mfi" || b.entry == nil || task.item.Period < 1 {
		return b.replayIndicator(task)
	}
	rows := 1
	if b.exit == nil {
		if !b.adaptiveOptimized || b.bindings == nil || b.bindings.mfiRows[task.item.Name] == 0 {
			return b.replayIndicator(task)
		}
		rows = b.bindings.mfiRows[task.item.Name]
	} else {
		for _, w := range []*entryWindow{b.entry, b.exit} {
			if slot := w.fields[seriesField{task.item.Name, "Data"}]; slot != nil {
				if slot.full {
					return b.replayIndicator(task)
				}
				rows = max(rows, slot.required)
			}
		}
	}
	end := rows + task.item.Period
	if end > rows && end < len(p.Close) && len(p.Amount) == len(p.Close) && len(p.High) == len(p.Close) && len(p.Low) == len(p.Close) {
		for _, amount := range p.Amount[end:] {
			if amount < 0 {
				return b.replayIndicator(task)
			}
		}
		p.High, p.Low, p.Close, p.Amount = p.High[:end], p.Low[:end], p.Close[:end], p.Amount[:end]
		task.price = p
	}
	return b.replayIndicator(task)
}

// Only fully bound rule sets can prove that no code observes the MFI seed.
func (b *historicalEnvironment) unreadMFI(name string) bool {
	key := seriesField{name, "Data"}
	return b.entry != nil && b.exit != nil && b.entry.fields[key] == nil && b.exit.fields[key] == nil
}

// Keep the seed and its update method local to this plan. Rebuild the
// exact full history at a new window so dynamic reads and VM fallback
// see the same series as static reads.
func (x *plannedIndicator) loadMovingAverage() bool {
	v, err := x.buffer.series(x.task)
	data, ok := v.(line.ConfigData)
	if err != nil || !ok || len(data.Data) < 2 {
		return false
	}
	if x.task.group == "ema" {
		x.ema = cachedCurrentEMA{period: x.task.item.Period, value: data}
		if x.update == nil {
			x.update = x.ema.update
		}
	} else {
		if !x.buffer.seeded {
			return false
		}
		x.rsi = cachedCurrentRSI{period: x.task.item.Period, value: data, previousClose: x.task.price.Close[1], avgGain: x.buffer.seed[0], avgLoss: x.buffer.seed[1]}
		if x.update == nil {
			x.update = x.rsi.update
		}
	}
	x.value = v
	x.asOf = x.live.minuteCloseCurrentAsOf
	for _, s := range x.slots {
		s.values = data.Data
	}
	return true
}
