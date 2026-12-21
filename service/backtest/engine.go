package backtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"time"

	strategyservice "go_binance_futures/service/strategy"
	"go_binance_futures/utils"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

type Engine struct {
	ResolutionProviderFactory    ResolutionProviderFactory
	ResolutionActivity           func(string)
	disableStandardOptimizations bool
	disableAdaptiveOptimizations bool // regression comparison against the BT-1 execution path
}

func (engine Engine) Run(ctx context.Context, dataset Dataset, strategy StrategySnapshot, config RunConfig) (Result, error) {
	return engine.RunWithProgress(ctx, dataset, strategy, config, nil)
}

func (engine Engine) RunWithProgress(ctx context.Context, dataset Dataset, strategy StrategySnapshot, config RunConfig, progress ProgressCallback) (Result, error) {
	return engine.RunWithResolution(ctx, dataset, strategy, config, ResolutionModeStandard, progress)
}

func (engine Engine) RunWithResolution(ctx context.Context, dataset Dataset, strategy StrategySnapshot, config RunConfig, resolutionMode string, progress ProgressCallback) (Result, error) {
	mode, err := NormalizeResolutionMode(resolutionMode)
	if err != nil {
		return Result{}, err
	}
	engineVersion, resolutionModel := ResolutionMetadata(mode)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	config = NormalizeRunConfig(config)
	if err := ValidateRunConfig(config); err != nil {
		return Result{}, err
	}
	if dataset.DatasetSpecHash == "" {
		dataset.DatasetSpecHash = DatasetSpecHash(dataset)
	}
	if dataset.DataHash == "" {
		dataset.DataHash = DatasetDataHash(dataset)
	}
	if strategy.Version == "" {
		strategy.Version = strategyservice.StrategySnapshotHash(strategy.TechnologyJSON, strategy.StrategyJSON)
	}
	var machines []vm.VM
	adaptiveFast := mode == ResolutionModeAdaptive && !engine.disableAdaptiveOptimizations
	rules, environment, err := initializeReplay(dataset, strategy, adaptiveFast)
	if err != nil {
		return Result{}, err
	}
	warmupReadyAt, warmupAvailable, err := environment.strategyWarmupReadyAt()
	if err != nil {
		return Result{}, err
	}
	deferExit := adaptiveFast
	if (mode == ResolutionModeStandard && !engine.disableStandardOptimizations) || adaptiveFast {
		environment.adaptiveOptimized = adaptiveFast
		if adaptiveFast {
			scratch := borrowReplayScratch()
			environment.scratch = scratch
			defer scratch.release(environment)
		}
		environment.enableReplayRules(rules, strategy.StrategyJSON)
		environment.prepareReplayBuffers()
		if adaptiveFast {
			environment.entry = takeEntry(environment, strategy, rules)
			if environment.entry != nil {
				environment.entry.replay = true
			}
			defer releaseEntry(environment, strategy)
		} else {
			environment.entry = newEntryWindow(environment, rules)
		}
		// Until a position opens, MFI keeps the full validated series.
		if !deferExit {
			environment.exit = newRuleWindow(environment, rules, true)
		}
		if adaptiveFast && environment.entry != nil {
			// Compiled windows own their VMs. Keep the enabled marker
			// without allocating an unused VM per rule.
			machines = []vm.VM{}
		} else {
			machines = make([]vm.VM, len(rules))
		}
	}
	execution := dataset.Bars[BarSeriesKey(dataset.Symbol, dataset.ExecutionInterval)]
	startIndex := sort.Search(len(execution), func(i int) bool { return execution[i].CloseTime >= dataset.StartTime })
	endIndex := sort.Search(len(execution), func(i int) bool { return execution[i].CloseTime > dataset.EndTime })
	bars := execution[startIndex:endIndex]
	if len(bars) < 2 {
		return Result{}, fmt.Errorf("backtest requires at least two execution bars")
	}
	if progress != nil {
		progress(0, len(bars))
	}
	result := Result{DatasetID: dataset.DatasetID, DatasetSpecHash: dataset.DatasetSpecHash, DataHash: dataset.DataHash, StrategyVersion: strategy.Version, EngineVersion: engineVersion, MarketConditionModel: MarketConditionModel, ResolutionMode: mode, ResolutionModel: resolutionModel, Trades: []Trade{}, Events: []AuditEvent{}}
	adaptiveState := adaptiveRunState{factory: engine.ResolutionProviderFactory, activity: engine.ResolutionActivity}
	defer adaptiveState.close()
	cash := config.InitialEquity
	peak := cash
	var writer *equityWriter
	if machines != nil && len(bars) >= 65536 && runtime.GOMAXPROCS(0) > 1 {
		writer = newEquityWriter(bars, cash)
		defer writer.close()
	} else if adaptiveFast {
		result.Equity = takeReplayEquity(len(bars))
	} else {
		result.Equity = make([]EquityPoint, len(bars))
	}
	precision := utils.GetPow(config.QuantityStepSize)
	var position *Position
	var gateBlock minuteGateBlock
	var pending *PendingAction
	var scalar *scalarReplay
	fundingIndex := 0
	eventSeq := 0
	var audit replayAudit
	var stream *auditStream
	compiled := map[int]*vm.Program{}
	addEvent := func(at int64, typ, action, side string, price, qty float64, data any) {
		eventSeq++
		e := AuditEvent{Sequence: eventSeq, EventTime: at, Type: typ, Action: action, Side: side, Price: price, Quantity: qty}
		if stream != nil {
			stream.add(e, data)
			return
		}
		if machines == nil {
			switch v := data.(type) {
			case openSignal:
				data = map[string]any{"strategy_name": v.Name, "market_condition": v.Condition}
			case closeSignal:
				data = map[string]any{"strategy_name": v.Name, "roi": v.ROI, "gate_reason": v.Reason}
			case closedPnL:
				data = map[string]any{"net_pnl": float64(v)}
			}
			e.Data, _ = json.Marshal(data)
		} else {
			e.Data = audit.encode(data)
		}
		result.Events = append(result.Events, e)
	}
	advanceFunding := func(until int64, fallbackMark float64) {
		for fundingIndex < len(dataset.Funding) && dataset.Funding[fundingIndex].FundingTime <= until {
			fund := dataset.Funding[fundingIndex]
			fundingIndex++
			if position == nil || fund.FundingTime < position.EntryTime {
				continue
			}
			mark := fund.MarkPrice
			if mark <= 0 {
				mark = fallbackMark
			}
			notional := math.Abs(position.Quantity) * mark
			payment := -notional * fund.FundingRate
			if position.Side == "SHORT" {
				payment = -payment
			}
			position.FundingPnL += payment
			cash += payment
			addEvent(fund.FundingTime, "position", "funding", position.Side, mark, position.Quantity, map[string]any{"funding_rate": fund.FundingRate, "funding_pnl": payment})
		}
	}
	for index := 0; index < len(bars); index++ {
		bar := &bars[index]
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if pending != nil {
			action := *pending
			pending = nil
			if action.Action == "open" && position == nil {
				fill := applySlippage(bar.Open, action.Side, true, config.SlippageBps)
				notional := math.Max(cash, 0) * config.PositionSizePct * float64(config.Leverage)
				if config.PositionMode == PositionModeFixedMargin {
					notional = config.FixedMarginUSDT * float64(config.Leverage)
				}
				if fill > 0 && notional > 0 {
					qty := notional / fill
					if config.PositionMode == PositionModeFixedMargin {
						// Reuse live's StepSize-based precision rather than changing
						// historical fill prices or the slippage model.
						if machines != nil && precision >= 0 && precision <= 18 {
							// FormatFloat uses the same decimal rounding as the live %f path.
							var buf [48]byte
							qty, _ = strconv.ParseFloat(string(strconv.AppendFloat(buf[:0], qty, 'f', precision, 64)), 64)
						} else {
							qty = utils.GetTradePrecision(qty, config.QuantityStepSize)
						}
						notional = qty * fill
					}
					fee := notional * config.FeeRate
					allowed := qty > 0
					if config.PositionMode == PositionModeFixedMargin {
						allowed = allowed && cash+1e-9 >= notional/float64(config.Leverage)+fee
					}
					if allowed {
						if deferExit {
							environment.exit = newRuleWindow(environment, rules, true)
							deferExit = false
						}
						cash -= fee
						position = &Position{Side: action.Side, EntryTime: bar.OpenTime, EntryPrice: fill, Quantity: qty, OpenFee: fee, OpenStrategyName: action.StrategyName, OpenStrategyType: action.StrategyType, OpenStrategyHash: action.StrategyHash, MarketCondition: action.MarketCondition}
						addEvent(bar.OpenTime, "order", "open", action.Side, fill, qty, action)
						addEvent(bar.OpenTime, "fill", "open", action.Side, fill, qty, nil)
						addEvent(bar.OpenTime, "position", "opened", action.Side, fill, qty, nil)
					} else if config.PositionMode == PositionModeFixedMargin {
						addEvent(bar.OpenTime, "order", "skipped", action.Side, fill, qty, map[string]any{"reason": "insufficient_margin_or_quantity", "required_margin": notional / float64(config.Leverage), "cash": cash})
					}
				}
			} else if action.Action == "close" && position != nil {
				reason := action.ExitReason
				if reason == "" {
					reason = "strategy"
				}
				var trade Trade
				trade, cash = closePosition(*position, dataset.Symbol, bar.OpenTime, bar.Open, reason, action, config, cash, len(result.Trades)+1)
				if machines != nil && len(result.Trades) == 512 {
					// Reserve once from observed turnover, bounded for short bursts.
					estimate := int(min(int64(65536), 576*int64(len(bars))/int64(index+1)))
					result.Trades = slices.Grow(result.Trades, estimate-len(result.Trades))
					if writer != nil && estimate >= 2048 && runtime.GOMAXPROCS(0) >= 3 {
						stream = newAuditStream(result.Events, estimate*8)
						defer stream.close()
					} else {
						result.Events = slices.Grow(result.Events, max(0, estimate*8-len(result.Events)))
					}
				}
				result.Trades = append(result.Trades, trade)
				addEvent(bar.OpenTime, "order", "close", trade.Side, trade.ExitPrice, trade.Quantity, action)
				addEvent(bar.OpenTime, "fill", "close", trade.Side, trade.ExitPrice, trade.Quantity, nil)
				addEvent(bar.OpenTime, "position", "closed", trade.Side, trade.ExitPrice, trade.Quantity, closedPnL(trade.NetPnL))
				position = nil
			}
		}
		quiet := adaptiveFast && position != nil && gateBlock.excludes(bars, index, position, config)
		// Stop before funding, an invalid candle, or the terminal mark. Keep
		// the normal per-minute indicator seeds and progress callbacks.
		if quiet && environment.entry != nil && scalar == nil && warmupAvailable && bar.CloseTime >= warmupReadyAt {
			start := index
			for index < gateBlock.end && index < len(bars)-1 {
				m := &bars[index]
				if !(m.Close >= m.Low && m.Close <= m.High) || m.CloseTime < warmupReadyAt || (fundingIndex < len(dataset.Funding) && dataset.Funding[fundingIndex].FundingTime <= m.CloseTime) {
					break
				}
				if err := ctx.Err(); err != nil {
					return Result{}, err
				}
				if err := environment.advanceClosedGate(*m); err != nil {
					return Result{}, err
				}
				if writer == nil {
					result.Equity[index] = markMinute(index, m, position, cash, &peak)
				}
				index++
				if progress != nil {
					progress(index, len(bars))
				}
			}
			if index > start {
				if writer != nil {
					writer.record(index, cash, position)
				}
				index--
				continue
			}
		}
		if mode == ResolutionModeAdaptive && position != nil && !quiet {
			funding := advanceFunding
			if adaptiveFast && (fundingIndex == len(dataset.Funding) || dataset.Funding[fundingIndex].FundingTime > bar.CloseTime) {
				funding = nil
			}
			adaptiveState.batch.bars = bars[index:]
			decision, adaptiveErr := adaptiveState.evaluateROIClose(ctx, dataset, environment, *bar, position, cash, config, rules, compiled, funding)
			if adaptiveErr != nil {
				return Result{}, adaptiveErr
			}
			if decision.Resolved && position != nil {
				action := adaptiveCloseAction(decision, position.Side)
				addEvent(decision.SignalTime, "intrabar_resolution", "close_gate", position.Side, decision.Price, position.Quantity, map[string]any{
					"resolution": decision.Resolution, "roi": decision.ROI, "gate_reason": decision.Reason,
					"evidence": decision.Evidence,
				})
				addEvent(decision.SignalTime, "signal", decision.Rule.Type, position.Side, decision.Price, position.Quantity, map[string]any{"strategy_name": decision.Rule.Name, "roi": decision.ROI, "gate_reason": decision.Reason, "resolution": decision.Resolution})
				trade, newCash := closePosition(*position, dataset.Symbol, decision.SignalTime, decision.Price, decision.Reason, action, config, cash, len(result.Trades)+1)
				trade.ExitResolution = decision.Resolution
				cash = newCash
				result.Trades = append(result.Trades, trade)
				addEvent(decision.SignalTime, "order", "close", trade.Side, trade.ExitPrice, trade.Quantity, action)
				addEvent(decision.SignalTime, "fill", "close", trade.Side, trade.ExitPrice, trade.Quantity, map[string]any{"resolution": decision.Resolution})
				addEvent(decision.SignalTime, "position", "closed", trade.Side, trade.ExitPrice, trade.Quantity, map[string]any{"net_pnl": trade.NetPnL, "resolution": decision.Resolution})
				position = nil
			}
		}
		advanceFunding(bar.CloseTime, bar.Close)
		// Evaluate minute-close strategy rules with the same K-line time semantics as live
		// InitParseEnv: [0] is the currently forming interval reconstructed only from
		// 1m data observed through this minute, while [1] is the latest completed bar.
		ready := warmupAvailable && bar.CloseTime >= warmupReadyAt
		if scalar != nil && !scalar.advance(bar) {
			scalar.invalidate(environment)
			scalar = nil
		}
		if w := environment.entry; ready && w != nil && position == nil && pending == nil && w.skipUntil != 0 {
			// Only flat, continuous minutes can share an equity value.
			// The next event resumes normal processing at the exact boundary.
			start := index
			if adaptiveFast && progress == nil && writer == nil && scalar == nil {
				index, err = w.flatBatch(ctx, bars, result.Equity, index, cash)
				if err != nil {
					return Result{}, err
				}
			} else {
				for index < len(bars) {
					m := &bars[index]
					if m.CloseTime >= w.skipUntil || w.priceWatch.changed(m.Close) || m.Interval != "1m" || index == 0 || m.OpenTime != bars[index-1].OpenTime+60000 || m.CloseTime != m.OpenTime+59999 {
						break
					}
					if err := ctx.Err(); err != nil {
						return Result{}, err
					}
					if scalar != nil && index > start && !scalar.advance(m) {
						scalar.invalidate(environment)
						scalar = nil
					}
					if writer == nil {
						point := &result.Equity[index]
						point.Sequence, point.BarTime = index+1, m.CloseTime
						point.Equity, point.Cash, point.DrawdownPct = cash, cash, result.Equity[start-1].DrawdownPct
					}
					index++
					if progress != nil {
						progress(index, len(bars))
					}
				}
			}
			w.skipUntil = 0
			if index > start {
				if writer != nil {
					writer.record(index, cash, nil)
				}
				advanceFunding(bars[index-1].CloseTime, bars[index-1].Close)
				if scalar == nil && index < len(bars) && environment.minuteCloseOverlays != nil {
					environment.catchUpOverlays(bars[start:index], bars[index])
				}
				index--
				continue
			}
		}
		if ready && machines != nil && position != nil && environment.skipExit(position, bar.Close, bar.CloseTime, config) {
			if scalar == nil {
				if err := environment.advanceClosedGate(*bar); err != nil {
					return Result{}, err
				}
			}
		} else if ready {
			var env map[string]any
			var condition int
			var envErr error
			if scalar != nil {
				if position != nil {
					env = scalar.exit.scalarExit(position, *bar, config.Leverage)
				} else if scalar.enter(bar) {
					env = scalar.entry.env
				} else {
					scalar.invalidate(environment)
					scalar = nil
				}
			}
			if scalar == nil {
				env, condition, envErr = environment.BuildMinuteClose(bar.CloseTime, *bar, position, cash, config)
			}
			if envErr == nil {
				if position != nil {
					roi, _ := env["ROI"].(float64)
					gateReason := closeGateReason(roi, config)
					if gateReason != "" {
						rule, ok, evalErr := evaluateWindowRules(rules, position.Side, env, compiled, true, environment.exit, machines)
						if evalErr != nil {
							return Result{}, evalErr
						}
						if ok {
							pending = &PendingAction{Action: "close", Side: position.Side, StrategyName: rule.Name, StrategyType: rule.Type, StrategyHash: audit.hash(rule.Code), ExitReason: gateReason, SignalTime: bar.CloseTime, MarketCondition: condition}
							addEvent(bar.CloseTime, "signal", rule.Type, position.Side, bar.Close, position.Quantity, closeSignal{rule.Name, roi, gateReason})
						}
					}
				}
				if position == nil && pending == nil {
					if environment.entry != nil {
						environment.entry.readLive = false
						environment.entry.observed = 0
						environment.entry.priceWatch = priceWatch{}
					}
					rule, ok, evalErr := evaluateWindowRules(rules, "", env, compiled, false, environment.entry, machines)
					if evalErr != nil {
						return Result{}, evalErr
					}
					if !ok && environment.entry != nil {
						environment.entry.cacheNegative()
					}
					if ok {
						if scalar == nil && environment.entry != nil && len(environment.entry.fields) == 0 && len(result.Trades) > 0 {
							scalar = environment.scalarReplay()
						}
						side := "LONG"
						if rule.Type == "short" {
							side = "SHORT"
						}
						pending = &PendingAction{Action: "open", Side: side, StrategyName: rule.Name, StrategyType: rule.Type, StrategyHash: audit.hash(rule.Code), SignalTime: bar.CloseTime, MarketCondition: condition}
						addEvent(bar.CloseTime, "signal", rule.Type, side, bar.Close, 0, openSignal{rule.Name, condition})
					}
				}
			} else if !errors.Is(envErr, ErrInsufficientHistoricalBars) {
				return Result{}, envErr
			}
		}
		if writer != nil {
			if index != len(bars)-1 || position == nil {
				writer.record(index+1, cash, position)
				if progress != nil {
					progress(index+1, len(bars))
				}
				continue
			}
			// A forced close first marks the position and then replaces
			// the last point. Only the final value enters return statistics.
			writer.close()
			result.Equity = writer.points
			peak = writer.peak
		}
		result.Equity[index] = markMinute(index, bar, position, cash, &peak)
		if index == len(bars)-1 && position != nil {
			action := PendingAction{Action: "close", Side: position.Side, StrategyName: "end_of_data", StrategyType: "end_of_data", StrategyHash: strategyservice.RuleHash("end_of_data")}
			trade, newCash := closePosition(*position, dataset.Symbol, bar.CloseTime, bar.Close, "end_of_data", action, config, cash, len(result.Trades)+1)
			cash = newCash
			result.Trades = append(result.Trades, trade)
			addEvent(bar.CloseTime, "order", "close", trade.Side, trade.ExitPrice, trade.Quantity, action)
			addEvent(bar.CloseTime, "fill", "close", trade.Side, trade.ExitPrice, trade.Quantity, nil)
			addEvent(bar.CloseTime, "position", "closed", trade.Side, trade.ExitPrice, trade.Quantity, closedPnL(trade.NetPnL))
			position = nil
			last := &result.Equity[len(result.Equity)-1]
			last.Cash = cash
			last.Equity = cash
			last.UnrealizedPnL = 0
			last.PositionSide = ""
			if cash > peak {
				peak = cash
			}
			if peak > 0 {
				last.DrawdownPct = (peak - cash) / peak * 100
			}
		}
		if progress != nil {
			progress(index+1, len(bars))
		}
	}
	if stream != nil {
		result.Events = stream.close()
	}
	interval, _ := intervalDuration(dataset.ExecutionInterval, timeForMillis(dataset.StartTime))
	if writer != nil {
		writer.close()
		result.Equity = writer.points
		if writer.start < len(bars) {
			last := result.Equity[len(bars)-1]
			writer.stats.add(last.Equity, last.DrawdownPct)
		}
		result.Metrics = summarizeTrades(result.Trades, result.Equity, config.InitialEquity, writer.stats.metrics(interval))
	} else if adaptiveFast && len(result.Trades) == 0 {
		// Every filled position is closed by the last bar. Without a fill
		// the entire cash curve is constant and every risk statistic is zero.
		result.Metrics = summarizeTrades(nil, result.Equity, config.InitialEquity, riskMetrics{})
	} else {
		result.Metrics = calculateMetrics(result.Trades, result.Equity, config.InitialEquity, interval)
	}
	if mode == ResolutionModeAdaptive {
		adaptiveState.finalize(&result)
	}
	return result, nil
}

func evaluateRules(rules []Rule, side string, env map[string]interface{}, cache map[int]*vm.Program, closing bool) (Rule, bool, error) {
	return evaluateWindowRules(rules, side, env, cache, closing, nil, nil)
}
func evaluateWindowRules(rules []Rule, side string, env map[string]interface{}, cache map[int]*vm.Program, closing bool, window *entryWindow, machines []vm.VM) (Rule, bool, error) {
	var compile func(string) (*vm.Program, error)
	for index, rule := range rules {
		if !rule.Enable {
			continue
		}
		if closing {
			want := "close_long"
			if side == "SHORT" {
				want = "close_short"
			}
			if rule.Type != want {
				continue
			}
		} else if rule.Type != "long" && rule.Type != "short" {
			continue
		}
		if window != nil && window.env != nil && !closing {
			if state := window.programs[index]; state != nil && state.direct && !state.disabled {
				if passed, ok := state.evaluate(); ok {
					state.checked = true
					if passed {
						return rule, true, nil
					}
					continue
				}
				window.materialize()
				state.disabled = true
				window.readLive = true
			}
		}
		program := cache[index]
		if program == nil {
			var compiled *vm.Program
			var err error
			if window != nil && window.replay {
				if compile == nil {
					compile = strategyservice.ReplayCompiler(env)
				}
				compiled, err = compile(rule.Code)
			} else {
				compiled, err = strategyservice.CompileRule(rule.Code, env, false, false)
			}
			if err != nil {
				return Rule{}, false, fmt.Errorf("compile strategy %s: %w", rule.Name, err)
			}
			program = compiled
			cache[index] = program
		}
		var value any
		var err error
		if window != nil {
			value, err = window.run(index, program, env)
		} else if index < len(machines) {
			value, err = machines[index].Run(program, env)
		} else {
			value, err = expr.Run(program, env)
		}
		if err != nil {
			return Rule{}, false, fmt.Errorf("run strategy %s: %w", rule.Name, err)
		}
		passed, ok := value.(bool)
		if !ok {
			return Rule{}, false, fmt.Errorf("strategy %s did not return bool", rule.Name)
		}
		if passed {
			return rule, true, nil
		}
	}
	return Rule{}, false, nil
}
func closeGateReason(roi float64, config RunConfig) string {
	loss := config.StopLossPct
	if loss <= 0 {
		loss = utils.DisabledFuturesROIThreshold
	}
	profit := config.TakeProfitPct
	if profit <= 0 {
		profit = utils.DisabledFuturesROIThreshold
	}
	if roi <= -loss {
		return "stop_loss"
	}
	if roi >= profit {
		return "take_profit"
	}
	return ""
}

func applySlippage(price float64, side string, entering bool, bps float64) float64 {
	rate := bps / 10000
	if (side == "LONG" && entering) || (side == "SHORT" && !entering) {
		return price * (1 + rate)
	}
	return price * (1 - rate)
}
func closePosition(position Position, symbol string, at int64, basePrice float64, reason string, action PendingAction, config RunConfig, cash float64, sequence int) (Trade, float64) {
	return closePositionAtFill(position, symbol, at, applySlippage(basePrice, position.Side, false, config.SlippageBps), reason, action, config, cash, sequence)
}
func closePositionAtFill(position Position, symbol string, at int64, fill float64, reason string, action PendingAction, config RunConfig, cash float64, sequence int) (Trade, float64) {
	gross := unrealizedPnL(&position, fill)
	closeFee := math.Abs(position.Quantity) * fill * config.FeeRate
	cash += gross - closeFee
	fees := position.OpenFee + closeFee
	net := gross - fees + position.FundingPnL
	trade := Trade{Sequence: sequence, Symbol: symbol, Side: position.Side, EntryTime: position.EntryTime, ExitTime: at, EntryPrice: position.EntryPrice, ExitPrice: fill, Quantity: math.Abs(position.Quantity), GrossPnL: gross, Fees: fees, FundingPnL: position.FundingPnL, NetPnL: net, HoldingMs: at - position.EntryTime, ExitReason: reason, OpenStrategyName: position.OpenStrategyName, OpenStrategyType: position.OpenStrategyType, OpenStrategyHash: position.OpenStrategyHash, CloseStrategyName: action.StrategyName, CloseStrategyType: action.StrategyType, CloseStrategyHash: action.StrategyHash, MarketCondition: position.MarketCondition, EntryResolution: "1m", ExitResolution: "1m"}
	return trade, cash
}
func timeForMillis(value int64) time.Time { return time.UnixMilli(value).UTC() }

func SortResult(result *Result) {
	sort.Slice(result.Trades, func(i, j int) bool { return result.Trades[i].Sequence < result.Trades[j].Sequence })
	sort.Slice(result.Events, func(i, j int) bool { return result.Events[i].Sequence < result.Events[j].Sequence })
	sort.Slice(result.Equity, func(i, j int) bool { return result.Equity[i].Sequence < result.Equity[j].Sequence })
}

func markMinute(index int, bar *Bar, position *Position, cash float64, peak *float64) EquityPoint {
	unrealized := unrealizedPnL(position, bar.Close)
	equity := cash + unrealized
	if equity > *peak {
		*peak = equity
	}
	dd := 0.0
	if *peak > 0 {
		dd = (*peak - equity) / *peak * 100
	}
	side := ""
	if position != nil {
		side = position.Side
	}
	return EquityPoint{Sequence: index + 1, BarTime: bar.CloseTime, Equity: equity, Cash: cash, UnrealizedPnL: unrealized, DrawdownPct: dd, PositionSide: side}
}
