package backtest

// Only the manager returns curves, after the last consumer has finished.
// A direct Engine caller owns its result indefinitely. The channels transfer
// exclusive ownership and retain at most 2.5 MiB of points in total.
var idleCurves = [...]chan []EquityPoint{
	make(chan []EquityPoint, 2), make(chan []EquityPoint, 2), make(chan []EquityPoint, 1),
}

func equityClass(n int) chan []EquityPoint {
	switch {
	case n <= 0 || n > 16384:
		return nil
	case n <= 2048:
		return idleCurves[0]
	case n <= 8192:
		return idleCurves[1]
	default:
		return idleCurves[2]
	}
}

func takeReplayEquity(n int) []EquityPoint {
	select {
	case buf := <-equityClass(n):
		if cap(buf) >= n {
			return buf[:n]
		}
	default:
	}
	return make([]EquityPoint, n)
}

func releaseReplayEquity(points []EquityPoint) {
	slot := equityClass(cap(points))
	if slot == nil {
		return
	}
	// Flat batches write only the nonzero fields. Clear position strings,
	// PnL and all other values before making the curve available again.
	clear(points)
	select {
	case slot <- points[:0]:
	default:
	}
}
