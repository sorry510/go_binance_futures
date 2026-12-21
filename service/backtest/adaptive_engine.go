package backtest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go_binance_futures/service/historicalmarket"
	strategyservice "go_binance_futures/service/strategy"

	"github.com/expr-lang/expr/vm"
)

type ResolutionProviderFactory func() (historicalmarket.ResolutionProvider, error)

type adaptiveRunState struct {
	factory         ResolutionProviderFactory
	provider        historicalmarket.ResolutionProvider
	evidence        []string
	stats           ResolutionStats
	activity        func(string)
	closeProfiles   [2]closeRuleROIProfile // LONG, SHORT; compiled once for each run
	formingProfiles [2]bool                // strict static-input dependency whitelist
	profilesReady   bool
	ticks           adaptiveTicks
	batch           tickBatch
}

// prepareCloseProfiles reuses the existing conservative ROI dependency analyzer.
// These profiles are immutable for the duration of one strategy snapshot.
func (state *adaptiveRunState) prepareCloseProfiles(rules []Rule) {
	state.closeProfiles[0] = analyzeCloseRuleROIProfile(rules, "LONG")
	state.closeProfiles[1] = analyzeCloseRuleROIProfile(rules, "SHORT")
	state.formingProfiles[0] = canReuseFormingCloseEnvironment(rules, "LONG")
	state.formingProfiles[1] = canReuseFormingCloseEnvironment(rules, "SHORT")
	state.profilesReady = true
}

func (state *adaptiveRunState) closeProfile(rules []Rule, side string) closeRuleROIProfile {
	if state.profilesReady {
		if side == "SHORT" {
			return state.closeProfiles[1]
		}
		return state.closeProfiles[0]
	}
	// Keep direct evaluateROIClose callers in legacy tests functional.
	return analyzeCloseRuleROIProfile(rules, side)
}

func (state *adaptiveRunState) formingCloseProfile(rules []Rule, side string) bool {
	if state.profilesReady {
		if side == "SHORT" {
			return state.formingProfiles[1]
		}
		return state.formingProfiles[0]
	}
	return canReuseFormingCloseEnvironment(rules, side)
}

type adaptiveCloseDecision struct {
	Resolved   bool
	Rule       Rule
	Reason     string
	SignalTime int64
	Price      float64
	ROI        float64
	Condition  int
	Resolution string
	Evidence   []historicalmarket.ResolutionEvidence
}

type closeRuleROIProfile struct {
	Eligible     bool
	Thresholds   []float64
	FormingClose bool // separate exact-dynamic whitelist; never ROI range-prune
}

var (
	roiWordPattern      = regexp.MustCompile(`\bROI\b`)
	roiComparePattern   = regexp.MustCompile(`(?:\bROI\s*(?:<=|>=|==|!=|<|>)\s*(-?\d(?:_?\d)*(?:\.\d(?:_?\d)*)?(?:[eE][+-]?\d(?:_?\d)*)?)|(-?\d(?:_?\d)*(?:\.\d(?:_?\d)*)?(?:[eE][+-]?\d(?:_?\d)*)?)\s*(?:<=|>=|==|!=|<|>)\s*\bROI\b)`)
	bracketIndexPattern = regexp.MustCompile(`\[\s*([^\]]+)\s*\]`)
)

// analyzeCloseRuleROIProfile proves that, within one replay minute, the close
// rule can only change because ROI changes. Completed-bar references such as
// kline_1h.Close[1] are stable during the minute; current-bar references [0],
// time/current-price fields and position-derived fields force the conservative
// full intrabar rebuild path.
func analyzeCloseRuleROIProfile(rules []Rule, side string) closeRuleROIProfile {
	want := "close_long"
	if side == "SHORT" {
		want = "close_short"
	}
	profile := closeRuleROIProfile{}
	for _, rule := range rules {
		if !rule.Enable || rule.Type != want {
			continue
		}
		profile.Eligible = true
		code := rule.Code
		for _, token := range []string{
			"NowTime", "NowPrice", "NowSymbolPercentChange", "NowSymbolClose", "NowSymbolOpen", "NowSymbolLow", "NowSymbolHigh",
			"NetROI", "Fee", "NetProfit", "Position", "Positions", "IsAsc(", "IsDesc(", "KdjSimple(",
		} {
			if strings.Contains(code, token) {
				return closeRuleROIProfile{}
			}
		}
		for _, match := range bracketIndexPattern.FindAllStringSubmatch(code, -1) {
			index, err := strconv.Atoi(strings.TrimSpace(match[1]))
			if err != nil || index < 1 {
				return closeRuleROIProfile{}
			}
		}
		roiCount := len(roiWordPattern.FindAllStringIndex(code, -1))
		matchIndexes := roiComparePattern.FindAllStringSubmatchIndex(code, -1)
		if roiCount != len(matchIndexes) {
			return closeRuleROIProfile{}
		}
		for _, match := range matchIndexes {
			if !roiComparisonIsStandalone(code, match[0], match[1]) {
				return closeRuleROIProfile{}
			}
			valueStart, valueEnd := match[2], match[3]
			if valueStart < 0 {
				valueStart, valueEnd = match[4], match[5]
			}
			if valueStart < 0 || valueEnd <= valueStart {
				return closeRuleROIProfile{}
			}
			value := code[valueStart:valueEnd]
			threshold, err := strconv.ParseFloat(strings.ReplaceAll(value, "_", ""), 64)
			if err != nil {
				return closeRuleROIProfile{}
			}
			profile.Thresholds = append(profile.Thresholds, threshold)
		}
	}
	if !profile.Eligible {
		return closeRuleROIProfile{}
	}
	sort.Float64s(profile.Thresholds)
	return profile
}

func roiComparisonIsStandalone(code string, start, end int) bool {
	isUnsafeNeighbor := func(ch byte) bool {
		return (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_' || ch == '.' || strings.ContainsRune("+-*/%^", rune(ch))
	}
	for i := start - 1; i >= 0; i-- {
		if code[i] == ' ' || code[i] == '\t' || code[i] == '\n' || code[i] == '\r' {
			continue
		}
		if isUnsafeNeighbor(code[i]) {
			return false
		}
		break
	}
	for i := end; i < len(code); i++ {
		if code[i] == ' ' || code[i] == '\t' || code[i] == '\n' || code[i] == '\r' {
			continue
		}
		if isUnsafeNeighbor(code[i]) {
			return false
		}
		break
	}
	return true
}

func hasMarketConditionInRange(points []MarketConditionPoint, start, end int64) bool {
	index := sort.Search(len(points), func(i int) bool { return points[i].Time >= start })
	return index < len(points) && points[index].Time <= end
}

func ruleCanPassForROIRange(rules []Rule, side string, env map[string]interface{}, compiled map[int]*vm.Program, profile closeRuleROIProfile, minROI, maxROI float64, config RunConfig) (bool, error) {
	if !profile.Eligible || env == nil {
		return true, nil
	}
	if minROI > maxROI {
		minROI, maxROI = maxROI, minROI
	}
	points := []float64{minROI, maxROI}
	for _, threshold := range profile.Thresholds {
		if threshold >= minROI && threshold <= maxROI {
			points = append(points, threshold)
		}
	}
	if config.StopLossPct > 0 {
		threshold := -config.StopLossPct
		if threshold >= minROI && threshold <= maxROI {
			points = append(points, threshold)
		}
	}
	if config.TakeProfitPct > 0 {
		threshold := config.TakeProfitPct
		if threshold >= minROI && threshold <= maxROI {
			points = append(points, threshold)
		}
	}
	sort.Float64s(points)
	probes := make([]float64, 0, len(points)*2)
	for i, point := range points {
		if len(probes) == 0 || probes[len(probes)-1] != point {
			probes = append(probes, point)
		}
		if i+1 < len(points) && points[i+1] > point {
			probes = append(probes, point+(points[i+1]-point)/2)
		}
	}
	originalROI, hadROI := env["ROI"]
	defer func() {
		if hadROI {
			env["ROI"] = originalROI
		} else {
			delete(env, "ROI")
		}
	}()
	for _, roi := range probes {
		if closeGateReason(roi, config) == "" {
			continue
		}
		env["ROI"] = roi
		_, ok, err := evaluateRules(rules, side, env, compiled, true)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (state *adaptiveRunState) ensureProvider() (historicalmarket.ResolutionProvider, error) {
	if state.provider != nil {
		return state.provider, nil
	}
	if state.factory == nil {
		return nil, fmt.Errorf("adaptive backtest requires a resolution provider")
	}
	provider, err := state.factory()
	if err != nil {
		return nil, err
	}
	if setter, ok := provider.(interface{ SetActivity(func(string)) }); ok {
		setter.SetActivity(state.activity)
	}
	state.provider = provider
	return provider, nil
}

// An idle evidence buffer contains no hashes or provider references.
// Keep at most two arrays, each with at most 65536 string slots. Take a
// buffer only upon the first drilldown, never for flat replays.
var idleEvidence = make(chan []string, 2)

func (state *adaptiveRunState) appendEvidence(value string) {
	if state.evidence == nil {
		select {
		case state.evidence = <-idleEvidence:
		default:
			state.evidence = make([]string, 0, 64)
		}
	}
	state.evidence = append(state.evidence, value)
}

func (state *adaptiveRunState) close() {
	if v := state.evidence; cap(v) >= 256 && cap(v) <= 65536 {
		clear(v)
		select {
		case idleEvidence <- v[:0]:
		default:
		}
	}
	state.evidence = nil
	if state.provider != nil {
		_ = state.provider.Close()
	}
}

func (state *adaptiveRunState) finalize(result *Result) {
	if result == nil {
		return
	}
	result.DataHash = replayEvidenceHash(result.DataHash, state.evidence)
	if state.provider != nil {
		stats := state.provider.Stats()
		state.stats.SecondCacheHits = stats.SecondCacheHits
		state.stats.TradeCacheHits = stats.TradeCacheHits
		state.stats.MinuteTradeReuseHits = stats.MinuteTradeReuseHits
		state.stats.ArchiveCacheHits = stats.ArchiveCacheHits
		state.stats.ArchiveDownloads = stats.ArchiveDownloads
		state.stats.DownloadBytes = stats.DownloadBytes
		state.stats.ArchiveFetchMs = stats.ArchiveFetchMs
		state.stats.ArchiveDownloadMs = stats.ArchiveDownloadMs
		state.stats.ArchiveParseMs = stats.ArchiveParseMs
		state.stats.SparseQueryMs = stats.SparseQueryMs
		state.stats.ZipScannerOpens = stats.ZipScannerOpens
		state.stats.ZipScannerRewinds = stats.ZipScannerRewinds
	}
	result.ResolutionStats = state.stats
}

func (state *adaptiveRunState) evaluateROIClose(
	ctx context.Context,
	dataset Dataset,
	environment *historicalEnvironment,
	bar Bar,
	position *Position,
	cash float64,
	config RunConfig,
	rules []Rule,
	compiled map[int]*vm.Program,
	advanceFunding func(int64, float64),
) (adaptiveCloseDecision, error) {
	candidate := DetectROICandidate(position, bar, config)
	if !candidate.Required {
		return adaptiveCloseDecision{}, nil
	}

	// A strategy that never reaches a gate needs no intrabar program.
	if !state.profilesReady {
		state.prepareCloseProfiles(rules)
		if environment.adaptiveOptimized {
			state.ticks.init(environment, rules)
		}
	}

	// Intrabar overlays can overwrite shared indicator slices. A minute-close
	// program must rebind before observing the final candle, even on a same-bar exit.
	if environment.adaptiveOptimized {
		environment.ticks.flush(environment)
		if w := environment.entry; w != nil {
			w.env = nil
		}
		if w := environment.exit; w != nil {
			w.env = nil
		}
	}
	// Generated strategies commonly use only ROI plus completed [1+] bars in
	// their close rules. In that case the non-ROI environment is constant for
	// the whole minute. Prove that property before doing any high-resolution I/O:
	// if the rule cannot be true anywhere inside the 1m ROI range, there is
	// nothing for 1s/trades to resolve.
	profile := state.closeProfile(rules, position.Side)
	if !profile.Eligible && environment.adaptiveOptimized {
		profile.FormingClose = state.formingCloseProfile(rules, position.Side)
	}
	var stableEnv map[string]interface{}
	stableCondition := 0
	if (profile.Eligible || profile.FormingClose) &&
		(!dataset.MarketConditionRequired || !hasMarketConditionInRange(dataset.MarketConditions, bar.OpenTime, bar.CloseTime)) {
		env, condition, err := environment.BuildIntrabar(bar.CloseTime, bar, position, cash, config)
		if err == nil {
			// All completed-bar indicators and immutable Position.EntryPrice
			// are constant for this minute. Only ROI and forming 1h Close[0]
			// may be updated for the whitelisted dynamic-close expressions.
			if profile.FormingClose && !prepareFormingCloseEnvironment(env) {
				profile.FormingClose = false
			} else {
				stableEnv, stableCondition = env, condition
			}
			if stableEnv != nil && profile.Eligible {
				possible, evalErr := ruleCanPassForROIRange(rules, position.Side, stableEnv, compiled, profile, candidate.MinROI, candidate.MaxROI, config)
				if evalErr != nil {
					return adaptiveCloseDecision{}, evalErr
				}
				if !possible {
					return adaptiveCloseDecision{}, nil
				}
			}
		}
		// A failed synthetic environment always falls back to the original
		// chronological full-intrabar evaluation; it must never fail closed.
	}

	previous := state.ticks.rejected
	state.ticks.bind(stableEnv, position)
	carry := false
	if stableEnv != nil && profile.FormingClose && !profile.Eligible && advanceFunding == nil && !state.ticks.unbounded {
		carry = state.batch.bind(state.ticks.window, position) && previous
	} else {
		state.batch.valid = false
	}
	provider, err := state.ensureProvider()
	if err != nil {
		return adaptiveCloseDecision{}, err
	}
	if state.activity != nil {
		state.activity("resolving_intrabar_data")
	}
	var seconds []historicalmarket.Kline
	var view historicalmarket.SecondWindow
	var evidence historicalmarket.ResolutionEvidence
	source, borrow := provider.(*historicalmarket.AdaptiveResolutionProvider)
	if borrow {
		if state.stats.SecondDrilldownMinutes == 0 {
			source.SetReplayEnd(dataset.EndTime)
		}
		view, evidence, err = source.ReplayBars(ctx, dataset.Market, dataset.Symbol, bar.OpenTime, bar.CloseTime)
	} else {
		seconds, evidence, err = provider.SecondBars(ctx, dataset.Market, dataset.Symbol, bar.OpenTime, bar.CloseTime)
	}
	if err != nil {
		return adaptiveCloseDecision{}, err
	}
	state.stats.SecondDrilldownMinutes++
	state.appendEvidence(evidence.EvidenceHash)
	for i := 1; i < len(seconds); i++ {
		if seconds[i].OpenTime < seconds[i-1].OpenTime {
			sort.Slice(seconds, func(i, j int) bool { return seconds[i].OpenTime < seconds[j].OpenTime })
			break
		}
	}
	var partial Bar
	n := len(seconds)
	if borrow {
		n = view.Len()
	}
	for i := 0; i < n; i++ {
		var second historicalmarket.Kline
		if borrow {
			second = view.At(i)
		} else {
			second = seconds[i]
		}
		if err := ctx.Err(); err != nil {
			return adaptiveCloseDecision{}, err
		}
		if second.OpenTime < bar.OpenTime || second.CloseTime > bar.CloseTime {
			continue
		}
		// The first second establishes the live short-circuit path. Only
		// consume the rest if the proof covers all prices and gate checks.
		if i == 0 && carry && borrow {
			state.ticks.rejected = true
			if state.batch.covers(&state.ticks, position, config) {
				hashes, rows := view.RejectTail(0, state.evidence, func(low, high float64) bool { return low >= bar.Low && high <= bar.High })
				if rows > 0 {
					state.evidence = hashes
					state.stats.TradeDrilldownSeconds += n
					state.stats.TradeRowsVisited += rows
					state.stats.TradeGatePasses += rows
					return adaptiveCloseDecision{}, ctx.Err()
				}
			}
			state.ticks.rejected = false
		}
		if i == 1 && n >= 4 && borrow && advanceFunding == nil && !profile.Eligible && state.ticks.rejected && (stableEnv != nil || state.ticks.active) {
			hashes, rows := view.RejectTail(i, state.evidence, func(low, high float64) bool {
				if !state.ticks.rejectsSecond(position, low, high, config) {
					return false
				}
				roi := grossROI(position, low, config.Leverage)
				return (config.StopLossPct > 0 && roi <= -config.StopLossPct) || (config.TakeProfitPct > 0 && roi >= config.TakeProfitPct)
			})
			if rows > 0 {
				state.evidence = hashes
				state.stats.TradeDrilldownSeconds += n - i
				state.stats.TradeRowsVisited += rows
				state.stats.TradeGatePasses += rows
				return adaptiveCloseDecision{}, ctx.Err()
			}
		}
		partialBeforeSecond := partial
		if stableEnv == nil {
			partial = appendSecondToPartialMinute(partial, bar, second)
		}
		secondCandidate := DetectROICandidate(position, Bar{Low: second.Low, High: second.High}, config)
		fundingInsideSecond := hasFundingInRange(dataset.Funding, second.OpenTime, second.CloseTime)

		tradeCouldResolve := secondCandidate.Required
		if tradeCouldResolve && stableEnv != nil {
			possible, evalErr := ruleCanPassForROIRange(rules, position.Side, stableEnv, compiled, profile, secondCandidate.MinROI, secondCandidate.MaxROI, config)
			if evalErr != nil {
				return adaptiveCloseDecision{}, evalErr
			}
			tradeCouldResolve = possible
		}

		// Preserve chronological ordering when both TP and SL are reachable
		// inside the same second: the second close alone cannot tell which came
		// first. Funding inside the second also requires trade-time ordering.
		// For an unambiguous second, retain the existing 1s-first fast path.
		tradesBeforeSecondClose := tradeCouldResolve && (fundingInsideSecond ||
			(secondCandidate.StopPossible && secondCandidate.ProfitPossible))
		if tradesBeforeSecondClose {
			tradeDecision, tradeErr := state.evaluateTradeROIClose(ctx, provider, dataset, environment, bar, partialBeforeSecond, second, position, cash, config, rules, compiled, advanceFunding, evidence, stableEnv, stableCondition, profile)
			if tradeErr != nil {
				return adaptiveCloseDecision{}, tradeErr
			}
			if tradeDecision.Resolved {
				return tradeDecision, nil
			}
		}

		if advanceFunding != nil {
			advanceFunding(second.CloseTime, second.Close)
		}
		closeROI := grossROI(position, second.Close, config.Leverage)
		reason := closeGateReason(closeROI, config)
		if reason != "" {
			condition := stableCondition
			var rule Rule
			var ok bool
			if stableEnv != nil {
				rule, ok, err = state.ticks.evaluate(rules, position.Side, stableEnv, compiled, profile.FormingClose, second.Close, closeROI)
			} else {
				rule, ok, condition, err = state.ticks.partial(environment, partial, position, cash, config, rules, compiled, closeROI)
				if errors.Is(err, ErrInsufficientHistoricalBars) {
					continue
				}
			}
			if err != nil {
				return adaptiveCloseDecision{}, err
			}
			if ok {
				return adaptiveCloseDecision{
					Resolved: true, Rule: rule, Reason: reason, SignalTime: second.CloseTime,
					Price: second.Close, ROI: closeROI, Condition: condition, Resolution: "1s", Evidence: []historicalmarket.ResolutionEvidence{evidence},
				}, nil
			}
		}

		if tradeCouldResolve && !tradesBeforeSecondClose {
			tradeDecision, tradeErr := state.evaluateTradeROIClose(ctx, provider, dataset, environment, bar, partialBeforeSecond, second, position, cash, config, rules, compiled, advanceFunding, evidence, stableEnv, stableCondition, profile)
			if tradeErr != nil {
				return adaptiveCloseDecision{}, tradeErr
			}
			if tradeDecision.Resolved {
				return tradeDecision, nil
			}
		}
	}
	return adaptiveCloseDecision{}, nil
}

// Verified public-data Trades and cached minute slices are normally already
// sorted by time/ID. Sorting every sub-second list costs O(n log n) on the
// same immutable data hundreds of thousands of times. Preserve the exact
// legacy sorter when a test/alternate provider supplies out-of-order rows.
func ensureChronologicalTrades(trades []historicalmarket.PublicDataTrade) {
	// Direct field checks avoid reflect and struct copies from generic
	// comparisons. Most production slices are already ordered.
	for i := 1; i < len(trades); i++ {
		previous, current := &trades[i-1], &trades[i]
		if previous.TradeTime > current.TradeTime ||
			(previous.TradeTime == current.TradeTime && previous.TradeID > current.TradeID) {
			sort.Slice(trades, func(i, j int) bool {
				if trades[i].TradeTime == trades[j].TradeTime {
					return trades[i].TradeID < trades[j].TradeID
				}
				return trades[i].TradeTime < trades[j].TradeTime
			})
			return
		}
	}
}

func hasFundingInRange(funding []Funding, start, end int64) bool {
	// Funding timestamps are sorted in the historical dataset. A linear
	// scan here used to repeat thousands of comparisons on every 1s candle
	// during multi-year adaptive replay.
	index := sort.Search(len(funding), func(i int) bool {
		return funding[i].FundingTime >= start
	})
	return index < len(funding) && funding[index].FundingTime <= end
}

func (state *adaptiveRunState) evaluateTradeROIClose(
	ctx context.Context,
	provider historicalmarket.ResolutionProvider,
	dataset Dataset,
	environment *historicalEnvironment,
	minute Bar,
	partialBeforeSecond Bar,
	second historicalmarket.Kline,
	position *Position,
	cash float64,
	config RunConfig,
	rules []Rule,
	compiled map[int]*vm.Program,
	advanceFunding func(int64, float64),
	secondEvidence historicalmarket.ResolutionEvidence,
	stableEnv map[string]interface{},
	stableCondition int,
	profile closeRuleROIProfile,
) (adaptiveCloseDecision, error) {
	if state.activity != nil {
		state.activity("resolving_intrabar_data")
	}
	var trades []historicalmarket.PublicDataTrade
	var window historicalmarket.TradeWindow
	var evidence historicalmarket.ResolutionEvidence
	var err error
	var cached bool
	if source, ok := provider.(*historicalmarket.AdaptiveResolutionProvider); ok {
		if err := ctx.Err(); err != nil {
			return adaptiveCloseDecision{}, err
		}
		window, evidence, cached = source.ReplaySecond(dataset.Market, dataset.Symbol, second.OpenTime, second.CloseTime)
	}
	if !cached {
		trades, evidence, err = provider.Trades(ctx, dataset.Market, dataset.Symbol, second.OpenTime, second.CloseTime)
		if err != nil {
			return adaptiveCloseDecision{}, err
		}
		window = historicalmarket.PublicTradeWindow(trades)
	}
	count := window.Len()
	// A second that crosses BOTH ROI gates is chronologically ambiguous.
	// An empty trade window cannot establish which gate happened first.
	if count == 0 {
		candidate := DetectROICandidate(position, Bar{Low: second.Low, High: second.High}, config)
		if candidate.StopPossible && candidate.ProfitPossible {
			return adaptiveCloseDecision{}, fmt.Errorf("ambiguous 1s ROI gates at %d: no chronological trades", second.OpenTime)
		}
	}
	state.stats.TradeDrilldownSeconds++
	state.appendEvidence(evidence.EvidenceHash)
	stable := stableEnv != nil && (profile.Eligible || profile.FormingClose)
	// Without funding or a possible signal, order cannot affect a valid
	// second. Preserve the chronological error path for inconsistent input.
	// A bound partial window can also prove a negative decision when
	// its reached branch depends only on price and ROI. The next second
	// uses the independent OHLC aggregate, never this local trade prefix.
	if (stable || state.ticks.active) && advanceFunding == nil && state.ticks.rejectsBatch(position, second.Low, second.High, config, &partialBeforeSecond) && validReplaySecond(ctx, second, window) {
		state.stats.TradeRowsVisited += int64(count)
		state.stats.TradeGatePasses += int64(count)
		return adaptiveCloseDecision{}, nil
	}
	// A mixed gate cannot use the all-pass proof. Verify each price
	// lane before committing any counters, otherwise replay in order.
	if count >= 16 && advanceFunding == nil && (stable || state.ticks.active) && state.ticks.rejected && window.Covers(second) {
		if passes, ok := state.ticks.rejectedLanes(ctx, window, position, config); ok {
			state.stats.TradeRowsVisited += int64(count)
			state.stats.TradeGatePasses += passes
			return adaptiveCloseDecision{}, ctx.Err()
		}
	}
	ensureChronologicalTrades(trades)
	partial := partialBeforeSecond
	// A rejected prefix is only valid inside this second. Keep all volume
	// additions in source order for the next price or short-circuit branch.
	var skipPrice float64
	var skipPassed bool
	for i := 0; i < count; i++ {
		trade := window.At(i)
		if err := ctx.Err(); err != nil {
			return adaptiveCloseDecision{}, err
		}
		if trade.TradeTime < second.OpenTime || trade.TradeTime > second.CloseTime || trade.Price <= 0 {
			continue
		}
		// A trade outside the 1s OHLC range means the two evidence sources
		// disagree. Do not silently continue with pruning assumptions derived
		// from that bar; strict Adaptive mode fails closed on inconsistent data.
		if trade.Price < second.Low || trade.Price > second.High {
			return adaptiveCloseDecision{}, fmt.Errorf("trade price %.12f outside 1s range [%.12f, %.12f] at %d", trade.Price, second.Low, second.High, trade.TradeTime)
		}
		state.stats.TradeRowsVisited++
		if !stable {
			appendTradeToPartialMinute(&partial, &minute, &trade)
		}
		if trade.Price == skipPrice {
			if skipPassed {
				state.stats.TradeGatePasses++
			}
			continue
		}
		skipPrice = 0
		if advanceFunding != nil {
			advanceFunding(trade.TradeTime, trade.Price)
		}

		// ROI is available directly from the trade price. Do not rebuild the full
		// technology environment for trades where the outer ROI gate is closed.
		roi := grossROI(position, trade.Price, config.Leverage)
		reason := closeGateReason(roi, config)
		if reason == "" {
			if advanceFunding == nil {
				skipPrice, skipPassed = trade.Price, false
			}
			continue
		}
		state.stats.TradeGatePasses++

		condition := stableCondition
		var rule Rule
		var ok bool
		if stable {
			if state.ticks.unchanged(trade.Price, roi) {
				if advanceFunding == nil {
					skipPrice, skipPassed = trade.Price, true
				}
				continue
			}
			rule, ok, err = state.ticks.evaluate(rules, position.Side, stableEnv, compiled, profile.FormingClose, trade.Price, roi)
		} else {
			if state.ticks.needsBuild(environment, &partial) {
				state.stats.TradeEnvBuilds++
			} else if state.ticks.unchanged(trade.Price, roi) || state.ticks.sameInputs(&partial, roi) {
				if advanceFunding == nil && state.ticks.repeatPrice() {
					skipPrice, skipPassed = trade.Price, true
				}
				continue
			}
			rule, ok, condition, err = state.ticks.partial(environment, partial, position, cash, config, rules, compiled, roi)
			if errors.Is(err, ErrInsufficientHistoricalBars) {
				continue
			}
		}
		if err != nil {
			return adaptiveCloseDecision{}, err
		}
		if !ok {
			if advanceFunding == nil && (stable || state.ticks.active) && state.ticks.repeatPrice() {
				skipPrice, skipPassed = trade.Price, true
			}
			continue
		}
		return adaptiveCloseDecision{
			Resolved: true, Rule: rule, Reason: reason, SignalTime: trade.TradeTime,
			Price: trade.Price, ROI: roi, Condition: condition, Resolution: "trades",
			Evidence: []historicalmarket.ResolutionEvidence{secondEvidence, window.Evidence(second.OpenTime, second.CloseTime, evidence)},
		}, nil
	}
	return adaptiveCloseDecision{}, nil
}

func appendTradeToPartialMinute(partial, minute *Bar, trade *historicalmarket.ReplayTrade) {
	if partial.OpenTime == 0 {
		*partial = Bar{Symbol: minute.Symbol, Interval: minute.Interval, OpenTime: minute.OpenTime, CloseTime: trade.TradeTime, Open: trade.Price, High: trade.Price, Low: trade.Price, Close: trade.Price}
	} else {
		partial.CloseTime = trade.TradeTime
		if trade.Price > partial.High {
			partial.High = trade.Price
		}
		if trade.Price < partial.Low {
			partial.Low = trade.Price
		}
		partial.Close = trade.Price
	}
	partial.Volume += trade.Quantity
	partial.QuoteVolume += trade.QuoteQuantity
	partial.TradeCount++
	if !trade.IsBuyerMaker {
		partial.TakerBuyQuoteVolume += trade.QuoteQuantity
	}
}

func appendSecondToPartialMinute(partial Bar, minute Bar, second historicalmarket.Kline) Bar {
	if partial.OpenTime == 0 {
		return Bar{
			Symbol: minute.Symbol, Interval: minute.Interval, OpenTime: minute.OpenTime, CloseTime: second.CloseTime,
			Open: second.Open, High: second.High, Low: second.Low, Close: second.Close,
			Volume: second.Volume, QuoteVolume: second.QuoteVolume, TradeCount: second.TradeCount,
			TakerBuyQuoteVolume: second.TakerBuyQuoteVolume,
		}
	}
	partial.CloseTime = second.CloseTime
	if second.High > partial.High {
		partial.High = second.High
	}
	if second.Low < partial.Low {
		partial.Low = second.Low
	}
	partial.Close = second.Close
	partial.Volume += second.Volume
	partial.QuoteVolume += second.QuoteVolume
	partial.TradeCount += second.TradeCount
	partial.TakerBuyQuoteVolume += second.TakerBuyQuoteVolume
	return partial
}

func adaptiveCloseAction(decision adaptiveCloseDecision, side string) PendingAction {
	return PendingAction{
		Action: "close", Side: side, StrategyName: decision.Rule.Name, StrategyType: decision.Rule.Type,
		StrategyHash: strategyservice.RuleHash(decision.Rule.Code), ExitReason: decision.Reason,
		SignalTime: decision.SignalTime, MarketCondition: decision.Condition,
	}
}
