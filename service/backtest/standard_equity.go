package backtest

import "math"

// The strategy loop owns all trading state. A single consumer expands
// immutable position snapshots in time order, never reading a live Position.
type equitySpan struct {
	end              int
	cash, entry, qty float64
	side             string
}

type equityBatch struct {
	spans [16]equitySpan
	count int
}

type equityWriter struct {
	batch    equityBatch
	sent     int
	points   []EquityPoint
	queue    chan equityBatch
	done     chan struct{}
	pending  equitySpan
	start    int
	position *Position
	peak     float64
	stats    equityStats
}

func newEquityWriter(bars []Bar, initial float64) *equityWriter {
	w := &equityWriter{queue: make(chan equityBatch, 32), done: make(chan struct{}), peak: initial}
	go w.write(bars)
	return w
}

// Flush on a fill, a funding payment or a bounded batch size. One span
// may cover many skipped minutes, but only after the engine has seen them.
func (w *equityWriter) record(end int, cash float64, p *Position) {
	if w.position != p || math.Float64bits(w.pending.cash) != math.Float64bits(cash) {
		w.flush()
		w.position = p
		w.pending = equitySpan{cash: cash, end: w.start}
		if p != nil {
			w.pending.side, w.pending.entry, w.pending.qty = p.Side, p.EntryPrice, math.Abs(p.Quantity)
		}
	}
	w.pending.end = end
	if end-w.sent >= 32768 {
		w.flush()
	}
}

func (w *equityWriter) flush() {
	if w.pending.end > w.start {
		w.batch.spans[w.batch.count] = w.pending
		w.batch.count++
		w.start = w.pending.end
		if w.batch.count == len(w.batch.spans) || w.start-w.sent >= 32768 {
			w.send()
		}
	}
}

func (w *equityWriter) send() {
	if w.batch.count > 0 {
		w.queue <- w.batch
		w.batch.count = 0
		w.sent = w.start
	}
}

func (w *equityWriter) close() {
	if w.queue != nil {
		w.flush()
		w.send()
		close(w.queue)
		<-w.done
		w.queue = nil
	}
}

func (w *equityWriter) write(bars []Bar) {
	points := make([]EquityPoint, len(bars))
	w.points = points
	defer close(w.done)
	w.stats.returns = make([]float64, 0, len(points)-1)
	index := 0
	peak := w.peak
	for batch := range w.queue {
		for _, s := range batch.spans[:batch.count] {
			for ; index < s.end; index++ {
				bar := &bars[index]
				pnl := 0.0
				if s.side == "SHORT" {
					pnl = (s.entry - bar.Close) * s.qty
				} else if s.side != "" {
					pnl = (bar.Close - s.entry) * s.qty
				}
				value := s.cash + pnl
				if value > peak {
					peak = value
				}
				dd := 0.0
				if peak > 0 {
					dd = (peak - value) / peak * 100
				}
				points[index] = EquityPoint{Sequence: index + 1, BarTime: bar.CloseTime, Equity: value, Cash: s.cash, UnrealizedPnL: pnl, DrawdownPct: dd, PositionSide: s.side}
				w.stats.add(value, dd)
			}
		}
	}
	w.peak = peak
}
