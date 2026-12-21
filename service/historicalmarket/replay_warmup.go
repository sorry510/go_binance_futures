package historicalmarket

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/beego/beego/v2/core/config"
)

// At most one speculative builder per process. Use the time spent assembling
// the dataset, never download, and stop before foreground resolution starts.
var warmSlot = make(chan struct{}, 1)

func WarmLocalTradeIndexes(ctx context.Context, symbol string, start, end int64) {
	if ctx.Err() != nil || start <= 0 || end-start < 3600000 || runtime.GOMAXPROCS(0) < 2 {
		return
	}
	select {
	case warmSlot <- struct{}{}:
		defer func() { <-warmSlot }()
	default:
		return
	}
	root, _ := config.String("binance::public_data_cache_dir")
	if strings.TrimSpace(root) == "" {
		root = "./cache/tmp"
	}
	dir := filepath.Join(root, "adaptive-um-archives")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return
	}
	gb, _ := config.Int("binance::public_data_cache_max_gb")
	c, err := NewPublicDataClient(PublicDataClientConfig{CacheDir: dir, MaxCacheBytes: adaptiveArchiveCacheMaxBytes(gb)})
	if err != nil {
		return
	}
	defer c.releaseArchives()
	c.warmDays(ctx, symbol, start, end)
}

// Cap speculative work to three dates. Keep the regular foreground
// eviction policy out of this path, even when the directory is full.
func (c *PublicDataClient) warmDays(ctx context.Context, symbol string, start, end int64) {
	first := time.UnixMilli(start).UTC().Truncate(24 * time.Hour)
	remaining := c.maxCacheBytes
	measured := false
	for i := 0; i < 3 && ctx.Err() == nil; i++ {
		date := first.AddDate(0, 0, i)
		if date.UnixMilli() > end {
			return
		}
		spec := PublicDataArchiveSpec{Kind: ArchiveKindTrades, Period: ArchivePeriodDaily, Symbol: symbol, Date: date}
		url, err := c.ArchiveURL(spec)
		if err != nil {
			return
		}
		path, err := c.archiveTarget(spec, url)
		if err != nil {
			return
		}
		if info, statErr := os.Lstat(path + minuteIndexSuffix); !os.IsNotExist(statErr) {
			// A ready index still needs a verified ZIP digest after restart.
			if statErr == nil && info.Mode().IsRegular() && ctx.Err() == nil {
				_, _ = c.loadDiskArchive(spec, url)
			}
			continue
		}
		if _, err = os.Stat(path + ".sha256"); err != nil {
			continue
		}
		if !measured {
			entries, err := os.ReadDir(c.cacheDir)
			if err != nil {
				return
			}
			for _, e := range entries {
				if ctx.Err() != nil {
					return
				}
				info, err := e.Info()
				if err != nil {
					return
				}
				remaining -= info.Size()
				if remaining < int64(minuteHeader) {
					return
				}
			}
			measured = true
		}
		if _, busy := indexBuilders.LoadOrStore(path, true); busy {
			continue
		}
		func() {
			defer indexBuilders.Delete(path)
			a, ok := c.loadDiskArchive(spec, url)
			if !ok || ctx.Err() != nil {
				return
			}
			if _, err := os.Lstat(path + minuteIndexSuffix); !os.IsNotExist(err) {
				return
			}
			worker := PublicDataClient{cacheDir: c.cacheDir, maxCacheBytes: a.Size + remaining}
			if worker.buildMinuteIndex(ctx, a, date.UnixMilli()) {
				if info, err := os.Stat(path + minuteIndexSuffix); err == nil {
					remaining -= info.Size()
				} else {
					remaining = 0
				}
			}
		}()
		if remaining < int64(minuteHeader) {
			return
		}
	}
}
