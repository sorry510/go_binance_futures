package backtest

import (
	"context"
	"sync/atomic"

	"go_binance_futures/feature/strategy/line"
)

// Each borrower owns its maps until the entire replay (including entry
// cleanup) has finished. Never share a dataset, result or live binding.
type replayScratch struct {
	columns     [12][]float64
	numeric     [32][]float64
	nextNumeric atomic.Uint32
	used        int
	keys        map[string]string
	prices      map[string]cachedKLinePrice
	indicators  map[string]cachedIndicatorValue
	inputs      map[string]line.KLinePrice
	values      map[string]any
	tasks       []indicatorTask
	results     []indicatorTaskResult
	buffers     map[string]*replayBufferSlot
	slots       []replayBufferSlot
}

// A small bounded free list survives GC between warmup and execution.
var idleScratch = make(chan *replayScratch, 2)

func borrowReplayScratch() *replayScratch {
	select {
	case s := <-idleScratch:
		return s
	default:
	}
	return &replayScratch{
		keys:       make(map[string]string),
		prices:     make(map[string]cachedKLinePrice),
		indicators: make(map[string]cachedIndicatorValue),
		inputs:     make(map[string]line.KLinePrice),
		values:     make(map[string]any),
		buffers:    make(map[string]*replayBufferSlot),
	}
}

func (s *replayScratch) release(b *historicalEnvironment) {
	if len(s.keys) > 64 || len(s.buffers) > 256 || cap(b.indicatorTasksScratch) > 512 || cap(b.indicatorResultsScratch) > 512 {
		return
	}
	s.used = 0
	s.nextNumeric.Store(0)
	clear(s.keys)
	clear(s.prices)
	clear(s.indicators)
	clear(s.inputs)
	clear(s.values)
	clear(s.buffers)
	clear(s.slots)
	s.slots = s.slots[:0]
	s.tasks = b.indicatorTasksScratch[:0]
	s.results = b.indicatorResultsScratch[:0]
	clear(s.tasks[:cap(s.tasks)])
	clear(s.results[:cap(s.results)])
	select {
	case idleScratch <- s:
	default:
	}
}

// Only called after a proven negative entry. Preserve every equity
// point and stop before the first gap, price crossing or expiry.
func (w *entryWindow) flatBatch(ctx context.Context, bars []Bar, points []EquityPoint, start int, cash float64) (int, error) {
	if start == 0 {
		return start, nil
	}
	drawdown := points[start-1].DrawdownPct
	open := bars[start-1].OpenTime
	for i := start; i < len(bars); i++ {
		if (i-start)&63 == 0 {
			if err := ctx.Err(); err != nil {
				return i, err
			}
		}
		m := &bars[i]
		open += 60000
		if m.OpenTime != open || m.CloseTime != open+59999 || m.CloseTime >= w.skipUntil || m.Interval != "1m" || w.priceWatch.changed(m.Close) {
			return i, nil
		}
		p := &points[i]
		p.Sequence, p.BarTime = i+1, m.CloseTime
		p.Equity, p.Cash, p.DrawdownPct = cash, cash, drawdown
	}
	return len(bars), ctx.Err()
}

// Hand out distinct numeric blocks for the entire replay. Callers fill
// every cell before use. A large window never pins oversized storage.
func (s *replayScratch) floats(n int) []float64 {
	if s == nil || n > 8192 || s.used == len(s.columns) {
		return make([]float64, n)
	}
	p := &s.columns[s.used]
	s.used++
	*p = resizeReplay(*p, n)
	return *p
}

// Cached numeric storage is never a valid computed series. Give every
// active indicator a separate empty slice and let its kernel fill it.
func (s *replayScratch) numericBuffer(n int) []float64 {
	if s == nil || n <= 0 || n > 512 {
		return nil
	}
	// Completed-indicator workers can reserve independent blocks concurrently.
	i := s.nextNumeric.Add(1) - 1
	if i >= uint32(len(s.numeric)) {
		return nil
	}
	v := &s.numeric[i]
	if cap(*v) < n {
		*v = make([]float64, 0, n)
	}
	return (*v)[:0:n]
}

func (s *replayScratch) reserveIndicator(r *replayBuffer, t indicatorTask) {
	if s == nil || r.data != nil {
		return
	}
	n := len(t.price.Close)
	r.data = s.numericBuffer(n)
	switch t.group {
	case "adx", "mfi", "kc", "boll", "donchian":
		r.minus = s.numericBuffer(n)
		r.plus = s.numericBuffer(n)
	case "supertrend":
		r.plus = s.numericBuffer(n)
	}
}
