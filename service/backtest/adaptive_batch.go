package backtest

import "math"

// Watch bounds are valid across minutes only while every completed input
// remains bit-identical. The forming close and ROI are checked separately.
type tickBatch struct {
	owner      *Position
	slots      []*seriesBinding
	values     []uint64
	valid      bool
	bars       []Bar
	start      int64
	span       []Bar
	mask       uint32
	price, roi priceWatch
}

func (b *tickBatch) bind(w *entryWindow, p *Position) bool {
	if w == nil || w.env == nil || w.funding || w.clock || w.ticker || w.price {
		b.valid = false
		return false
	}
	if b.slots == nil {
		count := 0
		for k, s := range w.fields {
			if s.full || s.required < 1 || (s.current && (k.name != "kline_1h" || k.field != "Close")) {
				b.valid = false
				return false
			}
			count += s.required - 1
			if count > 512 {
				b.valid = false
				return false
			}
		}
		b.slots = make([]*seriesBinding, 0, len(w.fields))
		for _, s := range w.fields {
			b.slots = append(b.slots, s)
		}
		b.values = make([]uint64, count)
	}
	same := b.valid && b.owner == p
	i := 0
	for _, s := range b.slots {
		for _, x := range s.values[1:s.required] {
			bits := math.Float64bits(x)
			same = same && b.values[i] == bits
			b.values[i] = bits
			i++
		}
	}
	if !same {
		b.mask = 0
		b.span = nil
	}
	b.owner, b.valid = p, true
	return same
}

// This mask is only a hint. Consume one bit at a time, after binding
// that minute's actual inputs and checking its source trade envelope.
func (b *tickBatch) covers(t *adaptiveTicks, p *Position, c RunConfig) bool {
	if len(b.bars) == 0 {
		return false
	}
	delta := b.bars[0].OpenTime - b.start
	if b.price != t.price || b.roi != t.roi || delta < 0 || delta >= int64(len(b.span))*60000 || delta%60000 != 0 || &b.span[delta/60000] != &b.bars[0] {
		b.span = b.bars[:min(len(b.bars), 32)]
		b.price, b.roi, b.start, b.mask = t.price, t.roi, b.bars[0].OpenTime, 0
		for i := range b.span {
			m := &b.bars[i]
			if m.OpenTime != b.start+int64(i)*60000 {
				break
			}
			if t.rejectsSecond(p, m.Low, m.High, c) && DetectROICandidate(p, *m, c).Required {
				b.mask |= 1 << i
			}
		}
		delta = 0
	}
	return b.mask&(1<<(delta/60000)) != 0
}
