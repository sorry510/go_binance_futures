package historicalmarket

import (
	"context"
	"encoding/binary"
	"fmt"
	"github.com/klauspost/compress/s2"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func binaryFixture(t *testing.T) (minuteKey, *minuteTradeSnapshot, []PublicDataTrade) {
	t.Helper()
	start := bt3Date().UnixMilli()
	key := minuteKey{MarketFuturesUSDT, "BTCUSDT", "https://example.test/trades?a&b", strings.Repeat("b", 64), start}
	ref := key.url + "#sha256=" + key.sha + "&" + resolutionRangeTag(start, start+59999)
	var rows []PublicDataTrade
	for i := 0; i < 600; i++ {
		ms := int64(i / 2 * 10)
		if i == 599 {
			ms = 59999
		}
		rows = append(rows, PublicDataTrade{Market: key.market, Symbol: key.symbol, Source: SourceBinancePublicData, SourceRef: ref, ArchiveSHA256: key.sha, TradeID: math.MaxInt64 - 600 + int64(i), TradeTime: start + ms, Price: math.Nextafter(100+float64(i), 0), Quantity: .0000001, QuoteQuantity: .125, IsBuyerMaker: i%2 == 0})
	}
	frame := &minuteTradeSnapshot{market: key.market, symbol: key.symbol, archiveURL: key.url, archiveSHA: key.sha, start: start, end: start + 59999, rows: packMinuteTrades(rows), derived: deriveSeconds(rows, ref, start, start+59999)}
	frame.prepareEvidence(context.Background(), rows)
	return key, frame, rows
}

func TestBinaryMinuteExactReplay(t *testing.T) {
	key, f, rows := binaryFixture(t)
	path := filepath.Join(t.TempDir(), "test.zip")
	var writer frameWriter
	writer.submit(context.Background(), path, key, f, 0)
	writer.close()
	writer.close()
	got := readBinaryMinute(path, key)
	if got == nil || got.rows != nil || got.rowCount() != len(f.rows) {
		t.Fatal("expected packed read-only trades")
	}
	window := TradeWindow{frame: got, first: 7, count: 89}
	var lanes [64]float64
	window.Prices(20, lanes[:])
	for i, x := range lanes {
		if x != got.row(i+27).Price {
			t.Fatalf("price lane %d mismatch", i)
		}
	}
	expanded := *got
	expanded.packed = nil
	expanded.columnar = false
	for i := 0; i < got.rowCount(); i++ {
		expanded.rows = append(expanded.rows, got.row(i))
	}
	if !reflect.DeepEqual(&expanded, f) {
		t.Fatal("binary round trip changed tick, bar, offset or evidence")
	}
	p := &AdaptiveResolutionProvider{minuteTrades: got}
	for i := 0; i < 60; i++ {
		start := key.start + int64(i)*1000
		w, e, hit := p.CachedSecond(key.market, "btcusdt", start, start+999)
		a, b := f.offsets[i], f.offsets[i+1]
		if a == b {
			if hit {
				t.Fatal("empty second reused")
			}
			continue
		}
		expected := tradeEvidenceHash(start, start+999, rows[a:b])
		if !hit || e.EvidenceHash != expected || w.Len() != b-a {
			t.Fatalf("second %d digest mismatch", i)
		}
		copyRows, other, ok := p.reuseMinuteTrades(key.market, key.symbol, start, start+999)
		if !ok || other != e || !reflect.DeepEqual(copyRows, rows[a:b]) {
			t.Fatal("public trades changed")
		}
		copyRows[0].Price = 0
		for j := 0; j < w.Len(); j++ {
			if w.At(j) != f.rows[a+j] {
				t.Fatal("mutated compact tick")
			}
		}
	}
	if _, _, ok := p.CachedSecond(key.market, key.symbol, key.start+1, key.start+1000); ok {
		t.Fatal("unaligned range hit")
	}
	for i := 0; i < 5; i++ {
		other := key
		switch i {
		case 0:
			other.market = "other"
		case 1:
			other.symbol = "OTHER"
		case 2:
			other.url += "x"
		case 3:
			other.sha = strings.Repeat("c", 64)
		case 4:
			other.start += 86400000
		}
		if readBinaryMinute(path, other) != nil {
			t.Fatalf("wrong key hit %d", i)
		}
	}
}

func TestBinaryMinuteRepairAndBudget(t *testing.T) {
	k, f, _ := binaryFixture(t)
	dir := t.TempDir()
	c, a := indexFixture(t, dir, fmt.Sprintf("1,100,1,100,%d,false\n", k.start), 1<<20)
	path := a.Path + frameSuffix
	data := encodeFrame(f)
	writeBinaryMinute(a.Path, k, data, 1)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("over budget file created")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { writeBinaryMinute(a.Path, k, data, 1<<20) })
	}
	wg.Wait()
	if readBinaryMinute(a.Path, k) == nil {
		t.Fatal("concurrent publication failed")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(path, info.Size()-1); err != nil {
		t.Fatal(err)
	}
	if readBinaryMinute(a.Path, k) != nil {
		t.Fatal("truncated block accepted")
	}
	writeBinaryMinute(a.Path, k, data, 1<<20)
	if readBinaryMinute(a.Path, k) == nil {
		t.Fatal("repair failed")
	}
	c.maxCacheBytes = a.Size
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("frame over budget")
	}
	if _, err := os.Stat(a.Path); err != nil {
		t.Fatal("source was evicted")
	}
	if err = os.WriteFile(path, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	writeBinaryMinute(a.Path, k, data, 0)
	if raw, _ := os.ReadFile(path); string(raw) != "unrelated" {
		t.Fatal("overwrote unrelated file")
	}
}

func TestBinaryMinuteCancelledWriter(t *testing.T) {
	k, f, _ := binaryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(t.TempDir(), "cancel.zip")
	var writer frameWriter
	writer.submit(ctx, path, k, f, 0)
	writer.close()
	if _, err := os.Stat(path + frameSuffix); !os.IsNotExist(err) {
		t.Fatal("published cancelled write")
	}
}

func TestBinaryMinuteReplayCoverage(t *testing.T) {
	key, f, _ := binaryFixture(t)
	p := &AdaptiveResolutionProvider{minuteTrades: f}
	w, e, ok := p.ReplaySecond(key.market, key.symbol, key.start, key.start+999)
	b := f.derived.bars[0]
	if !ok || !w.Covers(b) {
		t.Fatal("original second not covered")
	}
	_, full, _ := p.CachedSecond(key.market, key.symbol, key.start, key.start+999)
	if e.SourceRef != "" || w.Evidence(key.start, key.start+999, e) != full {
		t.Fatal("lazy evidence mismatch")
	}
	b.High = b.Low
	if w.Covers(b) {
		t.Fatal("narrow range accepted")
	}
	b = f.derived.bars[0]
	b.OpenTime++
	if w.Covers(b) {
		t.Fatal("different time accepted")
	}
	w.rows = w.rows[1:]
	if w.Covers(f.derived.bars[0]) {
		t.Fatal("incomplete slice accepted")
	}
}

func TestFrameReaderAdjacentAndTruncated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "day.zip")
	key, _, rows := binaryFixture(t)
	var keys []minuteKey
	for i := 0; i < 3; i++ {
		k := key
		k.start += int64(i) * 60000
		keys = append(keys, k)
		row := rows[0]
		row.TradeTime = k.start
		row.Price = float64(101 + i)
		f := newDerivedMinute(context.Background(), k, []PublicDataTrade{row})
		writeBinaryMinute(path, k, encodeFrame(f), 0)
	}
	var r frameReader
	first := r.read(path, keys[0], frameBatch)
	if first == nil || r.count != 3 || first.row(0).Price != 101 {
		t.Fatal("missing contiguous frames")
	}
	for _, i := range []int{1, 2, 1} {
		f := r.read(path, keys[i], frameBatch)
		if f == nil || f.row(0).Price != float64(101+i) || r.first != key.start {
			t.Fatal("incorrect prefetched frame")
		}
	}
	r.close()
	if r.next != nil || r.count != 0 || r.data != nil {
		t.Fatal("read-ahead not drained")
	}
	if r.read(path, keys[0], frameBatch) == nil || r.read(path, keys[1], frameBatch) == nil {
		t.Fatal("reader not reusable")
	}
	wrong := keys[2]
	wrong.sha = strings.Repeat("d", 64)
	if r.read(path, wrong, frameBatch) != nil {
		t.Fatal("stale digest accepted")
	}
	info, err := os.Stat(path + frameSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(path+frameSuffix, info.Size()-1); err != nil {
		t.Fatal(err)
	}
	var fresh frameReader
	if fresh.read(path, keys[0], frameBatch) == nil || fresh.read(path, keys[1], frameBatch) == nil || fresh.read(path, keys[2], frameBatch) != nil {
		t.Fatal("truncated tail contaminated earlier minutes")
	}
}

func TestReplayTailPreservesEvidence(t *testing.T) {
	_, f, _ := binaryFixture(t)
	p := &AdaptiveResolutionProvider{}
	w := SecondWindow{bars: f.derived.bars, frame: f, provider: p}
	got, n := w.RejectTail(1, nil, func(lo, hi float64) bool { return lo == w.At(1).Low && hi == w.At(w.Len()-1).High })
	var want []string
	for _, bar := range f.derived.bars[1:] {
		want = append(want, f.seconds[(bar.OpenTime-f.start)/1000])
	}
	if !reflect.DeepEqual(got, want) || n != int64(len(f.rows)-f.offsets[1]) || p.Stats().MinuteTradeReuseHits != len(want) {
		t.Fatal("missing rows or evidence")
	}
	f.derived.bars[1].TradeCount++
	if _, n = w.RejectTail(1, nil, func(float64, float64) bool { return true }); n != 0 {
		t.Fatal("inconsistent slice accepted")
	}
}

func TestPackedMinuteOutlivesReader(t *testing.T) {
	key, f, _ := binaryFixture(t)
	encoded := encodeFrame(f)
	got := decodeFrame(key, encoded)
	if got == nil {
		t.Fatal("decode failed")
	}
	clear(encoded)
	p := &AdaptiveResolutionProvider{minuteTrades: got}
	w, _, ok := p.ReplaySecond(key.market, key.symbol, key.start, key.start+999)
	if !ok || !w.Covers(f.derived.bars[0]) || w.rows != nil || !w.frame.columnar || w.count != w.Len() {
		t.Fatal("expected packed window")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.minuteTrades = nil
	if allocs := testing.AllocsPerRun(100, func() {
		for i := 0; i < w.Len(); i++ {
			if w.At(i) != f.rows[i] {
				t.Fatal("borrowed read changed")
			}
		}
	}); allocs != 0 {
		t.Fatalf("unexpected allocations reading packed rows: %g", allocs)
	}
}

func TestColumnarAndLegacyMinuteParity(t *testing.T) {
	key, f, _ := binaryFixture(t)
	raw, err := s2.Decode(nil, encodeFrame(f))
	if err != nil || raw[4]&columnFlag == 0 {
		t.Fatal("column marker missing")
	}
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)-1] = 2
	if decodeFrame(key, s2.Encode(nil, corrupt)) != nil {
		t.Fatal("bad maker flag accepted")
	}
	legacy := raw[:framePrefix+barBytes*len(f.derived.bars)]
	legacy[4] &^= columnFlag
	le := binary.LittleEndian
	for _, row := range f.rows {
		legacy = le.AppendUint64(legacy, uint64(row.TradeID))
		legacy = le.AppendUint16(legacy, uint16(row.TradeTime-key.start))
		for _, x := range []float64{row.Price, row.Quantity, row.QuoteQuantity} {
			legacy = le.AppendUint64(legacy, math.Float64bits(x))
		}
		flag := byte(0)
		if row.IsBuyerMaker {
			flag = 1
		}
		legacy = append(legacy, flag)
	}
	old := decodeFrame(key, s2.Encode(nil, legacy))
	if old == nil || old.columnar {
		t.Fatal("legacy block unavailable")
	}
	converted := decodeFrame(key, encodeFrame(old))
	if converted == nil || !converted.columnar || old.seconds != converted.seconds || old.offsets != converted.offsets {
		t.Fatal("column conversion changed metadata")
	}
	for i, r := range f.rows {
		if old.row(i) != r || converted.row(i) != r {
			t.Fatalf("changed row %d", i)
		}
	}
}

func TestFrameReaderBatchSeekAndDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch.zip")
	key, _, rows := binaryFixture(t)
	var keys [8]minuteKey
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
	for pos, i := range []int{0, 1, 2, 3, 4, 5, 6, 7, 1, 4, 2, 3} {
		f := r.read(path, keys[i], frameBatch)
		if pos == 1 && runtime.GOMAXPROCS(0) > 1 && r.pending != 3 {
			t.Fatalf("expected three pending decodes, got %d", r.pending)
		}
		if pos == 0 && r.decodeLimited(keys[i], i, 16) != nil {
			t.Fatal("speculative size limit ignored")
		}
		if f == nil || f.start != keys[i].start || f.row(0).Price != float64(100+i) {
			t.Fatalf("wrong minute %d", i)
		}
	}
	bad := keys[4]
	bad.sha = "different"
	if r.read(path, bad, frameBatch) != nil {
		t.Fatal("stale read-ahead")
	}
	for i := 0; i < 2; i++ {
		if r.read(path, keys[i], frameBatch) == nil {
			t.Fatal("reload failed")
		}
	}
	r.close()
	if r.next != nil || r.pending != 0 || r.data != nil {
		t.Fatal("outstanding decode after close")
	}
}
