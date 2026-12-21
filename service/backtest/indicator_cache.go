package backtest

import (
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync"

	"go_binance_futures/feature/strategy/line"
	"go_binance_futures/technology"

	"github.com/expr-lang/expr/ast"
)

type cachedKLinePrice struct {
	columns     replayColumns
	completed   int
	windowStart int64
	limit       int
	value       line.KLinePrice
}

type cachedIndicatorValue struct {
	windowStart int64
	value       interface{}
}

type cachedCurrentEMA struct {
	windowStart int64
	interval    string
	period      int
	value       line.ConfigData
}

type cachedCurrentRSI struct {
	windowStart   int64
	interval      string
	period        int
	previousClose float64
	avgGain       float64
	avgLoss       float64
	value         line.ConfigData
}

type cachedCurrentADX struct {
	windowStart     int64
	interval        string
	period          int
	previousHigh    float64
	previousLow     float64
	previousClose   float64
	previousADX     float64
	smoothedTR      float64
	smoothedPlusDM  float64
	smoothedMinusDM float64
	value           line.ADXConfigData
}

type cachedCurrentROC struct {
	windowStart int64
	interval    string
	period      int
	value       line.ConfigData
}

type cachedCurrentBOLL struct {
	windowStart int64
	interval    string
	period      int
	stdDev      float64
	value       line.ConfigData
}

type cachedCurrentDonchian struct {
	windowStart int64
	interval    string
	period      int
	value       line.ConfigData
}

type cachedCurrentKC struct {
	windowStart   int64
	interval      string
	period        int
	multiplier    float64
	previousClose float64
	previousATR   float64
	value         line.ConfigData
}

type cachedCurrentSupertrend struct {
	windowStart        int64
	interval           string
	period             int
	multiplier         float64
	previousClose      float64
	previousATR        float64
	previousFinalUpper float64
	previousFinalLower float64
	previousTrend      float64
	value              line.SupertrendConfigData
}

type indicatorTask struct {
	group       string
	item        technology.IndicatorConfig
	price       line.KLinePrice
	cacheable   bool
	windowStart int64
}

type indicatorTaskResult struct {
	value interface{}
	err   error
}

type indicatorGroup struct {
	name  string
	items []technology.IndicatorConfig
}

func (builder *historicalEnvironment) indicatorGroups() []indicatorGroup {
	if builder.indicatorGroupsCache != nil {
		return builder.indicatorGroupsCache
	}
	return []indicatorGroup{
		{"ma", builder.technology.MA}, {"ema", builder.technology.EMA}, {"macd", builder.technology.MACD},
		{"rsi", builder.technology.RSI}, {"kc", builder.technology.KC}, {"boll", builder.technology.BOLL},
		{"atr", builder.technology.ATR}, {"adx", builder.technology.ADX}, {"mfi", builder.technology.MFI},
		{"obv", builder.technology.OBV}, {"cci", builder.technology.CCI}, {"roc", builder.technology.ROC},
		{"kdj", builder.technology.KDJ}, {"supertrend", builder.technology.Supertrend}, {"donchian", builder.technology.Donchian},
	}
}

func (builder *historicalEnvironment) enableStandardOptimizations(strategyJSON string) {
	builder.enableReplayRules(nil, strategyJSON)
}

func (builder *historicalEnvironment) enableReplayRules(rules []Rule, strategyJSON string) {
	builder.standardOptimizations = true
	if s := builder.scratch; s != nil {
		builder.replayKeys, builder.klinePriceCache, builder.indicatorCache = s.keys, s.prices, s.indicators
		builder.indicatorPricesScratch, builder.indicatorCachedScratch = s.inputs, s.values
		builder.indicatorTasksScratch, builder.indicatorResultsScratch = s.tasks, s.results
	} else {
		builder.replayKeys = make(map[string]string, len(builder.dataset.Intervals))
		builder.klinePriceCache = make(map[string]cachedKLinePrice)
		builder.indicatorCache = make(map[string]cachedIndicatorValue)
		builder.indicatorPricesScratch = make(map[string]line.KLinePrice)
		builder.indicatorCachedScratch = make(map[string]interface{})
	}
	for _, interval := range builder.dataset.Intervals {
		builder.replayKeys[interval] = BarSeriesKey(builder.dataset.Symbol, interval)
	}
	builder.indicatorGroupsCache = builder.indicatorGroups()
	if !builder.adaptiveOptimized || builder.indicatorCacheable == nil {
		builder.indicatorCacheable = indicatorCacheability(rules, strategyJSON, builder.technology)
	}
}

func analyzeCompletedIndicatorCacheability(strategyJSON string, config technology.TechnologyConfig) map[string]bool {
	return indicatorCacheability(nil, strategyJSON, config)
}

func indicatorCacheability(rules []Rule, strategyJSON string, config technology.TechnologyConfig) map[string]bool {
	return bindingCacheability(rules, strategyJSON, config, nil)
}
func bindingCacheability(rules []Rule, strategyJSON string, config technology.TechnologyConfig, plan *bindingPlan) map[string]bool {
	names := make(map[string]struct{})
	groups := [][]technology.IndicatorConfig{config.MA, config.EMA, config.MACD, config.RSI, config.KC, config.BOLL, config.ATR, config.ADX, config.MFI, config.OBV, config.CCI, config.ROC, config.KDJ, config.Supertrend, config.Donchian}
	for _, group := range groups {
		for _, item := range group {
			if item.Enable {
				names[item.Name] = struct{}{}
			}
		}
	}
	result := make(map[string]bool, len(names))
	for name := range names {
		result[name] = true
	}
	if rules == nil && json.Unmarshal([]byte(strategyJSON), &rules) != nil {
		for name := range result {
			result[name] = false
		}
		return result
	}
	for _, rule := range rules {
		if !rule.Enable {
			continue
		}
		if plan != nil {
			inspectIndicatorNode(plan.nodes[rule.Code], names, result, nil)
			continue
		}
		tree, err := parseReplayRule(rule.Code)
		if err != nil {
			for name := range result {
				result[name] = false
			}
			return result
		}
		inspectIndicatorNode(tree.Node, names, result, nil)
	}
	return result
}

func inspectIndicatorNode(node ast.Node, names map[string]struct{}, result map[string]bool, limits map[string]int) {
	if node == nil {
		return
	}
	if name, index, ok := indicatorIndexedAccess(node, names); ok {
		if limits != nil && index > 0 && index < 1<<20 {
			limits[name] = max(limits[name], index+1)
		} else if limits != nil {
			result[name] = false
		}
		if index < 1 {
			result[name] = false
		}
		return
	}
	if name, from, ok := indicatorSliceAccess(node, names); ok {
		slice := node.(*ast.SliceNode)
		inspectIndicatorNode(slice.From, names, result, limits)
		inspectIndicatorNode(slice.To, names, result, limits)
		if from < 1 || limits != nil {
			result[name] = false
		}
		return
	}
	switch n := node.(type) {
	case *ast.IdentifierNode:
		if limits != nil && n.Value == "$env" {
			clear(result)
		}
		if _, ok := names[n.Value]; ok {
			result[n.Value] = false
		}
	case *ast.UnaryNode:
		inspectIndicatorNode(n.Node, names, result, limits)
	case *ast.BinaryNode:
		inspectIndicatorNode(n.Left, names, result, limits)
		inspectIndicatorNode(n.Right, names, result, limits)
	case *ast.ChainNode:
		inspectIndicatorNode(n.Node, names, result, limits)
	case *ast.MemberNode:
		inspectIndicatorNode(n.Node, names, result, limits)
		inspectIndicatorNode(n.Property, names, result, limits)
	case *ast.SliceNode:
		inspectIndicatorNode(n.Node, names, result, limits)
		inspectIndicatorNode(n.From, names, result, limits)
		inspectIndicatorNode(n.To, names, result, limits)
	case *ast.CallNode:
		inspectIndicatorNode(n.Callee, names, result, limits)
		for _, arg := range n.Arguments {
			inspectIndicatorNode(arg, names, result, limits)
		}
	case *ast.BuiltinNode:
		// The forming price changes values, but not the number of outputs.
		if n.Name == "len" && len(n.Arguments) == 1 {
			if name, ok := indicatorFieldBase(n.Arguments[0], names); ok {
				if limits != nil {
					result[name] = false
				}
				return
			}
		}
		for _, arg := range n.Arguments {
			inspectIndicatorNode(arg, names, result, limits)
		}
	case *ast.PredicateNode:
		inspectIndicatorNode(n.Node, names, result, limits)
	case *ast.VariableDeclaratorNode:
		inspectIndicatorNode(n.Value, names, result, limits)
		inspectIndicatorNode(n.Expr, names, result, limits)
	case *ast.SequenceNode:
		for _, child := range n.Nodes {
			inspectIndicatorNode(child, names, result, limits)
		}
	case *ast.ConditionalNode:
		inspectIndicatorNode(n.Cond, names, result, limits)
		inspectIndicatorNode(n.Exp1, names, result, limits)
		inspectIndicatorNode(n.Exp2, names, result, limits)
	case *ast.ArrayNode:
		for _, child := range n.Nodes {
			inspectIndicatorNode(child, names, result, limits)
		}
	case *ast.MapNode:
		for _, pair := range n.Pairs {
			inspectIndicatorNode(pair, names, result, limits)
		}
	case *ast.PairNode:
		inspectIndicatorNode(n.Key, names, result, limits)
		inspectIndicatorNode(n.Value, names, result, limits)
	case *ast.IntegerNode, *ast.FloatNode, *ast.BoolNode, *ast.StringNode, *ast.NilNode, *ast.PointerNode:
	default:
		if limits != nil {
			clear(result)
		}
	}
}

func indicatorIndexedAccess(node ast.Node, names map[string]struct{}) (string, int, bool) {
	member, ok := node.(*ast.MemberNode)
	if !ok {
		return "", 0, false
	}
	index, ok := member.Property.(*ast.IntegerNode)
	if !ok {
		return "", 0, false
	}
	name, ok := indicatorFieldBase(member.Node, names)
	if !ok {
		return "", 0, false
	}
	return name, index.Value, true
}

func indicatorSliceAccess(node ast.Node, names map[string]struct{}) (string, int, bool) {
	slice, ok := node.(*ast.SliceNode)
	if !ok {
		return "", 0, false
	}
	name, ok := indicatorFieldBase(slice.Node, names)
	if !ok {
		return "", 0, false
	}
	from, ok := slice.From.(*ast.IntegerNode)
	if !ok {
		return name, 0, true
	}
	if slice.To != nil {
		if _, ok := slice.To.(*ast.IntegerNode); !ok {
			return name, 0, true
		}
	}
	return name, from.Value, true
}

func indicatorFieldBase(node ast.Node, names map[string]struct{}) (string, bool) {
	field, ok := node.(*ast.MemberNode)
	if !ok {
		return "", false
	}
	identifier, ok := field.Node.(*ast.IdentifierNode)
	if !ok {
		return "", false
	}
	if _, ok := names[identifier.Value]; !ok {
		return "", false
	}
	if _, ok := field.Property.(*ast.StringNode); !ok {
		return "", false
	}
	return identifier.Value, true
}

func (builder *historicalEnvironment) indicatorWindowStart(interval string) (int64, bool) {
	overlay, ok := builder.overlays[builder.replayKey(interval)]
	if !ok || overlay.OpenTime <= 0 {
		return 0, false
	}
	return overlay.OpenTime, true
}

func (builder *historicalEnvironment) cachedKlinePriceSeries(interval string, asOf int64) line.KLinePrice {
	if !builder.standardOptimizations {
		return builder.klinePriceSeries(builder.dataset.Symbol, interval, asOf, builder.warmupBars)
	}
	windowStart, ok := builder.indicatorWindowStart(interval)
	if !ok {
		return builder.klinePriceSeries(builder.dataset.Symbol, interval, asOf, builder.warmupBars)
	}
	entry, exists := builder.klinePriceCache[interval]
	key := builder.replayKey(interval)
	overlay := builder.overlays[key]
	if !exists || entry.windowStart != windowStart || entry.limit != builder.warmupBars || len(entry.value.Close) == 0 {
		// Shift the full window by the number of newly completed bars.
		// The finished exchange bar can differ from the last minute overlay.
		completed := 0
		if builder.entry != nil || builder.replayBuffers != nil {
			rows := builder.dataset.Bars[key]
			// The normal replay advances by one or a few rows. Bound the
			// sequential probe so large jumps still use binary search.
			completed = entry.completed
			if completed > len(rows) || (completed > 0 && rows[completed-1].CloseTime > asOf) {
				completed = 0
			}
			stop := min(completed+8, len(rows))
			for completed < stop && rows[completed].CloseTime <= asOf {
				completed++
			}
			if completed < len(rows) && rows[completed].CloseTime <= asOf {
				completed += sort.Search(len(rows)-completed, func(i int) bool { return rows[completed+i].CloseTime > asOf })
			}
			if completed > 0 && rows[completed-1].OpenTime == windowStart {
				completed--
			}
			delta := completed - entry.completed
			if exists && delta > 0 && delta < entry.limit && entry.limit == builder.warmupBars && len(entry.value.Close) == entry.limit && rows[entry.completed].OpenTime == entry.windowStart {
				if entry.columns.data == nil && builder.scratch != nil {
					entry.columns.data = builder.scratch.floats(16 * entry.limit)
				}
				p := entry.columns.advance(entry.value, delta)
				entry.value = p
				for j := 1; j <= delta; j++ {
					row := rows[completed-j]
					setReplayPrice(p, j, row, builder.cachedKlineQPSDurationSeconds(row))
				}
				setReplayPrice(p, 0, overlay, builder.cachedKlineQPSDurationSeconds(overlay))
				entry.completed = completed
				entry.windowStart = windowStart
				builder.klinePriceCache[interval] = entry
				return p
			}
		}
		value := builder.klinePriceSeries(builder.dataset.Symbol, interval, asOf, builder.warmupBars)
		builder.klinePriceCache[interval] = cachedKLinePrice{completed: completed, windowStart: windowStart, limit: builder.warmupBars, value: value}
		return value
	}
	setReplayPrice(entry.value, 0, overlay, builder.cachedKlineQPSDurationSeconds(overlay))
	return entry.value
}

func setReplayPrice(p line.KLinePrice, i int, bar Bar, seconds float64) {
	p.High[i], p.Low[i], p.Close[i], p.Open[i] = bar.High, bar.Low, bar.Close, bar.Open
	p.Amount[i], p.TakerBuyAmount[i] = bar.QuoteVolume, bar.TakerBuyQuoteVolume
	p.TakerBuyRatio[i], p.Qps[i] = 0, 0
	if bar.QuoteVolume > 0 {
		p.TakerBuyRatio[i] = bar.TakerBuyQuoteVolume / bar.QuoteVolume
	}
	if seconds > 0 {
		p.Qps[i] = bar.QuoteVolume / seconds
	}
}

func (builder *historicalEnvironment) addIndicatorsOptimized(env map[string]interface{}, asOf int64) error {
	prices := builder.indicatorPricesScratch
	for key := range prices {
		delete(prices, key)
	}
	tasks := builder.indicatorTasksScratch[:0]
	cachedValues := builder.indicatorCachedScratch
	for key := range cachedValues {
		delete(cachedValues, key)
	}
	groups := builder.indicatorGroupsCache
	for _, group := range groups {
		for _, item := range group.items {
			if !item.Enable {
				continue
			}
			p, ok := prices[item.KlineInterval]
			if !ok {
				p = builder.cachedKlinePriceSeries(item.KlineInterval, asOf)
				if len(p.Close) == 0 {
					return fmt.Errorf("%w: indicator %s has no visible bars", ErrInsufficientHistoricalBars, item.Name)
				}
				prices[item.KlineInterval] = p
				env["kline_"+item.KlineInterval] = p
			}
			windowStart, hasWindow := builder.indicatorWindowStart(item.KlineInterval)
			cacheable := hasWindow && builder.indicatorCacheable[item.Name]
			if cacheable {
				if cached, ok := builder.indicatorCache[item.Name]; ok && cached.windowStart == windowStart {
					cachedValues[item.Name] = cached.value
					continue
				}
			}
			tasks = append(tasks, indicatorTask{group: group.name, item: item, price: p, cacheable: cacheable, windowStart: windowStart})
		}
	}
	builder.indicatorTasksScratch = tasks
	results := builder.runIndicatorTasks(tasks)
	resultIndex := 0
	for _, group := range groups {
		for _, item := range group.items {
			if !item.Enable {
				continue
			}
			if value, ok := cachedValues[item.Name]; ok {
				env[item.Name] = value
				continue
			}
			task := tasks[resultIndex]
			result := results[resultIndex]
			resultIndex++
			if result.err != nil {
				return fmt.Errorf("%w: indicator %s warmup at %d: %v", ErrInsufficientHistoricalBars, item.Name, asOf, result.err)
			}
			env[item.Name] = result.value
			if task.cacheable {
				builder.indicatorCache[item.Name] = cachedIndicatorValue{windowStart: task.windowStart, value: result.value}
			}
		}
	}
	return nil
}

func (builder *historicalEnvironment) runIndicatorTasks(tasks []indicatorTask) []indicatorTaskResult {
	if cap(builder.indicatorResultsScratch) < len(tasks) {
		builder.indicatorResultsScratch = make([]indicatorTaskResult, len(tasks))
	}
	results := builder.indicatorResultsScratch[:len(tasks)]
	for i := range results {
		results[i] = indicatorTaskResult{}
	}
	if len(tasks) == 0 {
		return results
	}

	// Non-cacheable indicators depend on the current forming bar and therefore
	// run every replay minute. Their windows are intentionally small; spawning a
	// worker pool every minute costs more than the indicator calculation itself.
	// Keep them on the caller goroutine. Parallelism is reserved for completed-
	// indicator cache misses, which only happen at higher-interval boundaries.
	parallel := builder.indicatorParallelScratch[:0]
	for i := range tasks {
		if !tasks[i].cacheable {
			// These kernels only depend on the completed seed and the observed
			// partial candle. Keep other intrabar calculations on the full path.
			if builder.adaptiveOptimized && builder.intrabarTickerAsOf != 0 {
				switch tasks[i].group {
				case "ema", "rsi", "adx":
				default:
					results[i].value, results[i].err = builder.replayIndicator(tasks[i])
					continue
				}
			}
			results[i].value, results[i].err = builder.currentIndicator(tasks[i])
			continue
		}
		parallel = append(parallel, i)
	}
	builder.indicatorParallelScratch = parallel
	if len(parallel) == 0 {
		return results
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 4 {
		workers = 4
	}
	if workers > len(parallel) {
		workers = len(parallel)
	}
	if workers <= 1 || len(parallel) < 2 || (builder.replayBuffers != nil && (builder.warmupBars <= 256 || (builder.adaptiveOptimized && len(parallel) <= 4 && builder.warmupBars <= 1024))) {
		for _, index := range parallel {
			results[index].value, results[index].err = builder.replayIndicator(tasks[index])
		}
		return results
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for index := range jobs {
				results[index].value, results[index].err = builder.replayIndicator(tasks[index])
			}
		}()
	}
	for _, index := range parallel {
		jobs <- index
	}
	close(jobs)
	wg.Wait()
	return results
}

func (builder *historicalEnvironment) calculateCurrentROCValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || item.Period <= 0 || len(p.Close) <= item.Period {
		return calculateIndicatorValue(task)
	}
	entry, ok := builder.currentROCCache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || len(entry.value.Data) == 0 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ConfigData)
		if !ok || len(config.Data) == 0 {
			return value, nil
		}
		if builder.currentROCCache == nil {
			builder.currentROCCache = make(map[string]cachedCurrentROC)
		}
		builder.currentROCCache[item.Name] = cachedCurrentROC{windowStart: task.windowStart, interval: item.KlineInterval, period: item.Period, value: config}
		return config, nil
	}
	previousClose := p.Close[item.Period]
	if previousClose == 0 {
		return calculateIndicatorValue(task)
	}
	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentROC) update(p line.KLinePrice) {
	previousClose := p.Close[entry.period]
	entry.value.Data[0] = (p.Close[0] - previousClose) / previousClose * 100
}

func (builder *historicalEnvironment) calculateCurrentBOLLValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || item.Period <= 0 || len(p.Close) < item.Period {
		return calculateIndicatorValue(task)
	}
	entry, ok := builder.currentBOLLCache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || entry.stdDev != item.StdDevMultiplier || len(entry.value.High) == 0 || len(entry.value.Mid) == 0 || len(entry.value.Low) == 0 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ConfigData)
		if !ok || len(config.High) == 0 || len(config.Mid) == 0 || len(config.Low) == 0 {
			return value, nil
		}
		if builder.currentBOLLCache == nil {
			builder.currentBOLLCache = make(map[string]cachedCurrentBOLL)
		}
		builder.currentBOLLCache[item.Name] = cachedCurrentBOLL{windowStart: task.windowStart, interval: item.KlineInterval, period: item.Period, stdDev: item.StdDevMultiplier, value: config}
		return config, nil
	}
	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentBOLL) update(p line.KLinePrice) {
	entry.value.High[0], entry.value.Mid[0], entry.value.Low[0] = bandAt(p.Close, entry.period, entry.stdDev)
}

func (builder *historicalEnvironment) calculateCurrentDonchianValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || item.Period <= 0 || len(p.High) < item.Period || len(p.Low) < item.Period {
		return calculateIndicatorValue(task)
	}
	entry, ok := builder.currentDonchianCache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || len(entry.value.High) == 0 || len(entry.value.Mid) == 0 || len(entry.value.Low) == 0 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ConfigData)
		if !ok || len(config.High) == 0 || len(config.Mid) == 0 || len(config.Low) == 0 {
			return value, nil
		}
		if builder.currentDonchianCache == nil {
			builder.currentDonchianCache = make(map[string]cachedCurrentDonchian)
		}
		builder.currentDonchianCache[item.Name] = cachedCurrentDonchian{windowStart: task.windowStart, interval: item.KlineInterval, period: item.Period, value: config}
		return config, nil
	}
	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentDonchian) update(p line.KLinePrice) {
	upper, lower := p.High[0], p.Low[0]
	for i := 1; i < entry.period; i++ {
		if p.High[i] > upper {
			upper = p.High[i]
		}
		if p.Low[i] < lower {
			lower = p.Low[i]
		}
	}
	entry.value.High[0] = upper
	entry.value.Low[0] = lower
	entry.value.Mid[0] = (upper + lower) / 2
}

func (builder *historicalEnvironment) calculateCurrentKCValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || item.Period <= 0 || len(p.High) < 2 || len(p.Low) < 2 || len(p.Close) < 2 {
		return calculateIndicatorValue(task)
	}
	entry, ok := builder.currentKCCache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || entry.multiplier != item.Multiplier || len(entry.value.High) < 2 || len(entry.value.Mid) < 2 || len(entry.value.Low) < 2 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ConfigData)
		if !ok || len(config.High) < 2 || len(config.Mid) < 2 || len(config.Low) < 2 {
			return value, nil
		}
		completedATR, err := line.CalculateAtr(p.High[1:], p.Low[1:], p.Close[1:], item.Period)
		if err != nil || len(completedATR) == 0 {
			return value, nil
		}
		if builder.currentKCCache == nil {
			builder.currentKCCache = make(map[string]cachedCurrentKC)
		}
		builder.currentKCCache[item.Name] = cachedCurrentKC{windowStart: task.windowStart, interval: item.KlineInterval, period: item.Period, multiplier: item.Multiplier, previousClose: p.Close[1], previousATR: completedATR[0], value: config}
		return config, nil
	}
	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentKC) update(p line.KLinePrice) {
	alpha := 2.0 / (float64(entry.period) + 1.0)
	middle := float64(alpha*p.Close[0]) + (1.0-alpha)*entry.value.Mid[1]
	trueRange := math.Max(p.High[0]-p.Low[0], math.Max(math.Abs(p.High[0]-entry.previousClose), math.Abs(p.Low[0]-entry.previousClose)))
	atr := (entry.previousATR*float64(entry.period-1) + trueRange) / float64(entry.period)
	entry.value.Mid[0] = middle
	entry.value.High[0] = middle + entry.multiplier*atr
	entry.value.Low[0] = middle - entry.multiplier*atr
}

func (builder *historicalEnvironment) calculateCurrentSupertrendValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || item.Period <= 0 || len(p.High) < 2 || len(p.Low) < 2 || len(p.Close) < 2 {
		return calculateIndicatorValue(task)
	}
	entry, ok := builder.currentSupertrendCache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || entry.multiplier != item.Multiplier || len(entry.value.Data) < 2 || len(entry.value.Trend) < 2 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.SupertrendConfigData)
		if !ok || len(config.Data) < 2 || len(config.Trend) < 2 {
			return value, nil
		}
		previousATR, previousUpper, previousLower, previousTrend, stateErr := completedSupertrendState(p.High[1:], p.Low[1:], p.Close[1:], item.Period, item.Multiplier)
		if stateErr != nil {
			return value, nil
		}
		if builder.currentSupertrendCache == nil {
			builder.currentSupertrendCache = make(map[string]cachedCurrentSupertrend)
		}
		builder.currentSupertrendCache[item.Name] = cachedCurrentSupertrend{windowStart: task.windowStart, interval: item.KlineInterval, period: item.Period, multiplier: item.Multiplier, previousClose: p.Close[1], previousATR: previousATR, previousFinalUpper: previousUpper, previousFinalLower: previousLower, previousTrend: previousTrend, value: config}
		return config, nil
	}
	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentSupertrend) update(p line.KLinePrice) {
	trueRange := math.Max(p.High[0]-p.Low[0], math.Max(math.Abs(p.High[0]-entry.previousClose), math.Abs(p.Low[0]-entry.previousClose)))
	atr := (entry.previousATR*float64(entry.period-1) + trueRange) / float64(entry.period)
	midpoint := (p.High[0] + p.Low[0]) / 2
	basicUpper := midpoint + entry.multiplier*atr
	basicLower := midpoint - entry.multiplier*atr
	finalUpper := entry.previousFinalUpper
	if basicUpper < entry.previousFinalUpper || entry.previousClose > entry.previousFinalUpper {
		finalUpper = basicUpper
	}
	finalLower := entry.previousFinalLower
	if basicLower > entry.previousFinalLower || entry.previousClose < entry.previousFinalLower {
		finalLower = basicLower
	}
	trend, data := entry.previousTrend, 0.0
	if entry.previousTrend < 0 {
		if p.Close[0] > finalUpper {
			trend = 1
			data = finalLower
		} else {
			trend = -1
			data = finalUpper
		}
	} else if p.Close[0] < finalLower {
		trend = -1
		data = finalUpper
	} else {
		trend = 1
		data = finalLower
	}
	entry.value.Data[0] = data
	entry.value.Trend[0] = trend
}

func completedSupertrendState(high, low, close []float64, period int, multiplier float64) (latestATR, finalUpper, finalLower, trend float64, err error) {
	if len(high) == 0 || len(high) != len(low) || len(high) != len(close) {
		return 0, 0, 0, 0, fmt.Errorf("invalid completed Supertrend price slices")
	}
	atrNewestFirst, err := line.CalculateAtr(high, low, close, period)
	if err != nil || len(atrNewestFirst) == 0 {
		return 0, 0, 0, 0, err
	}
	latestATR = atrNewestFirst[0]
	reverse := func(values []float64) []float64 {
		out := make([]float64, len(values))
		for i, value := range values {
			out[len(values)-1-i] = value
		}
		return out
	}
	chronologicalHigh := reverse(high)
	chronologicalLow := reverse(low)
	chronologicalClose := reverse(close)
	chronologicalATR := reverse(atrNewestFirst)
	for resultIndex := 0; resultIndex < len(chronologicalATR); resultIndex++ {
		priceIndex := period - 1 + resultIndex
		midpoint := (chronologicalHigh[priceIndex] + chronologicalLow[priceIndex]) / 2
		basicUpper := midpoint + multiplier*chronologicalATR[resultIndex]
		basicLower := midpoint - multiplier*chronologicalATR[resultIndex]
		if resultIndex == 0 {
			finalUpper = basicUpper
			finalLower = basicLower
			if chronologicalClose[priceIndex] >= midpoint {
				trend = 1
			} else {
				trend = -1
			}
			continue
		}
		previousClose := chronologicalClose[priceIndex-1]
		previousUpper, previousLower, previousTrend := finalUpper, finalLower, trend
		if basicUpper < previousUpper || previousClose > previousUpper {
			finalUpper = basicUpper
		} else {
			finalUpper = previousUpper
		}
		if basicLower > previousLower || previousClose < previousLower {
			finalLower = basicLower
		} else {
			finalLower = previousLower
		}
		if previousTrend < 0 {
			if chronologicalClose[priceIndex] > finalUpper {
				trend = 1
			} else {
				trend = -1
			}
		} else if chronologicalClose[priceIndex] < finalLower {
			trend = -1
		} else {
			trend = 1
		}
	}
	return latestATR, finalUpper, finalLower, trend, nil
}

func (builder *historicalEnvironment) calculateCurrentEMAValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || len(p.Close) == 0 {
		return calculateIndicatorValue(task)
	}

	entry, ok := builder.currentEMACache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || len(entry.value.Data) < 2 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ConfigData)
		if !ok || len(config.Data) < 2 {
			return value, nil
		}
		if builder.currentEMACache == nil {
			builder.currentEMACache = make(map[string]cachedCurrentEMA)
		}
		builder.currentEMACache[item.Name] = cachedCurrentEMA{
			windowStart: task.windowStart,
			interval:    item.KlineInterval,
			period:      item.Period,
			value:       config,
		}
		return config, nil
	}

	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentEMA) update(p line.KLinePrice) {
	alpha := 2.0 / (float64(entry.period) + 1.0)
	entry.value.Data[0] = float64(alpha*p.Close[0]) + (1.0-alpha)*entry.value.Data[1]
}

func (builder *historicalEnvironment) calculateCurrentRSIValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || len(p.Close) < 2 {
		return calculateIndicatorValue(task)
	}

	entry, ok := builder.currentRSICache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || len(entry.value.Data) < 2 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ConfigData)
		if !ok || len(config.Data) < 2 {
			return value, nil
		}
		var avgGain, avgLoss float64
		if slot := builder.replayBuffers[item.Name]; slot != nil && slot.buf != nil && slot.buf.seeded {
			buf := slot.buf
			avgGain, avgLoss = buf.seed[0], buf.seed[1]
		} else {
			avgGain, avgLoss, err = completedRSIState(p.Close[1:], item.Period)
		}
		if err != nil {
			return value, nil // full calculation succeeded; keep the legacy result if state caching is unavailable
		}
		if builder.currentRSICache == nil {
			builder.currentRSICache = make(map[string]cachedCurrentRSI)
		}
		builder.currentRSICache[item.Name] = cachedCurrentRSI{
			windowStart:   task.windowStart,
			interval:      item.KlineInterval,
			period:        item.Period,
			previousClose: p.Close[1],
			avgGain:       avgGain,
			avgLoss:       avgLoss,
			value:         config,
		}
		return config, nil
	}

	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentRSI) update(p line.KLinePrice) {
	gain, loss := 0.0, 0.0
	diff := p.Close[0] - entry.previousClose
	if diff > 0 {
		gain = diff
	} else {
		loss = math.Abs(diff)
	}
	period := float64(entry.period)
	avgGain := ((entry.avgGain * float64(entry.period-1)) + gain) / period
	avgLoss := ((entry.avgLoss * float64(entry.period-1)) + loss) / period
	entry.value.Data[0] = rsiValue(avgGain, avgLoss)
}

func completedRSIState(prices []float64, period int) (float64, float64, error) {
	if period <= 0 || len(prices) <= period {
		return 0, 0, fmt.Errorf("insufficient data for RSI state period %d: got %d values", period, len(prices))
	}
	reversed := make([]float64, len(prices))
	for i, value := range prices {
		reversed[len(prices)-1-i] = value
	}
	gains := make([]float64, len(reversed)-1)
	losses := make([]float64, len(reversed)-1)
	for i := 1; i < len(reversed); i++ {
		diff := reversed[i] - reversed[i-1]
		if diff > 0 {
			gains[i-1] = diff
		} else {
			losses[i-1] = math.Abs(diff)
		}
	}
	var sumGains, sumLosses float64
	for i := 0; i < period; i++ {
		sumGains += gains[i]
		sumLosses += losses[i]
	}
	avgGain := sumGains / float64(period)
	avgLoss := sumLosses / float64(period)
	for i := period; i < len(gains); i++ {
		avgGain = ((avgGain * float64(period-1)) + gains[i]) / float64(period)
		avgLoss = ((avgLoss * float64(period-1)) + losses[i]) / float64(period)
	}
	return avgGain, avgLoss, nil
}

func rsiValue(avgGain, avgLoss float64) float64 {
	if avgGain == 0 && avgLoss == 0 {
		return 50
	}
	if avgLoss == 0 {
		return 100
	}
	if avgGain == 0 {
		return 0
	}
	rs := avgGain / avgLoss
	return 100 - (100 / (1 + rs))
}

func (builder *historicalEnvironment) calculateCurrentADXValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	if !builder.standardOptimizations || len(p.High) < 2 || len(p.Low) < 2 || len(p.Close) < 2 {
		return calculateIndicatorValue(task)
	}

	entry, ok := builder.currentADXCache[item.Name]
	if !ok || entry.windowStart != task.windowStart || entry.interval != item.KlineInterval || entry.period != item.Period || len(entry.value.ADX) < 2 || len(entry.value.PlusDI) < 2 || len(entry.value.MinusDI) < 2 {
		value, err := builder.replayIndicator(task)
		if err != nil {
			return value, err
		}
		config, ok := value.(line.ADXConfigData)
		if !ok || len(config.ADX) < 2 || len(config.PlusDI) < 2 || len(config.MinusDI) < 2 {
			return value, nil
		}
		var smoothedTR, smoothedPlusDM, smoothedMinusDM float64
		if slot := builder.replayBuffers[item.Name]; slot != nil && slot.buf != nil && slot.buf.seeded {
			buf := slot.buf
			smoothedTR, smoothedPlusDM, smoothedMinusDM = buf.seed[0], buf.seed[1], buf.seed[2]
		} else {
			smoothedTR, smoothedPlusDM, smoothedMinusDM, err = completedADXDirectionalState(p.High[1:], p.Low[1:], p.Close[1:], item.Period)
		}
		if err != nil {
			return value, nil // preserve the legacy value if state caching is unavailable
		}
		if builder.currentADXCache == nil {
			builder.currentADXCache = make(map[string]cachedCurrentADX)
		}
		builder.currentADXCache[item.Name] = cachedCurrentADX{
			windowStart:     task.windowStart,
			interval:        item.KlineInterval,
			period:          item.Period,
			previousHigh:    p.High[1],
			previousLow:     p.Low[1],
			previousClose:   p.Close[1],
			previousADX:     config.ADX[1],
			smoothedTR:      smoothedTR,
			smoothedPlusDM:  smoothedPlusDM,
			smoothedMinusDM: smoothedMinusDM,
			value:           config,
		}
		return config, nil
	}

	entry.update(p)
	return entry.value, nil
}

func (entry *cachedCurrentADX) update(p line.KLinePrice) {
	trueRange := math.Max(p.High[0]-p.Low[0], math.Max(math.Abs(p.High[0]-entry.previousClose), math.Abs(p.Low[0]-entry.previousClose)))
	upMove := p.High[0] - entry.previousHigh
	downMove := entry.previousLow - p.Low[0]
	plusDM, minusDM := 0.0, 0.0
	if upMove > downMove && upMove > 0 {
		plusDM = upMove
	} else if downMove > upMove && downMove > 0 {
		minusDM = downMove
	}
	period := float64(entry.period)
	smoothedTR := (entry.smoothedTR*float64(entry.period-1) + trueRange) / period
	smoothedPlusDM := (entry.smoothedPlusDM*float64(entry.period-1) + plusDM) / period
	smoothedMinusDM := (entry.smoothedMinusDM*float64(entry.period-1) + minusDM) / period
	plusDI, minusDI, dx := 0.0, 0.0, 0.0
	if smoothedTR != 0 {
		plusDI = 100 * smoothedPlusDM / smoothedTR
		minusDI = 100 * smoothedMinusDM / smoothedTR
		directionalSum := plusDI + minusDI
		if directionalSum > 0 {
			dx = 100 * math.Abs(plusDI-minusDI) / directionalSum
		}
	}
	entry.value.PlusDI[0] = plusDI
	entry.value.MinusDI[0] = minusDI
	entry.value.ADX[0] = (entry.previousADX*float64(entry.period-1) + dx) / period
}

func completedADXDirectionalState(high, low, close []float64, period int) (float64, float64, float64, error) {
	if period <= 0 || len(high) != len(low) || len(high) != len(close) || len(high) < period+2 {
		return 0, 0, 0, fmt.Errorf("insufficient data for ADX state period %d: got %d values", period, len(high))
	}
	directionalCount := len(high) - 1
	tr := make([]float64, directionalCount)
	plusDM := make([]float64, directionalCount)
	minusDM := make([]float64, directionalCount)
	for i := 0; i < directionalCount; i++ {
		hl := high[i] - low[i]
		hpc := math.Abs(high[i] - close[i+1])
		lpc := math.Abs(low[i] - close[i+1])
		tr[i] = math.Max(hl, math.Max(hpc, lpc))
		upMove := high[i] - high[i+1]
		downMove := low[i+1] - low[i]
		if upMove > downMove && upMove > 0 {
			plusDM[i] = upMove
		} else if downMove > upMove && downMove > 0 {
			minusDM[i] = downMove
		}
	}
	smoothedTR, err := wilderLatest(tr, period)
	if err != nil {
		return 0, 0, 0, err
	}
	smoothedPlusDM, err := wilderLatest(plusDM, period)
	if err != nil {
		return 0, 0, 0, err
	}
	smoothedMinusDM, err := wilderLatest(minusDM, period)
	if err != nil {
		return 0, 0, 0, err
	}
	return smoothedTR, smoothedPlusDM, smoothedMinusDM, nil
}

func wilderLatest(values []float64, period int) (float64, error) {
	if period <= 0 || len(values) < period {
		return 0, fmt.Errorf("insufficient data for Wilder state period %d: got %d values", period, len(values))
	}
	reversed := make([]float64, len(values))
	for i, value := range values {
		reversed[len(values)-1-i] = value
	}
	var sum float64
	for i := 0; i < period; i++ {
		sum += reversed[i]
	}
	latest := sum / float64(period)
	for i := period; i < len(reversed); i++ {
		latest = (latest*float64(period-1) + reversed[i]) / float64(period)
	}
	return latest, nil
}

func calculateIndicatorValue(task indicatorTask) (interface{}, error) {
	item, p := task.item, task.price
	switch task.group {
	case "ma":
		d, err := line.CalculateSimpleMovingAverage(p.Close, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "ema":
		d, err := line.CalculateExponentialMovingAverage(p.Close, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "macd":
		a, b, c, err := line.CalculateMACD(p.Close, item.FastPeriod, item.SlowPeriod, item.SignalPeriod)
		return line.MACDConfigData{KlineInterval: item.KlineInterval, FastPeriod: item.FastPeriod, SlowPeriod: item.SlowPeriod, SignalPeriod: item.SignalPeriod, DIF: a, DEA: b, Histogram: c}, err
	case "rsi":
		d, err := line.CalculateRSI(p.Close, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "kc":
		a, b, c, err := line.CalculateKeltnerChannels(p.High, p.Low, p.Close, item.Period, item.Multiplier)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Multiplier: item.Multiplier, High: a, Mid: b, Low: c}, err
	case "boll":
		a, b, c, err := line.CalculateBollingerBands(p.Close, item.Period, item.StdDevMultiplier)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, StdDevMultiplier: item.StdDevMultiplier, High: a, Mid: b, Low: c}, err
	case "atr":
		d, err := line.CalculateAtr(p.High, p.Low, p.Close, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "adx":
		a, b, c, err := line.CalculateADX(p.High, p.Low, p.Close, item.Period)
		return line.ADXConfigData{KlineInterval: item.KlineInterval, Period: item.Period, ADX: a, PlusDI: b, MinusDI: c}, err
	case "mfi":
		d, err := line.CalculateMFI(p.High, p.Low, p.Close, p.Amount, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "obv":
		d, err := line.CalculateOBV(p.Close, p.Amount)
		return line.OBVConfigData{KlineInterval: item.KlineInterval, Data: d}, err
	case "cci":
		d, err := line.CalculateCCI(p.High, p.Low, p.Close, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "roc":
		d, err := line.CalculateROC(p.Close, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Data: d}, err
	case "kdj":
		a, b, c, err := line.Kdj(p.High, p.Low, p.Close, item.Period, item.KPeriod, item.DPeriod)
		return line.KDJConfigData{KlineInterval: item.KlineInterval, Period: item.Period, KPeriod: item.KPeriod, DPeriod: item.DPeriod, K: a, D: b, J: c}, err
	case "supertrend":
		a, b, err := line.CalculateSupertrend(p.High, p.Low, p.Close, item.Period, item.Multiplier)
		return line.SupertrendConfigData{KlineInterval: item.KlineInterval, Period: item.Period, Multiplier: item.Multiplier, Data: a, Trend: b}, err
	case "donchian":
		a, b, c, err := line.CalculateDonchianChannels(p.High, p.Low, item.Period)
		return line.ConfigData{KlineInterval: item.KlineInterval, Period: item.Period, High: a, Mid: b, Low: c}, err
	default:
		return nil, fmt.Errorf("unsupported indicator group %q", task.group)
	}
}

func (builder *historicalEnvironment) currentIndicator(t indicatorTask) (any, error) {
	if t.windowStart > 0 {
		switch t.group {
		case "ema":
			return builder.calculateCurrentEMAValue(t)
		case "rsi":
			return builder.calculateCurrentRSIValue(t)
		case "adx":
			return builder.calculateCurrentADXValue(t)
		case "roc":
			return builder.calculateCurrentROCValue(t)
		case "boll":
			return builder.calculateCurrentBOLLValue(t)
		case "donchian":
			return builder.calculateCurrentDonchianValue(t)
		case "kc":
			return builder.calculateCurrentKCValue(t)
		case "supertrend":
			return builder.calculateCurrentSupertrendValue(t)

		}
	}
	return builder.replayIndicator(t)
}

// Bind a minute kernel to the seed of this exact rolling window.
func (b *historicalEnvironment) currentUpdate(t indicatorTask, value any) func(line.KLinePrice) {
	name, start := t.item.Name, t.windowStart
	switch t.group {
	case "ema":
		if e := b.currentEMACache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "rsi":
		if e := b.currentRSICache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "adx":
		if e := b.currentADXCache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "roc":
		if e := b.currentROCCache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "boll":
		if e := b.currentBOLLCache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "donchian":
		if e := b.currentDonchianCache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "kc":
		if e := b.currentKCCache[name]; e.windowStart == start && start > 0 {
			return e.update
		}
	case "supertrend":
		if e := b.currentSupertrendCache[name]; e.windowStart == start && start > 0 {
			return e.update
		}

	case "atr":
		data, ok := value.(line.ConfigData)
		if ok && len(data.Data) > 1 && t.item.Period > 0 {
			k := float64(t.item.Period)
			return func(p line.KLinePrice) { data.Data[0] = (data.Data[1]*(k-1) + trueRangeAt(&p, 0)) / k }
		}
	}
	return nil
}
