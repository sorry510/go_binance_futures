package backtest

import (
	"math"
	"testing"
	"time"
)

func TestStandardEquityMetricsMatchReference(t *testing.T) {
	for _, xs := range [][]float64{nil, {3}, {3, 4}, {1, 2, 3, 5, 8}, {0, -2, 1, 2, 0, 9, 7.75, 3.14, 5.0, 4.5}, {2, 2, 2, 2}, {1.23, 0.8, 1.12, 0.89, 2.3, 2.1, 0.01}} {
		var points []EquityPoint
		var returns, losses []float64
		var peak, dd, total float64
		for i, x := range xs {
			peak = max(peak, x)
			point := EquityPoint{Equity: x}
			if peak > 0 {
				point.DrawdownPct = (peak - x) / peak * 100
			}
			dd = max(dd, point.DrawdownPct)
			points = append(points, point)
			if i > 0 && xs[i-1] > 0 {
				v := (x - xs[i-1]) / xs[i-1]
				returns = append(returns, v)
				total += v
				if v < 0 {
					losses = append(losses, v)
				}
			}
		}
		var sharpe, sortino float64
		if len(returns) > 1 {
			annual := math.Sqrt(intervalAnnualPeriods(time.Minute))
			mean := total / float64(len(returns))
			if std := stdFloat(returns, mean); std > 0 {
				sharpe = mean / std * annual
			}
			if std := stdFloat(losses, 0); std > 0 {
				sortino = mean / std * annual
			}
		}
		a, b, c := equityMetrics(points, time.Minute)
		if a != sharpe || b != sortino || c != dd {
			t.Fatalf("metrics mismatch %v: %v/%v/%v vs %v/%v/%v", xs, a, b, c, sharpe, sortino, dd)
		}
	}
}
