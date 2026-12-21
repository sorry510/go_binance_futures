package historicalmarket

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go_binance_futures/binanceproxy"

	"github.com/klauspost/compress/flate"
	"golang.org/x/sync/singleflight"
)

const (
	SourceBinancePublicData  = "binance_public_data"
	DefaultPublicDataBaseURL = "https://data.binance.vision"

	ArchivePeriodDaily   = "daily"
	ArchivePeriodMonthly = "monthly"

	ArchiveKindKlines          = "klines"
	ArchiveKindTrades          = "trades"
	ArchiveKindMarkPriceKlines = "markPriceKlines"
)

var ErrPublicDataArchiveNotFound = errors.New("binance public data archive not found")
var ErrPublicDataChecksumMismatch = errors.New("binance public data checksum mismatch")

type PublicDataArchiveSpec struct {
	Kind     string
	Period   string
	Symbol   string
	Interval string
	Date     time.Time
}

type PublicDataArchive struct {
	Spec        PublicDataArchiveSpec
	URL         string
	ChecksumURL string
	Path        string
	SHA256      string
	Size        int64
	FromCache   bool
}

type PublicDataTrade struct {
	Market        string  `json:"market"`
	Symbol        string  `json:"symbol"`
	Source        string  `json:"source"`
	SourceRef     string  `json:"source_ref"`
	ArchiveSHA256 string  `json:"archive_sha256"`
	TradeID       int64   `json:"trade_id"`
	TradeTime     int64   `json:"trade_time"`
	Price         float64 `json:"price"`
	Quantity      float64 `json:"quantity"`
	QuoteQuantity float64 `json:"quote_quantity"`
	IsBuyerMaker  bool    `json:"is_buyer_maker"`
}

type PublicDataClientConfig struct {
	BuildTradeFrames bool // Prepare binary minutes after verified daily trade downloads.
	BaseURL          string
	ProxyURL         string
	CacheDir         string
	TempRootDir      string
	MaxCacheBytes    int64 // optional byte budget for a persistent CacheDir; 0 disables cleanup
	Timeout          time.Duration
	MaxRetries       int
	RetryBackoff     time.Duration
	HTTPClient       *http.Client
}

type PublicDataClient struct {
	buildTradeFrames bool
	baseURL          string
	httpClient       *http.Client
	cacheDir         string
	ownsCacheDir     bool
	maxCacheBytes    int64
	heldArchives     map[string]struct{}
	maxRetries       int
	retryBackoff     time.Duration

	mu          sync.Mutex
	archives    map[string]PublicDataArchive
	unavailable map[string]struct{}
	activity    func(string)
	group       singleflight.Group

	parseMu        sync.Mutex
	klineScanner   *publicDataCSVScanner
	tradeScanner   *publicDataCSVScanner
	indexAttempt   string
	replayEnd      int64
	demandRead     bool
	prefetch       *indexPrefetch
	scannerOpens   int
	scannerRewinds int
}

func NewPublicDataClient(config PublicDataClientConfig) (*PublicDataClient, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultPublicDataBaseURL
	}
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	client := config.HTTPClient
	if client == nil {
		pool, err := binanceproxy.New(config.ProxyURL)
		if err != nil {
			return nil, err
		}
		transport := http.RoundTripper(http.DefaultTransport)
		if pool.Enabled() {
			transport = pool.HTTPClient().Transport
		}
		client = &http.Client{Transport: transport, Timeout: timeout}
	}
	cacheDir := strings.TrimSpace(config.CacheDir)
	tempRootDir := strings.TrimSpace(config.TempRootDir)
	if cacheDir != "" && tempRootDir != "" {
		return nil, fmt.Errorf("public data CacheDir and TempRootDir cannot both be configured")
	}
	ownsCacheDir := false
	if cacheDir == "" {
		if tempRootDir != "" {
			if err := os.MkdirAll(tempRootDir, 0o750); err != nil {
				return nil, fmt.Errorf("create public data temp root dir: %w", err)
			}
		}
		var err error
		cacheDir, err = os.MkdirTemp(tempRootDir, "binance-public-data-*")
		if err != nil {
			return nil, fmt.Errorf("create public data cache dir: %w", err)
		}
		ownsCacheDir = true
	} else if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return nil, fmt.Errorf("create public data cache dir: %w", err)
	}
	retryBackoff := config.RetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = 100 * time.Millisecond
	}
	maxRetries := config.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	if maxRetries == 0 {
		maxRetries = 2
	}
	return &PublicDataClient{
		buildTradeFrames: config.BuildTradeFrames, baseURL: baseURL, httpClient: client, cacheDir: cacheDir, ownsCacheDir: ownsCacheDir,
		maxCacheBytes: config.MaxCacheBytes, heldArchives: make(map[string]struct{}),
		maxRetries: maxRetries, retryBackoff: retryBackoff, archives: map[string]PublicDataArchive{}, unavailable: map[string]struct{}{},
	}, nil
}

func (client *PublicDataClient) Close() error {
	if client == nil {
		return nil
	}
	client.parseMu.Lock()
	client.finishPrefetch(true)
	closePublicDataCSVScanner(client.klineScanner)
	closePublicDataCSVScanner(client.tradeScanner)
	client.klineScanner = nil
	client.tradeScanner = nil
	client.parseMu.Unlock()
	client.releaseArchives()
	if client.ownsCacheDir && client.cacheDir != "" {
		return os.RemoveAll(client.cacheDir)
	}
	return client.pruneVerifiedArchives()
}

func (client *PublicDataClient) SetActivity(activity func(string)) {
	if client == nil {
		return
	}
	client.mu.Lock()
	client.activity = activity
	client.mu.Unlock()
}

func (client *PublicDataClient) notifyActivity(stage string) {
	if client == nil {
		return
	}
	client.mu.Lock()
	activity := client.activity
	client.mu.Unlock()
	if activity != nil {
		activity(stage)
	}
}

func (client *PublicDataClient) ArchiveURL(spec PublicDataArchiveSpec) (string, error) {
	relative, _, err := publicDataArchivePath(spec)
	if err != nil {
		return "", err
	}
	return client.baseURL + "/" + relative, nil
}

func publicDataArchivePath(spec PublicDataArchiveSpec) (string, string, error) {
	symbol := strings.ToUpper(strings.TrimSpace(spec.Symbol))
	if !validPublicDataToken(symbol) {
		return "", "", fmt.Errorf("invalid public data symbol %q", spec.Symbol)
	}
	period := strings.TrimSpace(spec.Period)
	if period != ArchivePeriodDaily && period != ArchivePeriodMonthly {
		return "", "", fmt.Errorf("unsupported public data period %q", spec.Period)
	}
	if spec.Date.IsZero() {
		return "", "", fmt.Errorf("public data archive date is required")
	}
	date := spec.Date.UTC()
	datePart := date.Format("2006-01-02")
	if period == ArchivePeriodMonthly {
		datePart = date.Format("2006-01")
	}
	kind := strings.TrimSpace(spec.Kind)
	switch kind {
	case ArchiveKindTrades:
		filename := fmt.Sprintf("%s-trades-%s.zip", symbol, datePart)
		return strings.Join([]string{"data", "futures", "um", period, kind, symbol, filename}, "/"), filename, nil
	case ArchiveKindKlines, ArchiveKindMarkPriceKlines:
		interval := strings.TrimSpace(spec.Interval)
		if !validPublicDataToken(interval) {
			return "", "", fmt.Errorf("invalid public data interval %q", spec.Interval)
		}
		filename := fmt.Sprintf("%s-%s-%s.zip", symbol, interval, datePart)
		return strings.Join([]string{"data", "futures", "um", period, kind, symbol, interval, filename}, "/"), filename, nil
	default:
		return "", "", fmt.Errorf("unsupported public data archive kind %q", spec.Kind)
	}
}

func validPublicDataToken(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '_' {
			continue
		}
		return false
	}
	return true
}

func (client *PublicDataClient) FetchArchive(ctx context.Context, spec PublicDataArchiveSpec) (PublicDataArchive, error) {
	if client == nil {
		return PublicDataArchive{}, fmt.Errorf("public data client is nil")
	}
	archiveURL, err := client.ArchiveURL(spec)
	if err != nil {
		return PublicDataArchive{}, err
	}
	if archive, ok := client.cachedArchive(spec, archiveURL); ok {
		archive.FromCache = true
		return archive, nil
	}
	if client.archiveUnavailable(archiveURL) {
		return PublicDataArchive{}, fmt.Errorf("%w: %s", ErrPublicDataArchiveNotFound, archiveURL)
	}
	// singleflight intentionally shares the first downloader's context for the
	// in-flight archive. If that owner is cancelled, concurrent waiters receive
	// the same failure and may retry on their next request; partial files are
	// removed by downloadArchive, so a cancelled leader cannot poison the cache.
	result := client.group.DoChan(archiveURL, func() (interface{}, error) {
		if archive, ok := client.cachedArchive(spec, archiveURL); ok {
			archive.FromCache = true
			return archive, nil
		}
		if client.archiveUnavailable(archiveURL) {
			return PublicDataArchive{}, fmt.Errorf("%w: %s", ErrPublicDataArchiveNotFound, archiveURL)
		}
		client.notifyActivity("downloading_intrabar_archive")
		archive, err := client.downloadArchive(ctx, spec, archiveURL)
		if err != nil {
			if errors.Is(err, ErrPublicDataArchiveNotFound) {
				client.markArchiveUnavailable(archiveURL)
			}
			return PublicDataArchive{}, err
		}
		client.mu.Lock()
		client.archives[archiveURL] = archive
		client.mu.Unlock()
		client.scheduleTradeFrames(ctx, archive)
		return archive, nil
	})
	select {
	case <-ctx.Done():
		return PublicDataArchive{}, ctx.Err()
	case item := <-result:
		if item.Err != nil {
			return PublicDataArchive{}, item.Err
		}
		return item.Val.(PublicDataArchive), nil
	}
}

func (client *PublicDataClient) archiveUnavailable(archiveURL string) bool {
	client.mu.Lock()
	defer client.mu.Unlock()
	_, ok := client.unavailable[archiveURL]
	return ok
}

func (client *PublicDataClient) markArchiveUnavailable(archiveURL string) {
	client.mu.Lock()
	defer client.mu.Unlock()
	client.unavailable[archiveURL] = struct{}{}
}

func (client *PublicDataClient) cachedArchive(spec PublicDataArchiveSpec, archiveURL string) (PublicDataArchive, bool) {
	client.mu.Lock()
	archive, ok := client.archives[archiveURL]
	if ok {
		if info, err := os.Stat(archive.Path); err == nil && info.Mode().IsRegular() && info.Size() == archive.Size &&
			(archiveChangeTime(info) == 0 || verifiedArchiveUnchanged(archive.Path, archive.SHA256, info)) {
			client.mu.Unlock()
			return archive, true
		}
		delete(client.archives, archiveURL)
	}
	client.mu.Unlock()
	archive, ok = client.loadDiskArchive(spec, archiveURL)
	if !ok {
		return PublicDataArchive{}, false
	}
	client.mu.Lock()
	client.archives[archiveURL] = archive
	client.mu.Unlock()
	return archive, true
}

func (client *PublicDataClient) downloadArchive(ctx context.Context, spec PublicDataArchiveSpec, archiveURL string) (PublicDataArchive, error) {
	_, filename, err := publicDataArchivePath(spec)
	if err != nil {
		return PublicDataArchive{}, err
	}
	target, err := client.archiveTarget(spec, archiveURL)
	if err != nil {
		return PublicDataArchive{}, err
	}
	client.holdArchive(target)
	file, err := os.CreateTemp(client.cacheDir, ".bt3-download-*.part")
	if err != nil {
		return PublicDataArchive{}, err
	}
	part := file.Name()
	_ = file.Close()
	defer os.Remove(part)
	actual, size, err := client.downloadFile(ctx, archiveURL, part)
	if err != nil {
		_ = os.Remove(part)
		return PublicDataArchive{}, err
	}
	checksumURL := archiveURL + ".CHECKSUM"
	checksumBody, err := client.downloadSmall(ctx, checksumURL)
	if err != nil {
		_ = os.Remove(part)
		if errors.Is(err, ErrPublicDataArchiveNotFound) {
			return PublicDataArchive{}, fmt.Errorf("checksum missing for %s: %w", archiveURL, err)
		}
		return PublicDataArchive{}, err
	}
	expected, checksumFilename, err := parsePublicDataChecksum(string(checksumBody))
	if err != nil {
		_ = os.Remove(part)
		return PublicDataArchive{}, fmt.Errorf("parse checksum %s: %w", checksumURL, err)
	}
	if checksumFilename != "" && filepath.Base(checksumFilename) != filename {
		_ = os.Remove(part)
		return PublicDataArchive{}, fmt.Errorf("checksum file names %q, expected %q", checksumFilename, filename)
	}
	if !strings.EqualFold(expected, actual) {
		_ = os.Remove(part)
		return PublicDataArchive{}, fmt.Errorf("%w: expected %s got %s for %s", ErrPublicDataChecksumMismatch, expected, actual, archiveURL)
	}
	if err := os.Rename(part, target); err != nil {
		return PublicDataArchive{}, fmt.Errorf("finalize public data archive: %w", err)
	}
	if err := client.saveArchiveManifest(target, actual, size); err != nil {
		_ = os.Remove(target)
		return PublicDataArchive{}, fmt.Errorf("persist verified archive checksum: %w", err)
	}
	return PublicDataArchive{Spec: spec, URL: archiveURL, ChecksumURL: checksumURL, Path: target, SHA256: actual, Size: size}, nil
}

func (client *PublicDataClient) downloadFile(ctx context.Context, sourceURL, target string) (string, int64, error) {
	var lastErr error
	for attempt := 0; attempt <= client.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
		if err != nil {
			return "", 0, err
		}
		response, err := client.httpClient.Do(request)
		if err != nil {
			lastErr = err
		} else if response.StatusCode == http.StatusNotFound {
			response.Body.Close()
			return "", 0, fmt.Errorf("%w: %s", ErrPublicDataArchiveNotFound, sourceURL)
		} else if response.StatusCode >= 500 {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			lastErr = fmt.Errorf("download %s: HTTP %d", sourceURL, response.StatusCode)
		} else if response.StatusCode < 200 || response.StatusCode >= 300 {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			return "", 0, fmt.Errorf("download %s: HTTP %d", sourceURL, response.StatusCode)
		} else {
			file, createErr := os.Create(target)
			if createErr != nil {
				response.Body.Close()
				return "", 0, createErr
			}
			hash := sha256.New()
			written, copyErr := io.Copy(io.MultiWriter(file, hash), response.Body)
			closeErr := file.Close()
			response.Body.Close()
			if copyErr == nil && closeErr == nil {
				return hex.EncodeToString(hash.Sum(nil)), written, nil
			}
			if copyErr != nil {
				lastErr = copyErr
			} else {
				lastErr = closeErr
			}
			_ = os.Remove(target)
		}
		if attempt < client.maxRetries {
			if err := client.waitRetry(ctx, attempt); err != nil {
				return "", 0, err
			}
		}
	}
	return "", 0, fmt.Errorf("download %s failed after retries: %w", sourceURL, lastErr)
}

func (client *PublicDataClient) downloadSmall(ctx context.Context, sourceURL string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= client.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
		if err != nil {
			return nil, err
		}
		response, err := client.httpClient.Do(request)
		if err != nil {
			lastErr = err
		} else if response.StatusCode == http.StatusNotFound {
			response.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrPublicDataArchiveNotFound, sourceURL)
		} else if response.StatusCode >= 500 {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			lastErr = fmt.Errorf("download %s: HTTP %d", sourceURL, response.StatusCode)
		} else if response.StatusCode < 200 || response.StatusCode >= 300 {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			return nil, fmt.Errorf("download %s: HTTP %d", sourceURL, response.StatusCode)
		} else {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 64*1024))
			response.Body.Close()
			if readErr == nil {
				return body, nil
			}
			lastErr = readErr
		}
		if attempt < client.maxRetries {
			if err := client.waitRetry(ctx, attempt); err != nil {
				return nil, err
			}
		}
	}
	return nil, fmt.Errorf("download %s failed after retries: %w", sourceURL, lastErr)
}

func (client *PublicDataClient) waitRetry(ctx context.Context, attempt int) error {
	delay := client.retryBackoff * time.Duration(1<<attempt)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func parsePublicDataChecksum(value string) (string, string, error) {
	fields := strings.Fields(strings.TrimSpace(value))
	if len(fields) == 0 || len(fields[0]) != sha256.Size*2 {
		return "", "", fmt.Errorf("invalid SHA256 checksum")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", "", fmt.Errorf("invalid SHA256 checksum: %w", err)
	}
	filename := ""
	if len(fields) > 1 {
		filename = strings.TrimPrefix(fields[1], "*")
	}
	return strings.ToLower(fields[0]), filename, nil
}

func (client *PublicDataClient) ParseKlines(ctx context.Context, archive PublicDataArchive, start, end int64) ([]Kline, error) {
	client.notifyActivity("parsing_intrabar_archive")
	rows := make([]Kline, 0, 64)
	err := client.readPublicDataCSVRange(ctx, archive, start, end, 0, false, func(record []string, rowNumber int) error {
		if len(record) < 12 {
			return fmt.Errorf("kline CSV row %d has %d columns", rowNumber, len(record))
		}
		openTime, err := parseArchiveInt64(record[0])
		if err != nil {
			if rowNumber == 1 {
				return nil
			}
			return fmt.Errorf("kline CSV row %d open time: %w", rowNumber, err)
		}
		openTime = normalizeArchiveMillis(openTime)
		if start > 0 && openTime < start {
			return nil
		}
		if end > 0 && openTime > end {
			return errStopCSV
		}
		closeTime, err := parseArchiveInt64(record[6])
		if err != nil {
			return fmt.Errorf("kline CSV row %d close time: %w", rowNumber, err)
		}
		closeTime = normalizeArchiveMillis(closeTime)
		open, err := parseArchiveFloat(record[1])
		if err != nil {
			return err
		}
		high, err := parseArchiveFloat(record[2])
		if err != nil {
			return err
		}
		low, err := parseArchiveFloat(record[3])
		if err != nil {
			return err
		}
		closePrice, err := parseArchiveFloat(record[4])
		if err != nil {
			return err
		}
		volume, err := parseArchiveFloat(record[5])
		if err != nil {
			return err
		}
		quoteVolume, err := parseArchiveFloat(record[7])
		if err != nil {
			return err
		}
		tradeCount, err := parseArchiveInt64(record[8])
		if err != nil {
			return err
		}
		takerBase, err := parseArchiveFloat(record[9])
		if err != nil {
			return err
		}
		takerQuote, err := parseArchiveFloat(record[10])
		if err != nil {
			return err
		}
		sourceRef := archive.URL + "#sha256=" + archive.SHA256
		rows = append(rows, Kline{
			Market: MarketFuturesUSDT, Symbol: strings.ToUpper(archive.Spec.Symbol), Interval: archive.Spec.Interval,
			Source: SourceBinancePublicData, SourceRef: sourceRef, OpenTime: openTime, CloseTime: closeTime,
			Open: open, High: high, Low: low, Close: closePrice, Volume: volume, QuoteVolume: quoteVolume,
			TradeCount: tradeCount, TakerBuyBaseVolume: takerBase, TakerBuyQuoteVolume: takerQuote,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	SortKlines(rows)
	return rows, nil
}

func (client *PublicDataClient) ParseTrades(ctx context.Context, archive PublicDataArchive, start, end int64) ([]PublicDataTrade, error) {
	return client.parseTrades(ctx, archive, start, end, false)
}

func (client *PublicDataClient) parseTrades(ctx context.Context, archive PublicDataArchive, start, end int64, useIndex bool) ([]PublicDataTrade, error) {
	client.notifyActivity("parsing_intrabar_archive")
	rows := make([]PublicDataTrade, 0, 1024)
	sourceRef := archive.URL + "#sha256=" + archive.SHA256
	symbol := strings.ToUpper(archive.Spec.Symbol)
	err := client.readPublicDataCSVRange(ctx, archive, start, end, 4, useIndex, func(record []string, rowNumber int) error {
		if len(record) < 6 {
			return fmt.Errorf("trade CSV row %d has %d columns", rowNumber, len(record))
		}
		tradeID, err := parseArchiveInt64(record[0])
		if err != nil {
			if rowNumber == 1 {
				return nil
			}
			return fmt.Errorf("trade CSV row %d id: %w", rowNumber, err)
		}
		tradeTime, err := parseArchiveInt64(record[4])
		if err != nil {
			return fmt.Errorf("trade CSV row %d time: %w", rowNumber, err)
		}
		tradeTime = normalizeArchiveMillis(tradeTime)
		if start > 0 && tradeTime < start {
			return nil
		}
		if end > 0 && tradeTime > end {
			return errStopCSV
		}
		price, err := parseArchiveFloat(record[1])
		if err != nil {
			return err
		}
		quantity, err := parseArchiveFloat(record[2])
		if err != nil {
			return err
		}
		quoteQuantity, err := parseArchiveFloat(record[3])
		if err != nil {
			return err
		}
		buyerMaker, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(record[5])))
		if err != nil {
			return fmt.Errorf("trade CSV row %d maker flag: %w", rowNumber, err)
		}
		rows = append(rows, PublicDataTrade{
			Market: MarketFuturesUSDT, Symbol: symbol, Source: SourceBinancePublicData,
			SourceRef: sourceRef, ArchiveSHA256: archive.SHA256, TradeID: tradeID, TradeTime: tradeTime,
			Price: price, Quantity: quantity, QuoteQuantity: quoteQuantity, IsBuyerMaker: buyerMaker,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !tradesOrdered(rows) {
		sortTrades(rows)
	}
	return rows, nil
}

func tradesOrdered(rows []PublicDataTrade) bool {
	for i := 1; i < len(rows); i++ {
		a, b := &rows[i-1], &rows[i]
		if a.TradeTime > b.TradeTime || (a.TradeTime == b.TradeTime && a.TradeID > b.TradeID) {
			return false
		}
	}
	return true
}

func sortTrades(rows []PublicDataTrade) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TradeTime == rows[j].TradeTime {
			return rows[i].TradeID < rows[j].TradeID
		}
		return rows[i].TradeTime < rows[j].TradeTime
	})
}

type publicDataCSVScanner struct {
	archiveURL, archiveSHA string
	file                   *os.File
	stream                 io.ReadCloser
	reader                 *csv.Reader
	buffer                 *bufio.Reader
	skippedLines           int
	rowNumber              int
	lastTime               int64
	pending                []string
	pendingRow             int
	pendingTime            int64
	eof                    bool
}

func defaultInflater(r io.Reader) io.ReadCloser {
	return flate.NewReader(bufio.NewReaderSize(r, 256<<10))
}

func openPublicDataCSVScanner(archive PublicDataArchive) (*publicDataCSVScanner, error) {
	return openCSVWithInflater(archive, defaultInflater)
}

func openCSVWithInflater(archive PublicDataArchive, inflate zip.Decompressor) (*publicDataCSVScanner, error) {
	file, err := os.Open(archive.Path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("open public data ZIP: %w", err)
	}
	// Buffer the compressed input as well as the CSV stream. Keep archive/zip
	// in charge of entry sizes and CRC verification.
	reader.RegisterDecompressor(zip.Deflate, inflate)
	for _, item := range reader.File {
		if item.FileInfo().IsDir() || !strings.HasSuffix(strings.ToLower(item.Name), ".csv") {
			continue
		}
		stream, err := item.Open()
		if err != nil {
			file.Close()
			return nil, err
		}
		// Overlap inflation with CSV scanning, hashing and rule evaluation.
		if item.Method == zip.Deflate && item.UncompressedSize64 >= 1<<20 {
			stream = readAheadCSV(stream)
		}
		buffer := bufio.NewReaderSize(stream, 64<<10)
		csvReader := csv.NewReader(buffer)
		csvReader.FieldsPerRecord = -1
		csvReader.ReuseRecord = true
		return &publicDataCSVScanner{archiveURL: archive.URL, archiveSHA: archive.SHA256, file: file, stream: stream, reader: csvReader, buffer: buffer}, nil
	}
	file.Close()
	return nil, fmt.Errorf("public data ZIP contains no CSV file")
}

// A synchronous pipe limits speculation to one block. Join the producer
// before closing the ZIP file, including on rewind and partial reads.
type csvReadAhead struct {
	*io.PipeReader
	done chan struct{}
}

func readAheadCSV(src io.ReadCloser) *csvReadAhead {
	r, w := io.Pipe()
	stream := &csvReadAhead{r, make(chan struct{})}
	go func() {
		defer close(stream.done)
		defer src.Close()
		_, err := io.CopyBuffer(w, src, make([]byte, 64<<10))
		_ = w.CloseWithError(err)
	}()
	return stream
}

func (r *csvReadAhead) Close() error {
	err := r.PipeReader.Close()
	<-r.done
	return err
}

func closePublicDataCSVScanner(scanner *publicDataCSVScanner) {
	if scanner == nil {
		return
	}
	if scanner.stream != nil {
		_ = scanner.stream.Close()
	}
	if scanner.file != nil {
		_ = scanner.file.Close()
	}
}

// readPublicDataCSVRange keeps one forward-only ZIP/CSV scanner per data kind.
// Adaptive replay is chronological, so later ranges on the same daily archive
// continue from the current decompression position instead of reopening and
// inflating the same ZIP from byte zero for every candidate minute. If a caller
// genuinely moves backwards, the scanner is reopened to preserve correctness.
func (client *PublicDataClient) readPublicDataCSVRange(ctx context.Context, archive PublicDataArchive, start, end int64, timeColumn int, useIndex bool, visit func([]string, int) error) error {
	client.parseMu.Lock()
	defer client.parseMu.Unlock()

	if useIndex && timeColumn == 4 {
		if block := client.indexedMinute(ctx, archive, start, end); block != nil {
			return block.visit(ctx, visit)
		}
	}
	scannerSlot := &client.klineScanner
	if timeColumn == 4 {
		scannerSlot = &client.tradeScanner
	}
	scanner := *scannerSlot
	rewind := scanner != nil && scanner.archiveURL == archive.URL && start > 0 && scanner.lastTime > 0 && start <= scanner.lastTime
	if scanner == nil || scanner.archiveURL != archive.URL || scanner.archiveSHA != archive.SHA256 || rewind {
		if rewind {
			client.scannerRewinds++
		}
		client.scannerOpens++
		closePublicDataCSVScanner(scanner)
		*scannerSlot = nil
		var err error
		if useIndex && client.demandRead && timeColumn == 4 {
			scanner, err = openCSVWithInflater(archive, newIndexInflater)
		} else {
			scanner, err = openPublicDataCSVScanner(archive)
		}
		if err != nil {
			return err
		}
		*scannerSlot = scanner
	}
	return scanner.scanRange(ctx, start, end, timeColumn, visit)
}

func (client *PublicDataClient) scannerStats() (opens, rewinds int) {
	client.parseMu.Lock()
	defer client.parseMu.Unlock()
	return client.scannerOpens, client.scannerRewinds
}

// csv.NewReader reuses the supplied bufio.Reader. Skip only complete,
// unquoted Trade records strictly before the requested range and already in
// this buffer. Leave headers, unusual timestamps, malformed rows, split
// records and the first in-range record to encoding/csv. Never read ahead
// past the buffer, so cancellation and ZIP read errors still reach scanRange.
func (scanner *publicDataCSVScanner) skipEarlierTrades(start int64) {
	b := scanner.buffer
	if b == nil || b.Buffered() == 0 {
		return
	}
	block, _ := b.Peek(b.Buffered())
	consumed := 0
	for len(block) > 0 {
		n := bytes.IndexByte(block, '\n')
		if n < 0 {
			break
		}
		ts, ok := plainTradeMillis(block[:n])
		if !ok || ts >= start {
			break
		}
		scanner.lastTime = max(scanner.lastTime, ts)
		scanner.rowNumber++
		scanner.skippedLines++
		consumed += n + 1
		block = block[n+1:]
	}
	_, _ = b.Discard(consumed)
}

func plainTradeMillis(line []byte) (int64, bool) {
	if bytes.IndexByte(line, '"') >= 0 {
		return 0, false
	}
	for range 4 {
		i := bytes.IndexByte(line, ',')
		if i < 0 {
			return 0, false
		}
		line = line[i+1:]
	}
	n := bytes.IndexByte(line, ',')
	if n < 1 || n > 18 {
		return 0, false
	}
	var value int64
	for _, digit := range line[:n] {
		if digit < '0' || digit > '9' {
			return 0, false
		}
		value = value*10 + int64(digit-'0')
	}
	return normalizeArchiveMillis(value), true
}

func (scanner *publicDataCSVScanner) scanRange(ctx context.Context, start, end int64, timeColumn int, visit func([]string, int) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if scanner.eof {
			return nil
		}
		var record []string
		var rowNumber int
		var recordTime int64
		if scanner.pending != nil {
			record = scanner.pending
			rowNumber = scanner.pendingRow
			recordTime = scanner.pendingTime
			scanner.pending = nil
			scanner.pendingRow = 0
			scanner.pendingTime = 0
		} else {
			if timeColumn == 4 && scanner.lastTime < start && (end <= 0 || start <= end) {
				scanner.skipEarlierTrades(start)
			}
			row, err := scanner.reader.Read()
			if errors.Is(err, io.EOF) {
				scanner.eof = true
				return nil
			}
			if err != nil {
				if pe, ok := err.(*csv.ParseError); ok && scanner.skippedLines != 0 {
					adjusted := *pe
					adjusted.StartLine += scanner.skippedLines
					adjusted.Line += scanner.skippedLines
					err = &adjusted
				}
				return fmt.Errorf("read public data CSV: %w", err)
			}
			scanner.rowNumber++
			rowNumber = scanner.rowNumber
			record = row
			if timeColumn >= len(record) {
				return fmt.Errorf("public data CSV row %d has no time column %d", rowNumber, timeColumn)
			}
			value, err := parseArchiveInt64(record[timeColumn])
			if err != nil {
				if rowNumber == 1 {
					if visitErr := visit(record, rowNumber); visitErr != nil {
						if errors.Is(visitErr, errStopCSV) {
							return nil
						}
						return visitErr
					}
					continue
				}
				return fmt.Errorf("public data CSV row %d time: %w", rowNumber, err)
			}
			recordTime = normalizeArchiveMillis(value)
		}

		if end > 0 && recordTime > end {
			// csv.Reader.ReuseRecord reuses its backing array, so retain a copy.
			// Do not advance lastTime for this look-ahead record: the next
			// chronological range may legitimately begin before pendingTime.
			scanner.pending = append([]string(nil), record...)
			scanner.pendingRow = rowNumber
			scanner.pendingTime = recordTime
			return nil
		}
		if recordTime > scanner.lastTime {
			scanner.lastTime = recordTime
		}
		if start > 0 && recordTime < start {
			continue
		}
		if err := visit(record, rowNumber); err != nil {
			if errors.Is(err, errStopCSV) {
				return nil
			}
			return err
		}
	}
}

var errStopCSV = errors.New("stop public data CSV scan")

func parseArchiveInt64(value string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(value, "\ufeff")), 10, 64)
}

func parseArchiveFloat(value string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(value), 64)
}

func normalizeArchiveMillis(value int64) int64 {
	if value > 100_000_000_000_000 {
		return value / 1000
	}
	return value
}
