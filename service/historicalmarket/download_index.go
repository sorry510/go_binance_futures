package historicalmarket

import (
	"context"
	"sync"
	"time"
)

// Keep speculative work bounded and separate from foreground scanners.
// A full queue or an incomplete build leaves ordinary lazy reads intact.
var downloadBuilders sync.Map
var downloadQueue = sync.OnceValue(func() chan func() {
	q := make(chan func(), 8)
	go func() {
		for job := range q {
			job()
		}
	}()
	return q
})

func (c *PublicDataClient) scheduleTradeFrames(ctx context.Context, a PublicDataArchive) {
	if !c.buildTradeFrames || c.ownsCacheDir || a.Spec.Kind != ArchiveKindTrades || a.Spec.Period != ArchivePeriodDaily || ctx.Err() != nil || (c.maxCacheBytes > 0 && c.maxCacheBytes <= a.Size+2*int64(minuteHeader)) {
		return
	}
	done := make(chan struct{})
	if _, busy := downloadBuilders.LoadOrStore(a.Path, done); busy {
		return
	}
	worker := &PublicDataClient{baseURL: c.baseURL, cacheDir: c.cacheDir, maxCacheBytes: c.maxCacheBytes, heldArchives: make(map[string]struct{}), archives: make(map[string]PublicDataArchive)}
	worker.holdArchive(a.Path)
	finish := func() { close(done); downloadBuilders.Delete(a.Path) }
	select {
	case downloadQueue() <- func() {
		defer finish()
		defer worker.Close()
		// The download has committed. A short replay may finish before indexing.
		build, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		for {
			if _, busy := indexBuilders.Load(a.Path); !busy {
				break
			}
			select {
			case <-build.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		_, _ = worker.PrebuildTradeDay(build, a.Spec.Symbol, a.Spec.Date)
	}:
	default:
		worker.releaseArchives()
		finish()
	}
}
