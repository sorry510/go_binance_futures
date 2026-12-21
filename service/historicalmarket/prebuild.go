package historicalmarket

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// PrebuildStats counts only completed minutes. A failed or cancelled run
// can be resumed without re-encoding already verified blocks.
type PrebuildStats struct {
	Built, Reused, Empty int
}

// PrebuildTradeDay prepares a UTC day from a local verified USDT-M archive.
// Never download a missing ZIP or consult a strategy, SQL or trading API.
func (c *PublicDataClient) PrebuildTradeDay(ctx context.Context, symbol string, day time.Time) (PrebuildStats, error) {
	var result PrebuildStats
	if c.ownsCacheDir {
		return result, fmt.Errorf("persistent archive directory required")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	day = day.UTC().Truncate(24 * time.Hour)
	spec := PublicDataArchiveSpec{Kind: ArchiveKindTrades, Period: ArchivePeriodDaily, Symbol: symbol, Date: day}
	url, err := c.ArchiveURL(spec)
	if err != nil {
		return result, err
	}
	archive, ok := c.cachedArchive(spec, url)
	if !ok {
		return result, fmt.Errorf("missing or invalid verified local archive for %s %s", symbol, day.Format(time.DateOnly))
	}
	var reader frameReader
	defer reader.close()
	for minute := 0; minute < 1440; minute++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		start := day.UnixMilli() + int64(minute)*60000
		key := minuteKey{MarketFuturesUSDT, symbol, url, archive.SHA256, start}
		if reader.read(archive.Path, key, frameBatch) != nil {
			result.Reused++
			continue
		}
		rows, err := c.parseTrades(ctx, archive, start, start+59999, true)
		if err != nil {
			return result, err
		}
		if len(rows) == 0 {
			result.Empty++
			continue
		}
		if len(rows) > maxFrameRows {
			return result, fmt.Errorf("minute %d exceeds binary block limit", start)
		}
		frame := newDerivedMinute(ctx, key, rows)
		if err := ctx.Err(); err != nil {
			return result, err
		}
		writeBinaryMinute(archive.Path, key, encodeFrame(frame), c.maxCacheBytes)
		if readBinaryMinute(archive.Path, key) == nil {
			return result, fmt.Errorf("cannot verify binary minute %d after writing, check cache capacity and permissions", start)
		}
		result.Built++
	}
	return result, nil
}

// Consume private parser output. Child evidence needs a different source
// range from its parent, so derive the bars before updating the trade refs.
func newDerivedMinute(ctx context.Context, key minuteKey, rows []PublicDataTrade) *minuteTradeSnapshot {
	f := &minuteTradeSnapshot{market: key.market, symbol: key.symbol, start: key.start, end: key.start + 59999, rows: packMinuteTrades(rows), archiveURL: key.url, archiveSHA: key.sha}
	ref := key.url + "#sha256=" + key.sha + "&" + resolutionRangeTag(f.start, f.end)
	f.derived = deriveSeconds(rows, ref, f.start, f.end)
	f.prepareEvidence(ctx, rows)
	return f
}
