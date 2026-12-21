package historicalmarket

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestAdaptiveMinuteCacheBudgetAndIdentity(t *testing.T) {
	c := minuteCache{budget: 19 << 10}
	key := minuteKey{"m", "s", "url", "hash", 1000}
	frame := &minuteTradeSnapshot{rows: make([]ReplayTrade, 1)}
	c.add(key, frame)
	changed := key
	changed.sha = "replaced"
	if c.get(changed) != nil {
		t.Fatal("changed digest hit old minute")
	}
	c.add(changed, frame)
	c.add(key, frame)
	if c.get(key) != frame {
		t.Fatal("missing minute")
	}
	next := key
	next.start += 60000
	c.add(next, frame)
	if c.get(changed) != nil || c.get(next) != frame || c.get(key) != frame || c.bytes > c.budget || c.recent.Len() != 2 {
		t.Fatalf("unexpected eviction, bytes=%d entries=%d", c.bytes, c.recent.Len())
	}
	c.add(changed, &minuteTradeSnapshot{rows: make([]ReplayTrade, 1000)})
	if c.get(changed) != nil || c.get(next) != frame {
		t.Fatal("oversized minute displaced other entries")
	}
}

func TestAdaptiveMinuteCacheAcrossProviders(t *testing.T) {
	setupRepositoryTest(t)
	const filename = "BTCUSDT-trades-2026-09-11.zip"
	start := bt3Date().UnixMilli()
	data := func(price int) []byte {
		return publicDataTestZIP(t, "trades.csv", fmt.Sprintf("1,%d,1,%d,%d,false\n2,202,1,202,%d,true\n", price, price, start+1, start+999))
	}
	var mu sync.Mutex
	body := data(101)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/klines/") {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ".CHECKSUM") {
			fmt.Fprint(w, publicDataChecksum(body, filename))
			return
		}
		w.Write(body)
	}))
	defer server.Close()
	// Separate clients must resolve their own archive before sharing a frame.
	load := func() (*AdaptiveResolutionProvider, []Kline, ResolutionEvidence) {
		c, err := NewPublicDataClient(PublicDataClientConfig{BaseURL: server.URL, CacheDir: t.TempDir(), HTTPClient: server.Client()})
		if err != nil {
			t.Fatal(err)
		}
		p, err := NewAdaptiveResolutionProvider(NewRepository(nil), c)
		if err != nil {
			t.Fatal(err)
		}
		p.writeSparse = false
		t.Cleanup(func() { p.Close() })
		bars, ev, err := p.SecondBars(context.Background(), MarketFuturesUSDT, "BTCUSDT", start, start+59999)
		if err != nil || len(bars) != 1 {
			t.Fatalf("bars=%v err=%v", bars, err)
		}
		return p, bars, ev
	}
	a, first, ev := load()
	b, second, again := load()
	if !reflect.DeepEqual(first, second) || ev != again || a.Stats().ZipScannerOpens != 1 || b.Stats().ZipScannerOpens != 0 {
		t.Fatalf("replay mismatch first=%+v second=%+v", ev, again)
	}
	first[0].Close = 1
	view, _, err := a.ReplayBars(context.Background(), MarketFuturesUSDT, "BTCUSDT", start, start+59999)
	if err != nil || view.Len() != 1 || view.frame == nil || &view.bars[0] != &view.frame.derived.bars[0] || view.At(0).Close != 202 {
		t.Fatalf("unexpected shared view: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := []*AdaptiveResolutionProvider{a, b}[i%2]
			rows, evidence, err := p.Trades(context.Background(), MarketFuturesUSDT, "BTCUSDT", start, start+999)
			if err != nil || len(rows) != 2 || rows[0].Price != 101 || evidence.EvidenceHash != tradeEvidenceHash(start, start+999, rows) {
				t.Errorf("corrupt cached trades: rows=%v err=%v", rows, err)
				return
			}
			rows[0].Price = 1
		}()
	}
	wg.Wait()
	if second[0].Close != 202 {
		t.Fatal("shared bar was mutated")
	}
	replacement := data(111)
	mu.Lock()
	body = replacement
	mu.Unlock()
	c, third, replaced := load()
	if c.Stats().ZipScannerOpens != 1 || replaced.ArchiveSHA256 == ev.ArchiveSHA256 || replaced.EvidenceHash == ev.EvidenceHash || third[0].Open != 111 {
		t.Fatal("reused a minute from a different archive at the same URL")
	}
}

func TestPublicDataSkipEarlierTradesPreservesCSVSemantics(t *testing.T) {
	const start int64 = 1789084800000
	dir := t.TempDir()
	c, err := NewPublicDataClient(PublicDataClientConfig{CacheDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	input := PublicDataArchive{Path: filepath.Join(dir, "day.zip"), URL: "test-day", SHA256: "original", Spec: PublicDataArchiveSpec{Symbol: "btcusdt"}}
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(input.Path, publicDataTestZIP(t, "day.csv", data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	header := "id,price,qty,quote,time,buyer\r\n"
	rows := "1,1,1,1,1789084799999000,true\r\n2,2,1,2,\"1789084799999\",true\n"
	write(header + rows + "3,3,1,3,1789084800000000,false\n4,4,1,4,1789084800001,true")
	got, err := c.ParseTrades(context.Background(), input, start, start)
	if err != nil || len(got) != 1 || got[0].TradeID != 3 || c.tradeScanner.skippedLines != 1 {
		t.Fatalf("got %v err=%v", got, err)
	}
	got, err = c.ParseTrades(context.Background(), input, start+1, start+1)
	if err != nil || len(got) != 1 || got[0].TradeID != 4 {
		t.Fatalf("look-ahead lost: %v err=%v", got, err)
	}
	input.SHA256 = "replacement"
	input.Path = filepath.Join(dir, "replacement.zip")
	write(header + rows + "4,\"unterminated,1,4,1789084800002,true\n")
	_, err = c.ParseTrades(context.Background(), input, start+2, start+3)
	var csvErr *csv.ParseError
	if !errors.As(err, &csvErr) || csvErr.StartLine != 4 {
		t.Fatalf("bad csv line number: %v", err)
	}
	input.SHA256 = "malformed"
	input.Path = filepath.Join(dir, "malformed.zip")
	write(header + rows + "5,5,1,5,invalid,true\n")
	_, err = c.ParseTrades(context.Background(), input, start+2, start+3)
	if err == nil || !strings.Contains(err.Error(), "row 4 time") {
		t.Fatalf("bad timestamp not detected: %v", err)
	}
}

func TestAdaptiveSecondDigestMatchesJSON(t *testing.T) {
	rows := make([]PublicDataTrade, 1200)
	for i := range rows {
		rows[i] = PublicDataTrade{Market: "um", Symbol: "BTCUSDT", Source: "test", SourceRef: "a&b<\"文>\u2028", ArchiveSHA256: strings.Repeat("a", 64), TradeTime: 1789084800000 + int64(i/2), TradeID: int64(i) - 1, Price: float64(i) * .123456789, Quantity: .000001, QuoteQuantity: math.Nextafter(1e21, 0), IsBuyerMaker: i%2 == 0}
	}
	for _, n := range []int{0, 1, 7, 8, 32, 1200} {
		for _, x := range []float64{0, math.Copysign(0, -1), .000001, math.Nextafter(.000001, 0), 1e21, math.Inf(1), math.NaN()} {
			if n > 0 {
				rows[n-1].Price = x
			}
			if got, want := archiveSecondDigest(10, 1009, rows[:n]), tradeEvidenceHash(10, 1009, rows[:n]); got != want {
				t.Fatalf("rows=%d price=%g got %s want %s", n, x, got, want)
			}
		}
		if n > 0 {
			rows[n-1].Price = 100
		}
	}
}

func TestPublicDataReadAheadCloseAndError(t *testing.T) {
	src, writer := io.Pipe()
	stream := readAheadCSV(src)
	failure := errors.New("archive checksum failure")
	go func() {
		_, _ = writer.Write([]byte("record"))
		_ = writer.CloseWithError(failure)
	}()
	data, err := io.ReadAll(stream)
	if string(data) != "record" || !errors.Is(err, failure) {
		t.Fatalf("read %q error %v", data, err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	// Closing a partially consumed ZIP must unblock the pipe writer.
	partial := readAheadCSV(io.NopCloser(strings.NewReader(strings.Repeat("row", 100000))))
	if _, err := io.ReadFull(partial, make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	if err := partial.Close(); err != nil {
		t.Fatal(err)
	}
}
