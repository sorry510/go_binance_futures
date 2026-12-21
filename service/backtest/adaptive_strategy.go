package backtest

import "math"

// ROICandidate detects possible ROI-gate crossings from replay OHLC.
// Its bounds must have the SAME price basis as grossROI(): currently replay
// last/trade price, not the live loop's preferred Binance mark-price WS.
// Never reuse these bounds to prune mark-price-based ROI without mark OHLC.
type ROICandidate struct {
	Required       bool    `json:"required"`
	MinROI         float64 `json:"min_roi"`
	MaxROI         float64 `json:"max_roi"`
	StopPossible   bool    `json:"stop_possible"`
	ProfitPossible bool    `json:"profit_possible"`
}

func DetectROICandidate(position *Position, bar Bar, config RunConfig) ROICandidate {
	if position == nil || bar.High <= 0 || bar.Low <= 0 || bar.High < bar.Low {
		return ROICandidate{}
	}
	lowROI := grossROI(position, bar.Low, config.Leverage)
	highROI := grossROI(position, bar.High, config.Leverage)
	result := ROICandidate{MinROI: math.Min(lowROI, highROI), MaxROI: math.Max(lowROI, highROI)}
	if config.StopLossPct > 0 && result.MinROI <= -config.StopLossPct {
		result.StopPossible = true
	}
	if config.TakeProfitPct > 0 && result.MaxROI >= config.TakeProfitPct {
		result.ProfitPossible = true
	}
	result.Required = result.StopPossible || result.ProfitPossible
	return result
}

// Bound the rounded quotient without assuming monotonicity near a gate.
func replayROIBounds(p *Position, low, high float64, leverage int) (float64, float64, bool) {
	if !(low > 0 && high >= low) || leverage <= 0 {
		return 0, 0, false
	}
	qty := math.Abs(p.Quantity)
	small, large := qty*low, qty*high
	if !(small > 0) || math.IsInf(large, 0) {
		return 0, 0, false
	}
	a, b := unrealizedPnL(p, low), unrealizedPnL(p, high)
	if a > b {
		a, b = b, a
	}
	lower := min(a/small, a/large) * float64(leverage) * 100
	upper := max(b/small, b/large) * float64(leverage) * 100
	return lower, upper, lower <= upper && !math.IsInf(lower, 0) && !math.IsInf(upper, 0)
}

// Only prune the intrabar gate. Execution, funding, equity and minute-close
// rules still see every observation. A replacement position starts a new block.
type minuteGateBlock struct {
	position *Position
	end      int
	clear    bool
}

func (b *minuteGateBlock) excludes(bars []Bar, i int, p *Position, cfg RunConfig) bool {
	if b.position == p && i < b.end {
		return b.clear
	}
	b.position, b.end, b.clear = p, min(i+32, len(bars)), false
	low, high := bars[i].Low, bars[i].High
	for j := i + 1; j < b.end; j++ {
		low = min(low, bars[j].Low)
		high = max(high, bars[j].High)
	}
	lo, hi, ok := replayROIBounds(p, low, high, cfg.Leverage)
	b.clear = ok && closeGateReason(lo, cfg) == "" && closeGateReason(hi, cfg) == "" && (cfg.StopLossPct <= 0 || lo > -cfg.StopLossPct) && (cfg.TakeProfitPct <= 0 || hi < cfg.TakeProfitPct)
	return b.clear
}
