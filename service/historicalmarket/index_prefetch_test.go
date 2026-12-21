package historicalmarket

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
)

func TestIndexPrefetchBoundsAndVerification(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("parallel reader disabled")
	}
	day := bt3Date().UnixMilli()
	for _, mode := range []string{"verified", "outside", "cancelled", "bad-digest", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			c, a := indexFixture(t, t.TempDir(), fmt.Sprintf("1,2,3,6,%d,true\n", day), 0)
			spec := a.Spec
			spec.Date = spec.Date.AddDate(0, 0, 1)
			url, err := c.ArchiveURL(spec)
			if err != nil {
				t.Fatal(err)
			}
			path, err := c.archiveTarget(spec, url)
			if err != nil {
				t.Fatal(err)
			}
			next := spec.Date.UnixMilli()
			body := publicDataTestZIP(t, "trades.csv", fmt.Sprintf("2,3,4,12,%d,true\n", next))
			if err = os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(body)
			if mode == "bad-digest" {
				sum[0] ^= 1
			}
			if err = c.saveArchiveManifest(path, fmt.Sprintf("%x", sum), int64(len(body))); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.SetReplayEnd(next)
			if mode == "outside" {
				c.SetReplayEnd(next - 1)
			}
			if mode == "cancelled" {
				cancel()
			}
			if mode == "foreign" {
				if err = os.WriteFile(path+minuteIndexSuffix, []byte("foreign"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			c.prefetchNextDay(ctx, a, day)
			c.finishPrefetch(false)
			if mode == "verified" {
				source, ok := c.cachedArchive(spec, url)
				if !ok || readMinuteBlock(source, next) == nil || c.scannerOpens != 1 {
					t.Fatal("verified day not indexed")
				}
				trades, err := c.parseTrades(ctx, source, next, next+59999, true)
				if err != nil || len(trades) != 1 || trades[0].TradeID != 2 || c.scannerOpens != 1 {
					t.Fatalf("read ahead not reused: %v", err)
				}
			} else {
				data, err := os.ReadFile(path + minuteIndexSuffix)
				if mode == "foreign" {
					if string(data) != "foreign" {
						t.Fatal("overwrote foreign index")
					}
				} else if !os.IsNotExist(err) {
					t.Fatal("unexpected speculative index")
				}
			}
		})
	}
}

func TestMissingSecondManifestPublishedDuringReplay(t *testing.T) {
	c, a := indexFixture(t, t.TempDir(), fmt.Sprintf("1,2,3,6,%d,true\n", bt3Date().UnixMilli()), 0)
	spec := a.Spec
	spec.Kind, spec.Interval = ArchiveKindKlines, SparseSecondInterval
	url, err := c.ArchiveURL(spec)
	if err != nil {
		t.Fatal(err)
	}
	path, err := c.archiveTarget(spec, url)
	if err != nil {
		t.Fatal(err)
	}
	c.markArchiveUnavailable(url)
	p := &AdaptiveResolutionProvider{public: c}
	p.SetReplayEnd(spec.Date.UnixMilli() + 59999)
	if _, err := p.fetchReplaySeconds(context.Background(), spec); !errors.Is(err, ErrPublicDataArchiveNotFound) {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, ok := c.loadDiskArchive(spec, url); ok {
			t.Fatal("unexpected archive")
		}
	}
	body := publicDataTestZIP(t, "klines.csv", "1,2,3\n")
	if err = os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.saveArchiveManifest(path, fmt.Sprintf("%x", sha256.Sum256(body)), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.loadDiskArchive(spec, url); !ok {
		t.Fatal("new manifest ignored")
	}
	if _, err := p.fetchReplaySeconds(context.Background(), spec); !errors.Is(err, ErrPublicDataArchiveNotFound) {
		t.Fatal("source changed within replay")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.fetchReplaySeconds(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored")
	}
	p.SetReplayEnd(spec.Date.UnixMilli() + 59999)
	if _, err := p.fetchReplaySeconds(context.Background(), spec); err != nil {
		t.Fatal("miss leaked into next replay", err)
	}
}

func TestDemandReadShortRange(t *testing.T) {
	for _, hour := range []int64{1, 8, 22} {
		start := bt3Date().UnixMilli() + hour*3600000
		c, a := indexFixture(t, t.TempDir(), fmt.Sprintf("1,2,3,6,%d,true\n2,2,3,6,%d,true\n", start, start+60000), 0)
		p := &AdaptiveResolutionProvider{public: c}
		p.SetReplayEnd(start + 119999)
		for i := int64(0); i < 2; i++ {
			at := start + i*60000
			rows, err := c.parseTrades(context.Background(), a, at, at+59999, true)
			if err != nil || len(rows) != 1 || rows[0].TradeID != i+1 {
				t.Fatalf("hour %d: %v %v", hour, rows, err)
			}
		}
		_, err := os.Stat(a.Path + minuteIndexSuffix)
		if hour < 12 && !os.IsNotExist(err) || hour >= 12 && err != nil || c.scannerOpens != 1 {
			t.Fatalf("hour %d: %v opens %d", hour, err, c.scannerOpens)
		}
	}
}

func TestWarmDaysLocalOnly(t *testing.T) {
	day := bt3Date().UnixMilli()
	for _, tc := range []string{"cancel", "budget", "missing", "ready"} {
		t.Run(tc, func(t *testing.T) {
			c, a := indexFixture(t, t.TempDir(), fmt.Sprintf("1,2,3,6,%d,true\n", day), 2<<20)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := day
			switch tc {
			case "cancel":
				cancel()
			case "budget":
				c.maxCacheBytes = 1
			case "missing":
				start += 86400000
			}
			c.warmDays(ctx, a.Spec.Symbol, start, start+3600000)
			got := readMinuteBlock(a, day)
			if (got != nil) != (tc == "ready") {
				t.Fatal("unexpected index")
			}
			if _, ok := indexBuilders.Load(a.Path); ok {
				t.Fatal("builder not released")
			}
		})
	}
}
