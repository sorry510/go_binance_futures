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
	metrics.TradeCount = len(trades)
	wins, lossesAbs, winsPnL, holding := 0, 0.0, 0.0, int64(0)
	bySide := map[string][]Trade{}
	for _, trade := range trades {
		metrics.Fees += trade.Fees
		metrics.Funding += trade.FundingPnL
		holding += trade.HoldingMs
		if trade.NetPnL > 0 {
			wins++
			winsPnL += trade.NetPnL
		} else if trade.NetPnL < 0 {
			lossesAbs += -trade.NetPnL
		}
		bySide[trade.Side] = append(bySide[trade.Side], trade)
	}
	if len(trades) > 0 {
		metrics.WinRate = float64(wins) / float64(len(trades))
		metrics.AverageHoldingMs = holding / int64(len(trades))
	}
	if lossesAbs > 0 {
		metrics.ProfitFactor = winsPnL / lossesAbs
	} else if winsPnL > 0 {
		metrics.ProfitFactor = winsPnL
	}
	metrics.Sharpe, metrics.Sortino, metrics.MaxDrawdownPct = risk.sharpe, risk.sortino, risk.drawdown
	for key, items := range bySide {
		metrics.BySide = append(metrics.BySide, groupMetrics(key, items))
	}
	sort.Slice(metrics.BySide, func(i, j int) bool { return metrics.BySide[i].Key < metrics.BySide[j].Key })
	return metrics
}
func groupMetrics(key string, trades []Trade) GroupMetrics {
	g := GroupMetrics{Key: key, TradeCount: len(trades)}
	wins := 0
	winPnL, lossAbs := 0.0, 0.0
	holding := int64(0)
	for _, t := range trades {
		g.NetPnL += t.NetPnL
		g.Fees += t.Fees
		g.Funding += t.FundingPnL
		holding += t.HoldingMs
		if t.NetPnL > 0 {
			wins++
			winPnL += t.NetPnL
		} else if t.NetPnL < 0 {
			lossAbs += -t.NetPnL
		}
	}
	if len(trades) > 0 {
		g.WinRate = float64(wins) / float64(len(trades))
		g.AverageHoldingMs = holding / int64(len(trades))
	}
	if lossAbs > 0 {
		g.ProfitFactor = winPnL / lossAbs
	} else if winPnL > 0 {
		g.ProfitFactor = winPnL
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
