//go:build darwin || linux

package historicalmarket

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestMappedFramesLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mapped.zip")
	key, _, rows := binaryFixture(t)
	var keys [20]minuteKey
	for i := range keys {
		k := key
		k.start += int64(i) * 60000
		keys[i] = k
		row := rows[0]
		row.TradeTime = k.start
		row.Price = float64(100 + i)
		writeBinaryMinute(path, k, encodeFrame(newDerivedMinute(context.Background(), k, []PublicDataTrade{row})), 0)
	}
	var r frameReader
	defer r.close()
	if r.read(path, keys[0], frameBatch) == nil || r.mapped {
		t.Fatal("initial extent should use ordinary reads")
	}
	got := r.read(path, keys[8], frameBatch)
	if got == nil || !r.mapped || got.row(0).Price != 108 {
		t.Fatal("missing mapped frame")
	}
	if r.read(path, keys[9], frameBatch) == nil {
		t.Fatal("missing adjacent frame")
	}
	// Replace the file while a speculative read may still be running.
	if err := os.Rename(path+frameSuffix, path+".previous"); err != nil {
		t.Fatal(err)
	}
	row := rows[0]
	row.TradeTime = keys[16].start
	row.Price = 999
	writeBinaryMinute(path, keys[16], encodeFrame(newDerivedMinute(context.Background(), keys[16], []PublicDataTrade{row})), 0)
	next := r.read(path, keys[16], frameBatch)
	if next == nil || next.row(0).Price != 999 || r.mapping.data != nil {
		t.Fatal("stale mapped generation")
	}
	r.close()
	if got.row(0).Price != 108 || r.mapped || r.mapping.data != nil {
		t.Fatal("returned frame depends on mapping lifetime")
	}
}

func TestTruncatedFrameMapping(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "truncated")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = f.Truncate(int64(minuteHeader)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte(frameMagic), 0); err != nil {
		t.Fatal(err)
	}
	var m frameMapping
	defer m.release()
	if m.prepare(f) || !m.prepare(f) {
		t.Fatal("mapping not enabled")
	}
	if err = f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if m.slots(f, int64(len(frameMagic)), make([]byte, minuteSlot)) {
		t.Fatal("accepted truncated mapping")
	}
}

func TestReplayArchiveRechecksPath(t *testing.T) {
	c, a := indexFixture(t, t.TempDir(), "1,2,3,6,100,true\n", 0)
	p := &AdaptiveResolutionProvider{public: c, replayOnly: true}
	ctx := context.Background()
	for range 2 {
		got, err := p.replayArchive(ctx, a.Spec)
		if err != nil || got.SHA256 != a.SHA256 || !got.FromCache {
			t.Fatalf("missing verified source: %v", err)
		}
	}
	if err := os.Rename(a.Path, a.Path+".old"); err != nil {
		t.Fatal(err)
	}
	c.markArchiveUnavailable(a.URL)
	if _, err := p.replayArchive(ctx, a.Spec); err == nil {
		t.Fatal("missing path reused")
	}
}
