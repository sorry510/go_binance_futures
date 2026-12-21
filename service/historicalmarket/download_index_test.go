package historicalmarket

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadBuildsTradeFramesAfterClose(t *testing.T) {
	start := bt3Date().UnixMilli()
	data := publicDataTestZIP(t, "trades.csv", fmt.Sprintf("1,2,3,6,%d,true\n", start))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if strings.HasSuffix(r.URL.Path, ".CHECKSUM") {
			fmt.Fprint(w, publicDataChecksum(data, "BTCUSDT-trades-2026-09-11.zip"))
			return
		}
		w.Write(data)
	}))
	defer server.Close()
	c, err := NewPublicDataClient(PublicDataClientConfig{BaseURL: server.URL, HTTPClient: server.Client(), CacheDir: t.TempDir(), MaxCacheBytes: 1 << 20, BuildTradeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := c.FetchArchive(ctx, PublicDataArchiveSpec{Kind: ArchiveKindTrades, Period: ArchivePeriodDaily, Symbol: "BTCUSDT", Date: bt3Date()})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	if done, ok := downloadBuilders.Load(a.Path); ok {
		select {
		case <-done.(chan struct{}):
		case <-time.After(5 * time.Second):
			t.Fatal("builder timeout")
		}
	}
	key := minuteKey{MarketFuturesUSDT, "BTCUSDT", a.URL, a.SHA256, start}
	frame := readBinaryMinute(a.Path, key)
	if frame == nil || frame.rowCount() != 1 || len(frame.derived.bars) == 0 || requests.Load() != 2 {
		t.Fatalf("missing frame or unexpected requests: %d", requests.Load())
	}
}
