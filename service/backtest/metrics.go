package backtest

import (
	"math"
	"sort"
	"time"
)

func calculateMetrics(trades []Trade, equity []EquityPoint, initialEquity float64, interval time.Duration) Metrics {
	return summarizeTrades(trades, equity, initialEquity, equityMetricsFor(equity, interval))
}

type riskMetrics struct{ sharpe, sortino, drawdown float64 }

func summarizeTrades(trades []Trade, equity []EquityPoint, initialEquity float64, risk riskMetrics) Metrics {
	metrics := Metrics{BySide: []GroupMetrics{}}
	if len(equity) > 0 {
		metrics.NetPnL = equity[len(equity)-1].Equity - initialEquity
		if initialEquity > 0 {
			metrics.ReturnPct = metrics.NetPnL / initialEquity * 100
		}
	}
	var total tradeTotals
	bySide := make(map[string]*tradeTotals)
	for i := range trades {
		t := &trades[i]
		total.add(t)
		side := bySide[t.Side]
		if side == nil {
			side = &tradeTotals{}
			bySide[t.Side] = side
		}
		side.add(t)
	}
	all := total.result("")
	metrics.TradeCount, metrics.Fees, metrics.Funding = all.TradeCount, all.Fees, all.Funding
	metrics.WinRate, metrics.AverageHoldingMs, metrics.ProfitFactor = all.WinRate, all.AverageHoldingMs, all.ProfitFactor
	metrics.Sharpe, metrics.Sortino, metrics.MaxDrawdownPct = risk.sharpe, risk.sortino, risk.drawdown
	for key, items := range bySide {
		metrics.BySide = append(metrics.BySide, items.result(key))
	}
	sort.Slice(metrics.BySide, func(i, j int) bool { return metrics.BySide[i].Key < metrics.BySide[j].Key })
	return metrics
}

// Accumulate in fill order without copying the full trade history per side.
type tradeTotals struct {
	group           GroupMetrics
	wins            int
	winPnL, lossAbs float64
	holding         int64
}

func (s *tradeTotals) add(t *Trade) {
	s.group.TradeCount++
	s.group.NetPnL += t.NetPnL
	s.group.Fees += t.Fees
	s.group.Funding += t.FundingPnL
	s.holding += t.HoldingMs
	if t.NetPnL > 0 {
		s.wins++
		s.winPnL += t.NetPnL
	} else if t.NetPnL < 0 {
		s.lossAbs -= t.NetPnL
	}
}
func (s *tradeTotals) result(key string) GroupMetrics {
	g := s.group
	g.Key = key
	if g.TradeCount > 0 {
		g.WinRate = float64(s.wins) / float64(g.TradeCount)
		g.AverageHoldingMs = s.holding / int64(g.TradeCount)
	}
	if s.lossAbs > 0 {
		g.ProfitFactor = s.winPnL / s.lossAbs
	} else if s.winPnL > 0 {
		g.ProfitFactor = s.winPnL
	}
	return g
}

type equityStats struct {
	returns                                []float64
	previous, drawdown, total, downSquares float64
	negative                               int
}

func (s *equityStats) add(value, dd float64) {
	if dd > s.drawdown {
		s.drawdown = dd
	}
	if s.previous > 0 {
		r := (value - s.previous) / s.previous
		s.returns = append(s.returns, r)
		s.total += r
		if r < 0 {
			s.negative++
			s.downSquares += r * r
		}
	}
	s.previous = value
}

func equityMetrics(points []EquityPoint, interval time.Duration) (float64, float64, float64) {
	m := equityMetricsFor(points, interval)
	return m.sharpe, m.sortino, m.drawdown
}

func equityMetricsFor(points []EquityPoint, interval time.Duration) riskMetrics {
	s := equityStats{returns: make([]float64, 0, max(0, len(points)-1))}
	for i := range points {
		s.add(points[i].Equity, points[i].DrawdownPct)
	}
	return s.metrics(interval)
}

func (s *equityStats) metrics(interval time.Duration) riskMetrics {
	m := riskMetrics{drawdown: s.drawdown}
	if len(s.returns) < 2 {
		return m
	}
	mean := s.total / float64(len(s.returns))
	annual := math.Sqrt(intervalAnnualPeriods(interval))
	if std := stdFloat(s.returns, mean); std > 0 {
		m.sharpe = mean / std * annual
	}
	if s.negative > 0 {
		if down := math.Sqrt(s.downSquares / float64(s.negative)); down > 0 {
			m.sortino = mean / down * annual
		}
	}
	return m
}
func stdFloat(values []float64, mean float64) float64 {
	if len(values) == 0 {
		return 0
	}
	s := 0.0
	for _, v := range values {
		d := v - mean
		s += d * d
	}
	return math.Sqrt(s / float64(len(values)))
}
