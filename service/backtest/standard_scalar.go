package backtest

// A fully checked scalar program cannot observe candle arrays. Validate
// newly closed exchange rows in chronological order without rebuilding
// price columns. Never inspect a row's values before its close time.
type scalarReplay struct {
	entry, exit *entryWindow
	frames      []scalarFrame
	last        int64
}
type scalarFrame struct {
	rows                    []Bar
	index, next             int
	duration                int64
	checkRange, checkAmount bool
}

func (b *historicalEnvironment) scalarReplay() *scalarReplay {
	w, x := b.entry, b.exit
	if w == nil || x == nil || w.ticker || x.ticker || len(w.fields) != 0 || len(x.fields) != 0 ||
		w.plan == nil || !w.plan.active || w.plan.env == nil || x.scalarEnv == nil || w.rebuild || x.rebuild ||
		len(w.keys)+1 != len(b.dataset.Intervals) {
		return nil
	}
	for _, window := range []*entryWindow{w, x} {
		for _, p := range window.programs {
			if !p.checked || p.disabled {
				return nil
			}
		}
	}
	s := &scalarReplay{entry: w, exit: x, last: w.now}
	for i, f := range w.plan.frames {
		if len(f.indicators) != 0 {
			return nil
		}
		if f.unused {
			continue
		}
		ms := b.intervalMillis[f.interval]
		if ms <= 0 || ms%60000 != 0 || f.validated <= 0 {
			return nil
		}
		s.frames = append(s.frames, scalarFrame{rows: b.dataset.Bars[w.keys[i]], index: i, next: f.validated, duration: ms, checkRange: f.checkRange, checkAmount: f.checkAmount})
	}
	b.ticks.flush(b)
	return s
}

func (s *scalarReplay) advance(m *Bar) bool {
	if m.OpenTime != s.last+1 || m.CloseTime != m.OpenTime+59999 || m.Interval != "1m" || m.High < m.Low || m.QuoteVolume < 0 {
		return false
	}
	s.last = m.CloseTime
	return true
}

func (s *scalarReplay) enter(m *Bar) bool {
	w := s.entry
	w.end = 0
	for i := range s.frames {
		f := &s.frames[i]
		start := m.CloseTime - positiveMillisMod(m.CloseTime, f.duration)
		for f.next < len(f.rows) {
			row := &f.rows[f.next]
			if row.CloseTime > m.CloseTime || row.OpenTime == start {
				break
			}
			if f.checkRange && row.High < row.Low || f.checkAmount && row.QuoteVolume < 0 {
				return false
			}
			f.next++
		}
		end := start + f.duration
		w.expires[f.index] = end
		if w.end == 0 || end < w.end {
			w.end = end
		}
	}
	w.env = w.plan.env
	w.minute++
	w.now, w.timer = m.CloseTime, 0
	if w.clock {
		w.env["NowTime"] = w.now
	}
	if w.price {
		w.env["NowPrice"] = m.Close
	}
	return true
}

func (s *scalarReplay) invalidate(b *historicalEnvironment) {
	b.minuteCloseOverlays = nil
	b.entry.env = nil
	b.entry.plan = nil
	b.exit.env = nil
	b.exit.scalarEnv = nil
}
