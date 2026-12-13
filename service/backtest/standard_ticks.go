package backtest

// Consecutive observations within an active entry window share the same
// interval starts. Hold their candles in frame order until the next
// boundary, discontinuity, skipped range or position change.
type replayTicks struct {
	frames []tickFrame
	end    int64
	dirty  bool
}
type tickFrame struct {
	bar     Bar
	seconds float64
	unused  bool
}

func (t *replayTicks) advance(b *historicalEnvironment, m *Bar, asOf int64) bool {
	w := b.entry
	if w == nil || w.env == nil || w.plan == nil || !w.plan.active || w.ticker || w.rebuild ||
		m.Interval != "1m" || m.CloseTime != asOf || asOf != m.OpenTime+59999 ||
		m.OpenTime != b.minuteCloseLastOpenTime+60000 || asOf <= w.now ||
		(w.nextFunding != 0 && asOf >= w.nextFunding) || len(w.keys)+1 != len(b.dataset.Intervals) {
		return false
	}
	if !t.dirty {
		if asOf >= w.end {
			return false
		}
		t.end = w.end
		if t.frames == nil {
			t.frames = make([]tickFrame, len(w.keys))
		}
		for i, key := range w.keys {
			v := b.minuteCloseOverlays[key]
			duration := b.intervalMillis[v.Interval]
			if duration <= 0 || v.OpenTime > asOf || v.CloseTime != m.OpenTime-1 {
				return false
			}
			t.end = min(t.end, v.OpenTime+duration)
			t.frames[i] = tickFrame{bar: v, seconds: float64(duration-1) / 1000, unused: w.plan.frames[i].unused}
		}
	}
	if asOf >= t.end {
		return false
	}
	for i := range t.frames {
		f := &t.frames[i]
		mergeReplayMinute(&f.bar, m, asOf)
		if !f.unused {
			if w.plan.frames[i].forming {
				setReplayPrice(w.prices[i], 0, f.bar, f.seconds)
			} else {
				w.prices[i].Close[0] = m.Close
			}
		}
	}
	t.dirty = true
	b.minuteCloseLastOpenTime = m.OpenTime
	b.minuteCloseCurrentBar = *m
	b.minuteCloseCurrentAsOf = asOf
	w.now, w.timer = asOf, 0
	w.minute++
	if w.price {
		w.env["NowPrice"] = m.Close
	}
	if w.clock {
		w.env["NowTime"] = asOf
	}
	return true
}

func (t *replayTicks) flush(b *historicalEnvironment) {
	if !t.dirty {
		return
	}
	for i, key := range b.entry.keys {
		b.minuteCloseOverlays[key] = t.frames[i].bar
	}
	b.minuteCloseOverlays[b.replayKey("1m")] = b.minuteCloseCurrentBar
	t.dirty = false
}
