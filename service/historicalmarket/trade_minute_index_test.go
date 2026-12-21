package historicalmarket

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func indexFixture(t *testing.T, dir, body string, budget int64) (*PublicDataClient, PublicDataArchive) {
	t.Helper()
	c, err := NewPublicDataClient(PublicDataClientConfig{CacheDir: dir, MaxCacheBytes: budget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	spec := PublicDataArchiveSpec{Kind: ArchiveKindTrades, Period: ArchivePeriodDaily, Symbol: "BTCUSDT", Date: bt3Date()}
	url, err := c.ArchiveURL(spec)
	if err != nil {
		t.Fatal(err)
	}
	path, err := c.archiveTarget(spec, url)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		raw := publicDataTestZIP(t, "trades.csv", body)
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err = c.saveArchiveManifest(path, fmt.Sprintf("%x", sha256.Sum256(raw)), int64(len(raw))); err != nil {
			t.Fatal(err)
		}
	}
	a, ok := c.cachedArchive(spec, url)
	if !ok {
		t.Fatal("source verification failed")
	}
	return c, a
}

func TestAdaptiveMinuteIndexRandomReads(t *testing.T) {
	dir := t.TempDir()
	start := bt3Date().UnixMilli()
	body := fmt.Sprintf("id,price,qty,quote_qty,time,is_buyer_maker\r\n3,99.9,1,99.9,%d,true\r\n1,100,2,200,%d,false\n2,101,1,101,%d,false\n4,103,1,103,%d,true", start+59999, start, start*1000+60_000_000, start+86_399_999)
	c, a := indexFixture(t, dir, body, 0)
	ctx := context.Background()
	// The unregistered client is a sequential reference reader.
	ref, err := NewPublicDataClient(PublicDataClientConfig{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	for i, m := range []int64{1439, 1, 0, 2, 1439} {
		if i == 1 {
			c, a = indexFixture(t, dir, "", 0)
		}
		at := start + m*60000
		got, err := c.parseTrades(ctx, a, at, at+59999, true)
		want, e := ref.ParseTrades(ctx, a, at, at+59999)
		if err != nil || e != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("minute=%d got=%v want=%v errors=%v/%v", m, got, want, err, e)
		}
		opens, rewinds := c.scannerStats()
		if (i == 0 && opens != 1) || (i > 0 && opens != 0) || rewinds != 0 {
			t.Fatalf("unexpected ZIP opens=%d rewinds=%d", opens, rewinds)
		}
	}
	path := a.Path + minuteIndexSuffix
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte{0}, int64(minuteHeader)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if readMinuteBlock(a, start) != nil {
		t.Fatal("corrupt block accepted")
	}
	got, err := c.parseTrades(ctx, a, start, start+59999, true)
	if err != nil || len(got) != 2 || readMinuteBlock(a, start) == nil {
		t.Fatalf("index repair failed %v %v", got, err)
	}
	c, a = indexFixture(t, dir, fmt.Sprintf("42,5,1,5,%d,true\n", start), 0)
	got, err = c.parseTrades(ctx, a, start, start+59999, true)
	if err != nil || len(got) != 1 || got[0].TradeID != 42 {
		t.Fatalf("stale index %v %v", got, err)
	}
}

func TestAdaptiveMinuteIndexFallback(t *testing.T) {
	start := bt3Date().UnixMilli()
	for _, tc := range []string{"quoted", "cancel", "foreign", "budget", "malformed"} {
		t.Run(tc, func(t *testing.T) {
			body := fmt.Sprintf("1,2,3,6,%d,false\n", start)
			ctx := context.Background()
			var budget int64
			switch tc {
			case "quoted":
				body = strings.Replace(body, ",2,", ",\"2\",", 1)
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "budget":
				budget = int64(minuteHeader) + 500
			case "malformed":
				body += "2,3,4,12,broken,false\n"
			}
			c, a := indexFixture(t, t.TempDir(), body, budget)
			path := a.Path + minuteIndexSuffix
			if tc == "foreign" {
				if err := os.WriteFile(path, []byte("user file"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := c.parseTrades(ctx, a, start, start+59999, true)
			switch tc {
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case "malformed":
				if err == nil || !strings.Contains(err.Error(), "row 2 time") {
					t.Fatal(err)
				}
			default:
				if err != nil || len(got) != 1 || got[0].Price != 2 {
					t.Fatalf("fallback %v %v", got, err)
				}
			}
			if tc == "foreign" {
				if raw, _ := os.ReadFile(path); string(raw) != "user file" {
					t.Fatal("overwrote unrelated file")
				}
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("published partial index")
			}
			if matches, _ := filepath.Glob(filepath.Join(c.cacheDir, ".bt3-index-*")); len(matches) != 0 {
				t.Fatal(matches)
			}
		})
	}
}

func TestAdaptiveMinuteIndexEviction(t *testing.T) {
	start := bt3Date().UnixMilli()
	c, a := indexFixture(t, t.TempDir(), fmt.Sprintf("1,2,3,6,%d,false\n", start), 1<<20)
	if _, err := c.parseTrades(context.Background(), a, start, start+59999, true); err != nil {
		t.Fatal(err)
	}
	if readMinuteBlock(a, start) == nil {
		t.Fatal("missing block")
	}
	c.maxCacheBytes = a.Size
	if err := c.pruneVerifiedArchives(); err != nil || readMinuteBlock(a, start) == nil {
		t.Fatal("evicted active index", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.Path + minuteIndexSuffix); !os.IsNotExist(err) {
		t.Fatal("index over budget")
	}
	if _, err := os.Stat(a.Path); err != nil {
		t.Fatal("lost source", err)
	}
}

func TestAdaptiveMinuteIndexConcurrentReaders(t *testing.T) {
	start := bt3Date().UnixMilli()
	dir := t.TempDir()
	body := strings.Repeat(fmt.Sprintf("1,2,3,6,%d,false\n", start), 50000)
	clients := make([]*PublicDataClient, 4)
	var a PublicDataArchive
	for i := range clients {
		clients[i], a = indexFixture(t, dir, body, 0)
		body = ""
	}
	ready := make(chan struct{})
	errs := make(chan error, len(clients))
	for _, c := range clients {
		go func() {
			<-ready
			rows, err := c.parseTrades(context.Background(), a, start, start+59999, true)
			if err == nil && len(rows) != 50000 {
				err = fmt.Errorf("partial minute: %d rows", len(rows))
			}
			errs <- err
		}()
	}
	close(ready)
	for range clients {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if readMinuteBlock(a, start) == nil {
		t.Fatal("missing published minute")
	}
}

func TestAdaptivePrebuildResumeAndVerify(t *testing.T) {
	start := bt3Date().UnixMilli()
	c, a := indexFixture(t, t.TempDir(), fmt.Sprintf("1,2,3,6,%d,true\n2,3,4,12,%d,false\n", start, start+86399999), 0)
	ctx := context.Background()
	for i, want := range []PrebuildStats{{Built: 2, Empty: 1438}, {Reused: 2, Empty: 1438}} {
		got, err := c.PrebuildTradeDay(ctx, "btcusdt", bt3Date())
		if err != nil || got != want {
			t.Fatalf("pass %d: %+v, %v", i, got, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.PrebuildTradeDay(cancelled, "BTCUSDT", bt3Date()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.PrebuildTradeDay(ctx, "ETHUSDT", bt3Date()); err == nil {
		t.Fatal("missing archive accepted")
	}
	info, err := os.Stat(a.Path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(a.Path)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 1
	if err = os.WriteFile(a.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(a.Path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	other, err := NewPublicDataClient(PublicDataClientConfig{CacheDir: filepath.Dir(a.Path)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, ok := other.cachedArchive(a.Spec, a.URL); ok {
		t.Fatal("reused changed ZIP with restored mtime")
	}
}
