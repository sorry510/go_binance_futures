package backtest

import (
	"math"
	"sort"
	"time"
)

func calculateMetrics(trades []Trade, equity []EquityPoint, initialEquity float64, interval time.Duration) Metrics {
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
	metrics.Sharpe, metrics.Sortino, metrics.MaxDrawdownPct = equityMetrics(equity, interval)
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

// Read the equity series once. Preserve the chronological summation
// order, including the denominator of the negative-return deviation.
func equityMetrics(points []EquityPoint, interval time.Duration) (float64, float64, float64) {
	var drawdown, total, downSquares float64
	var negative int
	returns := make([]float64, 0, max(0, len(points)-1))
	for i := range points {
		if points[i].DrawdownPct > drawdown {
			drawdown = points[i].DrawdownPct
		}
		if i == 0 || !(points[i-1].Equity > 0) {
			continue
		}
		prev := points[i-1].Equity
		r := (points[i].Equity - prev) / prev
		returns = append(returns, r)
		total += r
		if r < 0 {
			negative++
			downSquares += r * r
		}
	}
	if len(returns) < 2 {
		return 0, 0, drawdown
	}
	mean := total / float64(len(returns))
	std := stdFloat(returns, mean)
	annual := math.Sqrt(intervalAnnualPeriods(interval))
	sharpe := 0.0
	if std > 0 {
		sharpe = mean / std * annual
	}
	sortino := 0.0
	if negative > 0 {
		downStd := math.Sqrt(downSquares / float64(negative))
		if downStd > 0 {
			sortino = mean / downStd * annual
		}
	}
	return sharpe, sortino, drawdown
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
