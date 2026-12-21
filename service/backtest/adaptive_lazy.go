package backtest

import (
	"reflect"

	"go_binance_futures/feature/strategy/line"
)

// Bind the first full window without computing indicators behind false
// guards. Restrict this to direct entries with known output layouts.
// All parameter, range, and warmup checks precede the first decision.
func (w *entryWindow) prepareDirect(b *historicalEnvironment) *entryPlan {
	if w.prepared != nil {
		return w.prepared
	}
	if len(w.currentTasks) != 0 || w.funding || w.ticker || len(w.programs) == 0 {
		return nil
	}
	for _, p := range w.programs {
		if !p.direct || p.disabled {
			return nil
		}
	}
	for _, g := range b.indicatorGroupsCache {
		for _, v := range g.items {
			if !v.Enable {
				continue
			}
			n, k := b.warmupBars, v.Period
			if k < 1 || k >= n {
				return nil
			}
			size := n - k + 1
			typ := reflect.TypeFor[line.ConfigData]()
			valid := func(field string) bool { return field == "Data" }
			switch g.name {
			case "adx":
				typ = reflect.TypeFor[line.ADXConfigData]()
				size = n - 2*k + 1
				valid = func(f string) bool { return f == "ADX" || f == "PlusDI" || f == "MinusDI" }
			case "rsi", "mfi":
				size--
			case "ema", "atr":
			case "boll", "donchian":
				if v.StdDevMultiplier < 0 {
					return nil
				}
				valid = func(f string) bool { return f == "High" || f == "Mid" || f == "Low" }
			case "supertrend":
				if v.Multiplier <= 0 {
					return nil
				}
				typ = reflect.TypeFor[line.SupertrendConfigData]()
				valid = func(f string) bool { return f == "Data" || f == "Trend" }
			default:
				return nil
			}
			if size <= 0 {
				return nil
			}
			for key, s := range w.fields {
				if key.name != v.Name {
					continue
				}
				if !valid(key.field) || s.required > size || s.current {
					return nil
				}
				field, ok := typ.FieldByName(key.field)
				if !ok {
					return nil
				}
				s.index = field.Index
			}
		}
	}
	p := w.compilePlan(b)
	if p == nil {
		return nil
	}
	for i := range p.frames {
		f := &p.frames[i]
		f.unused = false
		for _, c := range f.columns {
			if c.slot.required > b.warmupBars {
				return nil
			}
		}
	}
	for i := range p.frames {
		for _, x := range p.frames[i].indicators {
			if x.live != nil {
				return nil
			}
		}
	}
	w.prepared = p
	return p
}

// Retain only the typed layout. Never carry completed rows, indicator
// seeds, environment references or validation cursors into a new replay.
func (p *entryPlan) resetDirect() {
	p.active, p.env = false, nil
	for i := range p.frames {
		f := &p.frames[i]
		f.validated = 0
		for _, x := range f.indicators {
			*x = plannedIndicator{task: indicatorTask{group: x.task.group, item: x.task.item}, slots: x.slots, bandRows: x.bandRows, eager: x.eager, buffer: replayBuffer{share: true}}
		}
	}
}

func (w *entryWindow) startDirect(b *historicalEnvironment, asOf int64) bool {
	if !w.replay || w.closing || w.now != 0 || w.env != nil || w.plan != nil || w.funding || w.ticker || len(w.currentTasks) != 0 || len(w.programs) == 0 || b.scratch == nil {
		return false
	}
	p := w.prepareDirect(b)
	if p == nil {
		return false
	}
	w.plan = p
	w.env = make(map[string]any)
	w.prices = make([]line.KLinePrice, len(w.keys))
	w.epoch++
	w.minute++
	w.now = asOf
	for _, pr := range w.programs {
		pr.checked = true
	}
	if w.refreshPlan(b, asOf) {
		return true
	}
	// A truncated dataset or an invalid price must use the original builder.
	for _, pr := range w.programs {
		pr.checked = false
	}
	for _, s := range w.fields {
		s.pending = nil
		s.values = nil
	}
	w.env, w.plan, w.prices = nil, nil, nil
	return false
}
