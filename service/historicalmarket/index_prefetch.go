package historicalmarket

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"
)

// One independent DEFLATE stream may run ahead. Only a local verified
// archive is eligible. Never invoke the downloader for speculative data.
// The owner serializes access to these fields with parseMu.
type indexPrefetch struct {
	path   string
	cancel context.CancelFunc
	done   chan int
}

// SetReplayEnd bounds local read-ahead to the requested UTC date range.
func (c *PublicDataClient) SetReplayEnd(end int64) {
	c.parseMu.Lock()
	c.replayEnd = end
	c.parseMu.Unlock()
}

func (p *AdaptiveResolutionProvider) SetReplayEnd(end int64) {
	if p.public != nil && !p.writeSparse {
		p.mu.Lock()
		p.replayOnly = end > 0
		p.missingSeconds = PublicDataArchiveSpec{}
		p.mu.Unlock()
		p.public.parseMu.Lock()
		p.public.replayEnd = end
		p.public.demandRead = end > 0
		p.public.parseMu.Unlock()
	}
}

func (c *PublicDataClient) finishPrefetch(stop bool) {
	if c.prefetch == nil {
		return
	}
	if stop {
		c.prefetch.cancel()
	}
	c.scannerOpens += <-c.prefetch.done
	c.prefetch.cancel()
	c.prefetch = nil
}

func (c *PublicDataClient) prefetchNextDay(ctx context.Context, a PublicDataArchive, day int64) {
	next := day + 86400000
	if c.replayEnd < next || ctx.Err() != nil || c.ownsCacheDir || runtime.GOMAXPROCS(0) < 2 {
		return
	}
	spec := a.Spec
	spec.Date = time.UnixMilli(next).UTC()
	url, err := c.ArchiveURL(spec)
	if err != nil {
		return
	}
	target, err := c.archiveTarget(spec, url)
	if err != nil {
		return
	}
	if _, err = os.Stat(target + minuteIndexSuffix); !os.IsNotExist(err) {
		return
	}
	if _, err = os.Stat(target + ".sha256"); err != nil {
		return
	}
	if c.prefetch != nil {
		c.finishPrefetch(true)
	}
	work, cancel := context.WithCancel(ctx)
	task := &indexPrefetch{target, cancel, make(chan int, 1)}
	c.prefetch = task
	go func() {
		// Isolate the scanner counters and join them on the parsing thread.
		worker := PublicDataClient{cacheDir: c.cacheDir, maxCacheBytes: c.maxCacheBytes}
		defer func() { task.done <- worker.scannerOpens }()
		if _, busy := indexBuilders.LoadOrStore(target, true); busy {
			return
		}
		defer indexBuilders.Delete(target)
		if _, err := os.Stat(target + minuteIndexSuffix); !os.IsNotExist(err) {
			return
		}
		archive, ok := c.loadDiskArchive(spec, url)
		if !ok || work.Err() != nil {
			return
		}
		if c.maxCacheBytes > 0 && archive.Size+a.Size+2*int64(minuteHeader) > c.maxCacheBytes {
			return
		}
		worker.buildMinuteIndex(work, archive, next)
	}()
}

// Pin a confirmed native 1s miss to one day of a private read-only
// replay. Sparse SQL is still checked first. Public archive calls and
// subsequent replays continue to discover newly published files.
func (p *AdaptiveResolutionProvider) fetchReplaySeconds(ctx context.Context, spec PublicDataArchiveSpec) (PublicDataArchive, error) {
	if err := ctx.Err(); err != nil {
		return PublicDataArchive{}, err
	}
	p.mu.Lock()
	missing := p.replayOnly && p.missingSeconds == spec
	p.mu.Unlock()
	if missing {
		return PublicDataArchive{}, ErrPublicDataArchiveNotFound
	}
	a, err := p.public.FetchArchive(ctx, spec)
	if errors.Is(err, ErrPublicDataArchiveNotFound) {
		p.mu.Lock()
		if p.replayOnly {
			p.missingSeconds = spec
		}
		p.mu.Unlock()
	}
	return a, err
}
