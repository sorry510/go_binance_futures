package historicalmarket

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beego/beego/v2/core/config"
)

type ResolutionEvidence struct {
	Resolution    string `json:"resolution"`
	SourceRef     string `json:"source_ref,omitempty"`
	ArchiveURL    string `json:"archive_url,omitempty"`
	ArchiveSHA256 string `json:"archive_sha256,omitempty"`
	EvidenceHash  string `json:"evidence_hash"`
	Rows          int    `json:"rows"`
	CacheHit      bool   `json:"cache_hit"`
}

type ResolutionStats struct {
	SecondCacheHits      int   `json:"second_cache_hits"`
	TradeCacheHits       int   `json:"trade_cache_hits"`
	MinuteTradeReuseHits int   `json:"minute_trade_reuse_hits"`
	ArchiveCacheHits     int   `json:"archive_cache_hits"`
	ArchiveDownloads     int   `json:"archive_downloads"`
	DownloadBytes        int64 `json:"download_bytes"`
	ArchiveFetchMs       int64 `json:"archive_fetch_ms"`
	ArchiveDownloadMs    int64 `json:"archive_download_ms"`
	ArchiveParseMs       int64 `json:"archive_parse_ms"`
	SparseQueryMs        int64 `json:"sparse_query_ms"`
	ZipScannerOpens      int   `json:"zip_scanner_opens"`
	ZipScannerRewinds    int   `json:"zip_scanner_rewinds"`
}

type ResolutionProvider interface {
	MinuteBars(context.Context, string, string, string, int64, int64) ([]Kline, ResolutionEvidence, error)
	SecondBars(context.Context, string, string, int64, int64) ([]Kline, ResolutionEvidence, error)
	Trades(context.Context, string, string, int64, int64) ([]PublicDataTrade, ResolutionEvidence, error)
	Stats() ResolutionStats
	Close() error
}

type AdaptiveResolutionProvider struct {
	replayOnly              bool
	missingSeconds          PublicDataArchiveSpec
	sparse                  sparseBlock
	repo                    *Repository
	public                  *PublicDataClient
	mu                      sync.Mutex
	stats                   ResolutionStats
	archiveFetchDuration    time.Duration
	archiveDownloadDuration time.Duration
	archiveParseDuration    time.Duration
	sparseQueryDuration     time.Duration
	minuteTrades            *minuteTradeSnapshot
	writer                  frameWriter
	reader                  frameReader
	lastTradeArchive        PublicDataArchive
	writeSparse             bool // legacy constructor keeps writes; default backtest uses verified ZIP cache
}

// Each provider points at one fully verified active minute. The trades are
// already sorted by (TradeTime, TradeID) and are immutable after publication.
// This avoids reopening the daily ZIP for each child-second ROI check.
type minuteTradeSnapshot struct {
	market, symbol         string
	start, end             int64
	rows                   []ReplayTrade
	packed                 []byte
	columnar               bool
	derived                derivedSeconds
	archiveURL, archiveSHA string
	seconds                [60]string
	offsets                [61]int
	barIndex               [60]uint8
}

func DefaultAdaptiveResolutionProvider() (ResolutionProvider, error) {
	proxyURL, _ := config.String("binance::proxy_url")
	tempRootDir, _ := config.String("binance::public_data_cache_dir")
	if strings.TrimSpace(tempRootDir) == "" {
		tempRootDir = "./cache/tmp"
	}
	// Dedicated, bounded persistent ZIP cache. Never clean the temp root or
	// unrelated files, and never use UM archives for COIN-M.
	cacheGB, _ := config.Int("binance::public_data_cache_max_gb")
	downloadTimeoutMinutes, _ := config.Int("binance::public_data_download_timeout_minutes")
	client, err := NewPublicDataClient(PublicDataClientConfig{
		ProxyURL: proxyURL, CacheDir: filepath.Join(tempRootDir, "adaptive-um-archives"),
		BuildTradeFrames: true, MaxCacheBytes: adaptiveArchiveCacheMaxBytes(cacheGB),
		Timeout: adaptiveArchiveDownloadTimeout(downloadTimeoutMinutes),
	})
	if err != nil {
		return nil, err
	}
	provider, err := NewAdaptiveResolutionProvider(DefaultRepository(), client)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	// BT-3: read existing sparse rows but do not add newly fetched 1s/Trades
	// to MySQL once verified daily ZIP replay is available.
	provider.writeSparse = false
	return provider, nil
}

// adaptiveArchiveCacheMaxBytes interprets the conf limit in GiB. Missing,
// non-positive and unrepresentable values fall back to the 10 GiB default.
func adaptiveArchiveCacheMaxBytes(configuredGB int) int64 {
	const defaultGB int64 = 10
	const maxInt64 = int64(^uint64(0) >> 1)
	if configuredGB <= 0 || int64(configuredGB) > maxInt64/(1<<30) {
		return defaultGB << 30
	}
	return int64(configuredGB) << 30
}

// A larger per-request budget prevents slow daily Trades ZIPs from failing
// at the old five-minute HTTP client limit. Existing checksum verification
// and bounded retry behavior remain unchanged.
func adaptiveArchiveDownloadTimeout(minutes int) time.Duration {
	if minutes <= 0 {
		minutes = 10
	}
	if minutes > 60 {
		minutes = 60
	}
	return time.Duration(minutes) * time.Minute
}

func NewAdaptiveResolutionProvider(repo *Repository, public *PublicDataClient) (*AdaptiveResolutionProvider, error) {
	if repo == nil {
		return nil, fmt.Errorf("historical repository is required")
	}
	if public == nil {
		return nil, fmt.Errorf("public data client is required")
	}
	return &AdaptiveResolutionProvider{repo: repo, public: public, writeSparse: true}, nil
}

func (provider *AdaptiveResolutionProvider) SetActivity(activity func(string)) {
	if provider == nil || provider.public == nil {
		return
	}
	provider.public.SetActivity(activity)
}

func (provider *AdaptiveResolutionProvider) Close() error {
	if provider == nil || provider.public == nil {
		return nil
	}
	provider.mu.Lock()
	provider.minuteTrades = nil
	provider.lastTradeArchive = PublicDataArchive{}
	provider.replayOnly = false
	provider.mu.Unlock()
	provider.reader.close()
	provider.writer.close()
	return provider.public.Close()
}

func (provider *AdaptiveResolutionProvider) Stats() ResolutionStats {
	provider.mu.Lock()
	stats := provider.stats
	stats.ArchiveFetchMs = provider.archiveFetchDuration.Milliseconds()
	stats.ArchiveDownloadMs = provider.archiveDownloadDuration.Milliseconds()
	stats.ArchiveParseMs = provider.archiveParseDuration.Milliseconds()
	stats.SparseQueryMs = provider.sparseQueryDuration.Milliseconds()
	provider.mu.Unlock()
	if provider.public != nil {
		stats.ZipScannerOpens, stats.ZipScannerRewinds = provider.public.scannerStats()
	}
	return stats
}

func (provider *AdaptiveResolutionProvider) addSparseQuery(duration time.Duration) {
	provider.mu.Lock()
	provider.sparseQueryDuration += duration
	provider.mu.Unlock()
}

func (provider *AdaptiveResolutionProvider) addArchiveParse(duration time.Duration) {
	provider.mu.Lock()
	provider.archiveParseDuration += duration
	provider.mu.Unlock()
}

func (provider *AdaptiveResolutionProvider) MinuteBars(ctx context.Context, market, symbol, interval string, start, end int64) ([]Kline, ResolutionEvidence, error) {
	rows, err := provider.repo.LoadKlines(ctx, market, symbol, interval, start, end)
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	evidence := ResolutionEvidence{Resolution: interval, Rows: len(rows), EvidenceHash: klineEvidenceHash("minute", start, end, rows)}
	if len(rows) > 0 {
		evidence.SourceRef = rows[0].SourceRef
	}
	return rows, evidence, nil
}

// Public callers own their result. Only the read-only replay view may
// borrow the verified minute storage across concurrently running engines.
func (provider *AdaptiveResolutionProvider) SecondBars(ctx context.Context, market, symbol string, start, end int64) ([]Kline, ResolutionEvidence, error) {
	bars, e, err := provider.secondBars(ctx, market, symbol, start, end)
	if e.Resolution == "1s_from_trades" {
		bars = append([]Kline(nil), bars...)
	}
	return bars, e, err
}

func (provider *AdaptiveResolutionProvider) secondBars(ctx context.Context, market, symbol string, start, end int64) ([]Kline, ResolutionEvidence, error) {
	if err := validateRange(market, symbol, start, end); err != nil {
		return nil, ResolutionEvidence{}, err
	}
	// A completed candidate minute releases its trade frame before the next one.
	provider.mu.Lock()
	provider.minuteTrades = nil
	provider.mu.Unlock()
	queryStarted := time.Now()
	var local []Kline
	var err error
	if !provider.sparseBlockEmpty(ctx, market, symbol, start, end) {
		local, err = provider.repo.LoadSparseSecondBars(ctx, market, symbol, start, end)
	} else {
		err = ctx.Err()
	}
	provider.addSparseQuery(time.Since(queryStarted))
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	if sparseSecondRangeCached(local, start, end) {
		provider.mu.Lock()
		provider.stats.SecondCacheHits++
		provider.mu.Unlock()
		resolution := SparseSecondInterval
		hashKind := SparseSecondInterval
		sourceRef := ""
		archiveSHA := ""
		if len(local) > 0 {
			sourceRef = local[0].SourceRef
			archiveSHA = archiveHashFromSourceRef(sourceRef)
			if strings.Contains(sourceRef, "derived=trades") {
				resolution = "1s_from_trades"
				hashKind = "second-from-trades"
				if index := strings.Index(sourceRef, "&derived=trades"); index >= 0 {
					sourceRef = sourceRef[:index]
				}
			}
		}
		evidence := ResolutionEvidence{
			Resolution: resolution, Rows: len(local), CacheHit: true, SourceRef: sourceRef, ArchiveSHA256: archiveSHA,
			EvidenceHash: klineEvidenceHash(hashKind, start, end, local),
		}
		return local, evidence, nil
	}

	if market != MarketFuturesUSDT {
		return nil, ResolutionEvidence{}, fmt.Errorf("public high-resolution archive supports only USDT-M, got %q", market)
	}
	date, err := publicDataArchiveDate(start, end)
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	spec := PublicDataArchiveSpec{Kind: ArchiveKindKlines, Period: ArchivePeriodDaily, Symbol: symbol, Interval: SparseSecondInterval, Date: date}
	fetchStarted := time.Now()
	archive, fetchErr := provider.fetchReplaySeconds(ctx, spec)
	if fetchErr == nil {
		provider.recordArchive(archive, time.Since(fetchStarted))
		parseStarted := time.Now()
		rows, parseErr := provider.public.ParseKlines(ctx, archive, start, end)
		provider.addArchiveParse(time.Since(parseStarted))
		if parseErr != nil {
			return nil, ResolutionEvidence{}, parseErr
		}
		if secondRangeComplete(rows, start, end) {
			if provider.writeSparse {
				if _, err := provider.repo.StoreSparseSecondBars(ctx, rows); err != nil {
					return nil, ResolutionEvidence{}, err
				}
			}
			return rows, archiveKlineEvidence("1s", archive, start, end, rows), nil
		}
	} else if !errors.Is(fetchErr, ErrPublicDataArchiveNotFound) {
		return nil, ResolutionEvidence{}, fetchErr
	}

	var derived derivedSeconds
	trades, tradeEvidence, err := provider.loadTrades(ctx, market, symbol, start, end, &derived)
	if err != nil {
		if fetchErr != nil {
			return nil, ResolutionEvidence{}, fmt.Errorf("1s archive unavailable (%v) and trades fallback failed: %w", fetchErr, err)
		}
		return nil, ResolutionEvidence{}, fmt.Errorf("1s archive incomplete and trades fallback failed: %w", err)
	}
	if tradeEvidence.Rows == 0 {
		return nil, ResolutionEvidence{}, fmt.Errorf("verified trades archive contains no trades for %s %d-%d", strings.ToUpper(symbol), start, end)
	}
	if derived.hash == "" {
		derived = deriveSeconds(trades, tradeEvidence.SourceRef, start, end)
	}
	bars := derived.bars
	if provider.writeSparse {
		if _, err := provider.repo.StoreSparseSecondBars(ctx, bars); err != nil {
			return nil, ResolutionEvidence{}, err
		}
	}
	evidence := ResolutionEvidence{
		Resolution: "1s_from_trades", SourceRef: tradeEvidence.SourceRef, ArchiveURL: tradeEvidence.ArchiveURL,
		ArchiveSHA256: tradeEvidence.ArchiveSHA256, Rows: len(bars), EvidenceHash: derived.hash,
		CacheHit: tradeEvidence.CacheHit,
	}
	return bars, evidence, nil
}

func (provider *AdaptiveResolutionProvider) Trades(ctx context.Context, market, symbol string, start, end int64) ([]PublicDataTrade, ResolutionEvidence, error) {
	return provider.loadTrades(ctx, market, symbol, start, end, nil)
}

// Reuse URL and manifest metadata within a replay, but recheck the
// source path on every minute. Replacements go through full verification.
func (p *AdaptiveResolutionProvider) replayArchive(ctx context.Context, spec PublicDataArchiveSpec) (PublicDataArchive, error) {
	p.mu.Lock()
	active, previous := p.replayOnly, p.lastTradeArchive
	p.mu.Unlock()
	if active && previous.Spec == spec && previous.SHA256 != "" {
		if info, err := os.Stat(previous.Path); err == nil && verifiedArchiveUnchanged(previous.Path, previous.SHA256, info) {
			previous.FromCache = true
			return previous, nil
		}
	}
	a, err := p.public.FetchArchive(ctx, spec)
	if active && err == nil {
		p.mu.Lock()
		if p.replayOnly {
			p.lastTradeArchive = a
		}
		p.mu.Unlock()
	}
	return a, err
}

// SecondBars requests a derived frame, so it needs only the digest of
// the bars. Direct Trades calls always hash and return the actual rows.
func (provider *AdaptiveResolutionProvider) loadTrades(ctx context.Context, market, symbol string, start, end int64, parent *derivedSeconds) ([]PublicDataTrade, ResolutionEvidence, error) {
	if err := validateRange(market, symbol, start, end); err != nil {
		return nil, ResolutionEvidence{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, ResolutionEvidence{}, err
	}
	if rows, evidence, hit := provider.reuseMinuteTrades(market, symbol, start, end); hit {
		return rows, evidence, nil
	}
	queryStarted := time.Now()
	var local []PublicDataTrade
	var err error
	if parent == nil || !provider.sparseBlockEmpty(ctx, market, symbol, start, end) {
		local, err = provider.repo.LoadSparseTrades(ctx, market, symbol, start, end)
	} else {
		err = ctx.Err()
	}
	provider.addSparseQuery(time.Since(queryStarted))
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	rangeTag := resolutionRangeTag(start, end)
	if sparseTradeRangeCached(local, start, end) {
		provider.mu.Lock()
		provider.stats.TradeCacheHits++
		provider.mu.Unlock()
		evidence := ResolutionEvidence{Resolution: "trades", Rows: len(local), CacheHit: true}
		if parent == nil {
			evidence.EvidenceHash = tradeEvidenceHash(start, end, local)
		}
		if len(local) > 0 {
			evidence.SourceRef = local[0].SourceRef
			evidence.ArchiveSHA256 = local[0].ArchiveSHA256
		}
		return local, evidence, nil
	}

	if market != MarketFuturesUSDT {
		return nil, ResolutionEvidence{}, fmt.Errorf("public high-resolution archive supports only USDT-M, got %q", market)
	}
	date, err := publicDataArchiveDate(start, end)
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	fetchStarted := time.Now()
	archive, err := provider.replayArchive(ctx, PublicDataArchiveSpec{Kind: ArchiveKindTrades, Period: ArchivePeriodDaily, Symbol: symbol, Date: date})
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	provider.recordArchive(archive, time.Since(fetchStarted))
	sourceRef := archive.URL + "#sha256=" + archive.SHA256 + "&" + rangeTag
	evidence := ResolutionEvidence{
		Resolution: "trades", SourceRef: sourceRef, ArchiveURL: archive.URL, ArchiveSHA256: archive.SHA256, CacheHit: archive.FromCache,
	}
	// Only private minute loads may borrow a shared slice. An external
	// Trades caller can mutate its result, so keep that snapshot separate.
	fullMinute := !provider.writeSparse && len(local) == 0 && start%60_000 == 0 && end-start == 59_999
	share := parent != nil && fullMinute && archive.SHA256 != ""
	key := minuteKey{market, strings.ToUpper(symbol), archive.URL, archive.SHA256, start}
	if share {
		frame := verifiedMinutes.get(key)
		if frame == nil && !provider.public.ownsCacheDir {
			started := time.Now()
			frame = provider.reader.read(archive.Path, key, frameBatch)
			provider.addArchiveParse(time.Since(started))
			if frame != nil {
				verifiedMinutes.add(key, frame)
			}
		}
		if frame != nil {
			if err := ctx.Err(); err != nil {
				return nil, ResolutionEvidence{}, err
			}
			provider.mu.Lock()
			provider.minuteTrades = frame
			provider.mu.Unlock()
			evidence.Rows = frame.rowCount()
			*parent = frame.derived
			return nil, evidence, nil
		}
	}
	parseStarted := time.Now()
	rows, err := provider.public.parseTrades(ctx, archive, start, end, share)
	provider.addArchiveParse(time.Since(parseStarted))
	if err != nil {
		return nil, ResolutionEvidence{}, err
	}
	if !share {
		for i := range rows {
			rows[i].SourceRef = sourceRef
			rows[i].ArchiveSHA256 = archive.SHA256
		}
	}
	if fullMinute && len(rows) > 0 {
		var frame *minuteTradeSnapshot
		if share {
			frame = newDerivedMinute(ctx, key, rows)
			*parent = frame.derived
			if err := ctx.Err(); err != nil {
				return nil, ResolutionEvidence{}, err
			}
			if !provider.public.ownsCacheDir {
				provider.writer.submit(ctx, archive.Path, key, frame, provider.public.maxCacheBytes)
			}
			verifiedMinutes.add(key, frame)
		} else {
			frame = &minuteTradeSnapshot{market: market, symbol: key.symbol, start: start, end: end, rows: packMinuteTrades(rows), archiveURL: archive.URL, archiveSHA: archive.SHA256}
		}
		provider.mu.Lock()
		provider.minuteTrades = frame
		provider.mu.Unlock()
	}
	if provider.writeSparse && len(rows) > 0 {
		if _, err := provider.repo.StoreSparseTrades(ctx, rows); err != nil {
			return nil, ResolutionEvidence{}, err
		}
	}
	evidence.Rows = len(rows)
	if parent == nil {
		evidence.EvidenceHash = tradeEvidenceHash(start, end, rows)
	}
	return rows, evidence, nil
}

// reuseMinuteTrades recreates the exact per-second archive evidence without
// touching SQL or the daily ZIP. It is enabled only if the parent minute was
// loaded from a verified archive and the SQL sparse store had no rows in it.
// Returning a copy prevents callers from mutating the shared minute frame.
func (provider *AdaptiveResolutionProvider) reuseMinuteTrades(market, symbol string, start, end int64) ([]PublicDataTrade, ResolutionEvidence, bool) {
	provider.mu.Lock()
	frame := provider.minuteTrades
	if frame == nil || frame.market != market || frame.symbol != strings.ToUpper(symbol) ||
		start < frame.start || end > frame.end || start > end {
		provider.mu.Unlock()
		return nil, ResolutionEvidence{}, false
	}
	provider.stats.TradeCacheHits++
	provider.stats.MinuteTradeReuseHits++
	provider.mu.Unlock()

	first := sort.Search(frame.rowCount(), func(i int) bool { return frame.row(i).TradeTime >= start })
	last := sort.Search(frame.rowCount(), func(i int) bool { return frame.row(i).TradeTime > end })
	rows := make([]PublicDataTrade, last-first)
	sourceRef := frame.archiveURL + "#sha256=" + frame.archiveSHA + "&" + resolutionRangeTag(start, end)
	for i := range rows {
		r := frame.row(first + i)
		rows[i] = PublicDataTrade{
			Market: frame.market, Symbol: frame.symbol, Source: SourceBinancePublicData,
			SourceRef: sourceRef, ArchiveSHA256: frame.archiveSHA,
			TradeID: r.TradeID, TradeTime: r.TradeTime, Price: r.Price,
			Quantity: r.Quantity, QuoteQuantity: r.QuoteQuantity, IsBuyerMaker: r.IsBuyerMaker,
		}
	}
	evidence := ResolutionEvidence{
		Resolution: "trades", SourceRef: sourceRef, ArchiveURL: frame.archiveURL,
		ArchiveSHA256: frame.archiveSHA, Rows: len(rows), CacheHit: true,
	}
	if start%1000 == 0 && end-start == 999 {
		evidence.EvidenceHash = frame.seconds[(start-frame.start)/1000]
		if evidence.EvidenceHash == "" {
			evidence.EvidenceHash = archiveSecondDigest(start, end, rows)
		}
	} else {
		evidence.EvidenceHash = tradeEvidenceHash(start, end, rows)
	}
	return rows, evidence, true
}

func (provider *AdaptiveResolutionProvider) recordArchive(archive PublicDataArchive, elapsed time.Duration) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.archiveFetchDuration += elapsed
	if archive.FromCache {
		provider.stats.ArchiveCacheHits++
		return
	}
	provider.archiveDownloadDuration += elapsed
	provider.stats.ArchiveDownloads++
	provider.stats.DownloadBytes += archive.Size
}

func publicDataArchiveDate(start, end int64) (time.Time, error) {
	first := time.UnixMilli(start).UTC()
	last := time.UnixMilli(end).UTC()
	if first.Year() != last.Year() || first.YearDay() != last.YearDay() {
		return time.Time{}, fmt.Errorf("high-resolution request must stay within one UTC archive date: %d-%d", start, end)
	}
	return time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC), nil
}

func secondRangeComplete(rows []Kline, start, end int64) bool {
	first := ((start + 999) / 1000) * 1000
	last := (end / 1000) * 1000
	if last+999 > end {
		last -= 1000
	}
	if last < first {
		return len(rows) == 0
	}
	expected := int((last-first)/1000) + 1
	if len(rows) != expected {
		return false
	}
	for i, row := range rows {
		if row.OpenTime != first+int64(i)*1000 {
			return false
		}
	}
	return true
}

func sparseSecondRangeCached(rows []Kline, start, end int64) bool {
	if secondRangeComplete(rows, start, end) {
		return true
	}
	if len(rows) == 0 {
		return false
	}
	tag := resolutionRangeTag(start, end)
	for _, row := range rows {
		if !strings.Contains(row.SourceRef, "derived=trades") || !strings.Contains(row.SourceRef, tag) {
			return false
		}
	}
	return true
}

func sparseTradeRangeCached(rows []PublicDataTrade, start, end int64) bool {
	if len(rows) == 0 {
		return false
	}
	for _, row := range rows {
		coverageStart, coverageEnd, ok := sourceRefRange(row.SourceRef)
		if !ok || coverageStart > start || coverageEnd < end || !validSHA256Hex(row.ArchiveSHA256) {
			return false
		}
	}
	return true
}

func sourceRefRange(sourceRef string) (int64, int64, bool) {
	marker := "range="
	index := strings.LastIndex(sourceRef, marker)
	if index < 0 {
		return 0, 0, false
	}
	value := sourceRef[index+len(marker):]
	if amp := strings.IndexByte(value, '&'); amp >= 0 {
		value = value[:amp]
	}
	parts := strings.SplitN(value, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	end, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	return start, end, true
}

func resolutionRangeTag(start, end int64) string {
	return fmt.Sprintf("range=%d-%d", start, end)
}

func archiveHashFromSourceRef(sourceRef string) string {
	marker := "sha256="
	index := strings.Index(sourceRef, marker)
	if index < 0 {
		return ""
	}
	value := sourceRef[index+len(marker):]
	if amp := strings.IndexByte(value, '&'); amp >= 0 {
		value = value[:amp]
	}
	if len(value) == 64 {
		return value
	}
	return ""
}

func archiveKlineEvidence(resolution string, archive PublicDataArchive, start, end int64, rows []Kline) ResolutionEvidence {
	sourceRef := archive.URL + "#sha256=" + archive.SHA256
	return ResolutionEvidence{
		Resolution: resolution, SourceRef: sourceRef, ArchiveURL: archive.URL, ArchiveSHA256: archive.SHA256,
		EvidenceHash: klineEvidenceHash(resolution, start, end, rows), Rows: len(rows), CacheHit: archive.FromCache,
	}
}

func klineEvidenceHash(kind string, start, end int64, rows []Kline) string {
	payload := struct {
		Kind  string  `json:"kind"`
		Start int64   `json:"start"`
		End   int64   `json:"end"`
		Rows  []Kline `json:"rows"`
	}{kind, start, end, rows}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func tradeEvidenceHash(start, end int64, rows []PublicDataTrade) string {
	payload := struct {
		Start int64             `json:"start"`
		End   int64             `json:"end"`
		Rows  []PublicDataTrade `json:"rows"`
	}{start, end, rows}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func aggregateTradesToSeconds(trades []PublicDataTrade, start, end int64) []Kline {
	if len(trades) == 0 {
		return nil
	}
	ordered := trades
	if !tradesOrdered(ordered) {
		ordered = append([]PublicDataTrade(nil), trades...)
		sortTrades(ordered)
	}
	result := make([]Kline, 0, min(len(ordered), 60))
	var current *Kline
	for i := range ordered {
		trade := &ordered[i]
		if trade.TradeTime < start || trade.TradeTime > end || trade.Price <= 0 || math.IsNaN(trade.Price) {
			continue
		}
		openTime := (trade.TradeTime / 1000) * 1000
		if current == nil || current.OpenTime != openTime {
			if current != nil {
				result = append(result, *current)
			}
			current = &Kline{Market: trade.Market, Symbol: trade.Symbol, Interval: SparseSecondInterval, Source: trade.Source, SourceRef: trade.SourceRef, OpenTime: openTime, CloseTime: openTime + 999, Open: trade.Price, High: trade.Price, Low: trade.Price, Close: trade.Price}
		}
		if trade.Price > current.High {
			current.High = trade.Price
		}
		if trade.Price < current.Low {
			current.Low = trade.Price
		}
		current.Close = trade.Price
		current.Volume += trade.Quantity
		current.QuoteVolume += trade.QuoteQuantity
		current.TradeCount++
		if !trade.IsBuyerMaker {
			current.TakerBuyBaseVolume += trade.Quantity
			current.TakerBuyQuoteVolume += trade.QuoteQuantity
		}
	}
	if current != nil {
		result = append(result, *current)
	}
	return result
}
