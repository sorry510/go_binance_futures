package historicalmarket

import (
	"container/list"
	"sync"
)

// ReplayTrade holds only the values needed for replay.
// The five string fields are constant within a verified archive range.
// Keep them on the frame instead of retaining millions of GC-visible pointers.
type ReplayTrade struct {
	TradeID, TradeTime             int64
	Price, Quantity, QuoteQuantity float64
	IsBuyerMaker                   bool
}

func packMinuteTrades(rows []PublicDataTrade) []ReplayTrade {
	out := make([]ReplayTrade, len(rows))
	for i := range rows {
		r := &rows[i]
		out[i] = ReplayTrade{r.TradeID, r.TradeTime, r.Price, r.Quantity, r.QuoteQuantity, r.IsBuyerMaker}
	}
	return out
}

type derivedSeconds struct {
	bars []Kline
	hash string
}

func deriveSeconds(trades []PublicDataTrade, sourceRef string, start, end int64) derivedSeconds {
	bars := aggregateTradesToSeconds(trades, start, end)
	ref := sourceRef + "&derived=trades&" + resolutionRangeTag(start, end)
	for i := range bars {
		bars[i].SourceRef = ref
	}
	return derivedSeconds{bars, klineEvidenceHash("second-from-trades", start, end, bars)}
}

// Only derived, read-only minutes are shared. Every lookup happens after
// checking sparse data and resolving the verified daily archive for this run.
// A new digest, data source, symbol, or minute always produces a different key.
type minuteKey struct {
	market, symbol, url, sha string
	start                    int64
}

type minuteCache struct {
	mu            sync.Mutex
	recent        list.List
	entries       map[minuteKey]*list.Element
	bytes, budget int
}

type cachedMinute struct {
	key   minuteKey
	frame *minuteTradeSnapshot
	size  int
}

var verifiedMinutes = minuteCache{budget: 160 << 20}

func (c *minuteCache) get(key minuteKey) *minuteTradeSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		c.recent.MoveToFront(e)
		return e.Value.(cachedMinute).frame
	}
	return nil
}

func (c *minuteCache) add(key minuteKey, frame *minuteTradeSnapshot) {
	// All strings in the parsed rows are shared across one minute. Account
	// for row capacity, strings, map/list overhead and up to 60 child hashes.
	size := 8192 + 56*cap(frame.rows) + cap(frame.packed) + 192*cap(frame.derived.bars) + 3*(len(key.url)+len(key.symbol)+len(key.sha))
	if size > c.budget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[minuteKey]*list.Element)
	}
	if prev := c.entries[key]; prev != nil {
		c.recent.MoveToFront(prev)
		return
	}
	for c.bytes+size > c.budget {
		old := c.recent.Remove(c.recent.Back()).(cachedMinute)
		delete(c.entries, old.key)
		c.bytes -= old.size
	}
	c.entries[key] = c.recent.PushFront(cachedMinute{key, frame, size})
	c.bytes += size
}
