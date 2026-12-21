package historicalmarket

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/s2"
)

// Only materialize minutes requested by the engine. The daily directory
// uses the same slot layout as the CSV index, but has its own schema tag.
// Bump the tag when aggregation or evidence serialization changes.
const (
	columnFlag   byte = 0x80 // High bit of the second count, legacy frames have 0..60.
	frameMagic        = "BTFRM01\n"
	frameSuffix       = ".frames-v1"
	tradeBytes        = 35 // ID, millisecond in minute, three IEEE 754 values, maker flag
	barBytes          = 69 // second, count, eight IEEE 754 values
	framePrefix       = 5 + 61*sha256.Size
	maxFrameRows      = 500000
)

// Compute each occupied second's evidence once. rows belongs exclusively
// to loadTrades after the parent bars and compact rows have been copied.
func (f *minuteTradeSnapshot) prepareEvidence(ctx context.Context, rows []PublicDataTrade) {
	f.indexBars()
	bounds := &f.offsets
	for i := range rows {
		bounds[1+(rows[i].TradeTime-f.start)/1000]++
	}
	for i := 1; i <= 60; i++ {
		bounds[i] += bounds[i-1]
	}
	workers := 1
	if len(rows) >= 512 {
		workers = min(runtime.GOMAXPROCS(0), 3)
	}
	compute := func(worker int) {
		for s := worker; s < 60; s += workers {
			part := rows[bounds[s]:bounds[s+1]]
			if len(part) == 0 {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			start := f.start + int64(s)*1000
			ref := f.archiveURL + "#sha256=" + f.archiveSHA + "&" + resolutionRangeTag(start, start+999)
			for i := range part {
				part[i].SourceRef = ref
			}
			f.seconds[s] = archiveSecondDigest(start, start+999, part)
		}
	}
	var group sync.WaitGroup
	for i := 1; i < workers; i++ {
		group.Go(func() { compute(i) })
	}
	compute(0)
	group.Wait()
}

func encodeFrame(f *minuteTradeSnapshot) []byte {
	if f.rowCount() == 0 || f.rowCount() > maxFrameRows || len(f.derived.bars) > 60 {
		return nil
	}
	le := binary.LittleEndian
	b := make([]byte, framePrefix, framePrefix+barBytes*len(f.derived.bars)+tradeBytes*f.rowCount())
	le.PutUint32(b, uint32(f.rowCount()))
	b[4] = columnFlag | byte(len(f.derived.bars))
	if _, err := hex.Decode(b[5:37], []byte(f.derived.hash)); err != nil {
		return nil
	}
	for i := range f.seconds {
		if _, err := hex.Decode(b[37+i*32:37+(i+1)*32], []byte(f.seconds[i])); err != nil {
			return nil
		}
	}
	for _, k := range f.derived.bars {
		b = append(b, byte((k.OpenTime-f.start)/1000))
		b = le.AppendUint32(b, uint32(k.TradeCount))
		for _, x := range [...]float64{k.Open, k.High, k.Low, k.Close, k.Volume, k.QuoteVolume, k.TakerBuyBaseVolume, k.TakerBuyQuoteVolume} {
			b = le.AppendUint64(b, math.Float64bits(x))
		}
	}
	// Separate columns expose repeated prices, timestamps and maker flags
	// to S2. Subtract the row ordinal so consecutive IDs compress as runs.
	n := f.rowCount()
	cols := b[len(b):cap(b)]
	b = b[:cap(b)]
	for i := 0; i < n; i++ {
		r := f.row(i)
		le.PutUint64(cols[8*i:], uint64(r.TradeID)-uint64(i))
		le.PutUint16(cols[8*n+2*i:], uint16(r.TradeTime-f.start))
		le.PutUint64(cols[10*n+8*i:], math.Float64bits(r.Price))
		le.PutUint64(cols[18*n+8*i:], math.Float64bits(r.Quantity))
		le.PutUint64(cols[26*n+8*i:], math.Float64bits(r.QuoteQuantity))
		if r.IsBuyerMaker {
			cols[34*n+i] = 1
		}
	}
	return s2.Encode(nil, b)
}

func decodeFrame(key minuteKey, data []byte) *minuteTradeSnapshot {
	size, err := s2.DecodedLen(data)
	if err != nil || size < framePrefix || size > framePrefix+60*barBytes+maxFrameRows*tradeBytes {
		return nil
	}
	b, err := s2.Decode(nil, data)
	if err != nil {
		return nil
	}
	le := binary.LittleEndian
	n, m := int(le.Uint32(b)), int(b[4]&^columnFlag)
	if n < 1 || n > maxFrameRows || m > 60 || len(b) != framePrefix+m*barBytes+n*tradeBytes {
		return nil
	}
	f := &minuteTradeSnapshot{market: key.market, symbol: key.symbol, start: key.start, end: key.start + 59999, archiveURL: key.url, archiveSHA: key.sha, columnar: b[4]&columnFlag != 0, packed: b[framePrefix+m*barBytes:]}
	var encoded [2 * (framePrefix - 5)]byte
	hex.Encode(encoded[:], b[5:framePrefix])
	hashes := string(encoded[:])
	f.derived.hash = hashes[:64]
	var zero [32]byte
	for i := range f.seconds {
		v := b[37+i*32 : 37+(i+1)*32]
		if !bytes.Equal(v, zero[:]) {
			f.seconds[i] = hashes[(i+1)*64 : (i+2)*64]
		}
	}
	tag := resolutionRangeTag(f.start, f.end)
	ref := key.url + "#sha256=" + key.sha + "&" + tag + "&derived=trades&" + tag
	f.derived.bars = make([]Kline, m)
	b = b[framePrefix:]
	number := func(at int) float64 { return math.Float64frombits(le.Uint64(b[at:])) }
	for i := range f.derived.bars {
		at := key.start + int64(b[0])*1000
		if b[0] >= 60 || (i > 0 && at <= f.derived.bars[i-1].OpenTime) {
			return nil
		}
		f.derived.bars[i] = Kline{Market: key.market, Symbol: key.symbol, Interval: SparseSecondInterval, Source: SourceBinancePublicData, SourceRef: ref, OpenTime: at, CloseTime: at + 999, TradeCount: int64(le.Uint32(b[1:])), Open: number(5), High: number(13), Low: number(21), Close: number(29), Volume: number(37), QuoteVolume: number(45), TakerBuyBaseVolume: number(53), TakerBuyQuoteVolume: number(61)}
		b = b[barBytes:]
	}
	// Keep the decoded S2 buffer. Validate order once without materializing
	// a second slice of expanded trade records for every disk hit.
	var previousTime, previousID int64
	for i := 0; i < n; i++ {
		var id, at int64
		var maker byte
		if f.columnar {
			id = int64(le.Uint64(b[8*i:]) + uint64(i))
			at = key.start + int64(le.Uint16(b[8*n+2*i:]))
			maker = b[34*n+i]
		} else {
			id = int64(le.Uint64(b))
			at = key.start + int64(le.Uint16(b[8:]))
			maker = b[34]
			b = b[tradeBytes:]
		}
		if at > f.end || maker > 1 {
			return nil
		}
		if i > 0 && (previousTime > at || (previousTime == at && previousID > id)) {
			return nil
		}
		previousTime, previousID = at, id
		f.offsets[1+(at-key.start)/1000]++
	}
	for i := 1; i <= 60; i++ {
		f.offsets[i] += f.offsets[i-1]
	}
	f.indexBars()
	return f
}

func frameChecksum(key minuteKey, meta, data []byte) []byte {
	h := sha256.New()
	for _, s := range [...]string{frameMagic, key.market, key.symbol, key.url, key.sha} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	h.Write(binary.LittleEndian.AppendUint64(nil, uint64(key.start)))
	h.Write(meta)
	h.Write(data)
	return h.Sum(nil)
}

func frameSlot(start int64) int64 { return int64(len(frameMagic)) + start/60000%1440*minuteSlot }

// Adjacent minutes are commonly contiguous after prebuilding. Read a
// bounded extent, then verify and decode only the requested minute.
// Each extent uses either owned bytes or a verified daily mapping.
const frameBatch = 8
const frameReadLimit = 512 << 10

type frameReader struct {
	mapping frameMapping
	mapped  bool
	nextKey minuteKey
	next    chan *minuteTradeSnapshot
	pending int
	mu      sync.Mutex
	path    string
	first   int64
	slots   [frameBatch * minuteSlot]byte
	count   int
	offset  int64
	data    []byte
}

func readBinaryMinute(path string, key minuteKey) *minuteTradeSnapshot {
	var r frameReader
	return r.read(path, key, 1)
}

// Join before changing the compressed buffer or its index slots.
func (r *frameReader) drain() {
	if r.next != nil {
		for range r.next {
		}
		r.next = nil
		r.pending = 0
	}
}

func (r *frameReader) read(path string, key minuteKey, limit int) *minuteTradeSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Always join before reusing slots or compressed storage. A matching
	// key includes the verified source digest, symbol and minute.
	var ready *minuteTradeSnapshot
	if r.next != nil {
		if r.path == path && key == r.nextKey {
			ready = <-r.next
			r.pending--
			r.nextKey.start += 60000
			if r.pending == 0 {
				r.next = nil
			}
		} else {
			r.drain()
		}
	}
	delta := key.start - r.first
	if r.path == path && delta >= 0 && delta%60000 == 0 && delta/60000 < int64(r.count) {
		i := int(delta / 60000)
		if ready == nil {
			ready = r.decode(key, i)
		}
		if ready != nil {
			// Only speculate after a second request in the same extent.
			if r.next == nil && i > 0 && i+1 < r.count && runtime.GOMAXPROCS(0) > 1 {
				n := min(3, r.count-i-1)
				done := make(chan *minuteTradeSnapshot, n)
				r.nextKey, r.next, r.pending = key, done, n
				r.nextKey.start += 60000
				go func(k minuteKey) {
					defer close(done)
					for j := 1; j <= n; j++ {
						k.start += 60000
						done <- r.decodeLimited(k, i+j, 1<<20)
					}
				}(key)
			}
			return ready
		}
	}
	r.drain()
	if r.mapped {
		r.data = nil
		r.mapped = false
	}
	r.count = 0
	file, err := os.Open(path + frameSuffix)
	if err != nil {
		return nil
	}
	defer file.Close()
	at := frameSlot(key.start)
	limit = min(limit, frameBatch, (minuteHeader-int(at))/minuteSlot)
	if limit <= 0 {
		return nil
	}
	slots := r.slots[:limit*minuteSlot]
	mapped := limit > 1 && r.mapping.prepare(file)
	if mapped {
		if !r.mapping.slots(file, at, slots) {
			r.mapping.release()
			return nil
		}
	} else if !readIndexSlots(file, frameMagic, at, slots) {
		return nil
	}
	r.offset = int64(binary.LittleEndian.Uint64(r.slots[:]))
	if r.offset < int64(minuteHeader) {
		return nil
	}
	size := 0
	for i := 0; i < limit; i++ {
		slot := r.slots[i*minuteSlot:]
		off := int64(binary.LittleEndian.Uint64(slot))
		n := int(binary.LittleEndian.Uint32(slot[8:]))
		if off != r.offset+int64(size) || n <= 0 || n > s2.MaxEncodedLen(framePrefix+60*barBytes+maxFrameRows*tradeBytes) || (i > 0 && size+n > frameReadLimit) {
			break
		}
		size += n
		r.count++
	}
	if size == 0 {
		return nil
	}
	if mapped && r.offset <= int64(len(r.mapping.data)-size) {
		r.data = r.mapping.data[r.offset : r.offset+int64(size)]
		r.mapped = true
		r.first, r.path = key.start, path
		return r.decode(key, 0)
	}
	if cap(r.data) < size {
		r.data = make([]byte, size)
	}
	r.data = r.data[:size]
	n, err := file.ReadAt(r.data, r.offset)
	if err != nil {
		// A truncated later block must not invalidate a complete first one.
		r.data = r.data[:n]
		r.count = 1
	}
	r.first, r.path = key.start, path
	f := r.decode(key, 0)
	if size > frameReadLimit {
		r.data = nil
		r.count = 0
	}
	return f
}

func (r *frameReader) decode(key minuteKey, i int) *minuteTradeSnapshot {
	return r.decodeLimited(key, i, 0)
}

// Oversized frames are decoded only on explicit request.
func (r *frameReader) decodeLimited(key minuteKey, i, limit int) *minuteTradeSnapshot {
	if r.mapped {
		defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
		defer recoverFrameFault()
	}
	slot := r.slots[i*minuteSlot:][:minuteSlot]
	start := int64(binary.LittleEndian.Uint64(slot)) - r.offset
	n := int64(binary.LittleEndian.Uint32(slot[8:]))
	if start < 0 || start > int64(len(r.data))-n {
		return nil
	}
	data := r.data[start : start+n]
	if limit > 0 {
		size, err := s2.DecodedLen(data)
		if err != nil || size > limit {
			return nil
		}
	}
	if !bytes.Equal(slot[16:], frameChecksum(key, slot[:16], data)) {
		return nil
	}
	return decodeFrame(key, data)
}

// Append the payload before publishing its slot. A torn directory entry
// or stale payload fails its bound checksum and falls back to the CSV index.
var framePublish sync.Mutex

func writeBinaryMinute(path string, key minuteKey, data []byte, budget int64) {
	if len(data) == 0 {
		return
	}
	framePublish.Lock()
	defer framePublish.Unlock()
	name := path + frameSuffix
	size, owned := derivedFileSize(name, frameMagic)
	if !owned || (budget > 0 && max(size, int64(minuteHeader))+int64(len(data)) > budget) {
		return
	}
	flags := os.O_RDWR
	if size == 0 {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := os.OpenFile(name, flags, 0600)
	if err != nil {
		return
	}
	defer file.Close()
	if size < int64(minuteHeader) {
		header := make([]byte, minuteHeader)
		copy(header, frameMagic)
		if _, err = file.Write(header); err != nil {
			return
		}
	}
	// A distinct append descriptor also gives independent processes their
	// own post-write offset. Concurrent publishers can only replace a slot
	// with a complete block or cause a verified miss.
	appendFile, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer appendFile.Close()
	if _, err = appendFile.Write(data); err != nil {
		return
	}
	end, err := appendFile.Seek(0, io.SeekCurrent)
	if err != nil {
		return
	}
	var slot [minuteSlot]byte
	binary.LittleEndian.PutUint64(slot[:], uint64(end-int64(len(data))))
	binary.LittleEndian.PutUint32(slot[8:], uint32(len(data)))
	copy(slot[16:], frameChecksum(key, slot[:16], data))
	_, _ = file.WriteAt(slot[:], frameSlot(key.start))
}

// Use one-based offsets so an empty second never aliases the first bar.
func (f *minuteTradeSnapshot) indexBars() {
	for i := range f.derived.bars {
		second := (f.derived.bars[i].OpenTime - f.start) / 1000
		f.barIndex[second] = uint8(i + 1)
	}
}

// TradeWindow exposes sorted tick values without exporting the backing
// slice or repeating the same five archive strings on every trade.
type TradeWindow struct {
	first, count int
	rows         []ReplayTrade
	expanded     []PublicDataTrade
	bar          *Kline
	frame        *minuteTradeSnapshot
}

// PublicTradeWindow borrows an ordinary provider result for the same loop.
func PublicTradeWindow(rows []PublicDataTrade) TradeWindow { return TradeWindow{expanded: rows} }

func (w TradeWindow) Len() int { return len(w.rows) + len(w.expanded) + w.count }
func (w TradeWindow) At(i int) ReplayTrade {
	if w.count != 0 {
		if uint(i) >= uint(w.count) {
			panic("trade index outside window")
		}
		return w.frame.row(w.first + i)
	}
	if w.expanded == nil {
		return w.rows[i]
	}
	r := &w.expanded[i]
	return ReplayTrade{r.TradeID, r.TradeTime, r.Price, r.Quantity, r.QuoteQuantity, r.IsBuyerMaker}
}

// ReplaySecond is available only after a verified full minute was loaded.
// Unaligned requests, sparse rows and native second archives use Trades.
func (p *AdaptiveResolutionProvider) ReplaySecond(market, symbol string, start, end int64) (TradeWindow, ResolutionEvidence, bool) {
	if start%1000 != 0 || end-start != 999 {
		return TradeWindow{}, ResolutionEvidence{}, false
	}
	p.mu.Lock()
	f := p.minuteTrades
	if f == nil || f.market != market || f.symbol != strings.ToUpper(symbol) || start < f.start || end > f.end {
		p.mu.Unlock()
		return TradeWindow{}, ResolutionEvidence{}, false
	}
	s := (start - f.start) / 1000
	hash := f.seconds[s]
	if hash == "" {
		p.mu.Unlock()
		return TradeWindow{}, ResolutionEvidence{}, false
	}
	p.stats.TradeCacheHits++
	p.stats.MinuteTradeReuseHits++
	p.mu.Unlock()
	a, b := f.offsets[s], f.offsets[s+1]
	view := TradeWindow{frame: f}
	if f.packed != nil {
		view.first, view.count = a, b-a
	} else {
		view.rows = f.rows[a:b]
	}
	if idx := f.barIndex[s]; idx != 0 {
		view.bar = &f.derived.bars[idx-1]
	}
	return view, ResolutionEvidence{EvidenceHash: hash}, true
}

// Covers verifies an immutable slice using the original derived aggregate.
// TradeCount excludes invalid prices, so any excluded row forces a full scan.
func (w TradeWindow) Covers(second Kline) bool {
	b := w.bar
	return b != nil && b.OpenTime == second.OpenTime && b.CloseTime == second.CloseTime &&
		b.TradeCount == int64(w.Len()) && b.Low > 0 && b.Low >= second.Low && b.High <= second.High
}

// Build the full source reference only when an event actually retains it.
func (w TradeWindow) Evidence(start, end int64, e ResolutionEvidence) ResolutionEvidence {
	f := w.frame
	if f == nil {
		return e
	}
	return ResolutionEvidence{Resolution: "trades", SourceRef: f.archiveURL + "#sha256=" + f.archiveSHA + "&" + resolutionRangeTag(start, end), ArchiveURL: f.archiveURL, ArchiveSHA256: f.archiveSHA, Rows: w.Len(), CacheHit: true, EvidenceHash: e.EvidenceHash}
}

func (p *AdaptiveResolutionProvider) CachedSecond(market, symbol string, start, end int64) (TradeWindow, ResolutionEvidence, bool) {
	w, e, ok := p.ReplaySecond(market, symbol, start, end)
	return w, w.Evidence(start, end, e), ok
}

// One pending minute per run bounds memory while overlapping serialization
// with replay. Close drains all writes before the ZIP budget is enforced.
type frameWriter struct {
	mu     sync.Mutex
	jobs   chan func()
	done   chan struct{}
	closed bool
}

func (w *frameWriter) submit(ctx context.Context, path string, key minuteKey, f *minuteTradeSnapshot, budget int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || ctx.Err() != nil || len(f.rows) > maxFrameRows {
		return
	}
	if w.jobs == nil {
		w.jobs = make(chan func(), 1)
		w.done = make(chan struct{})
		go func() {
			defer close(w.done)
			for write := range w.jobs {
				write()
			}
		}()
	}
	select {
	case <-ctx.Done():
	case w.jobs <- func() {
		if ctx.Err() == nil {
			writeBinaryMinute(path, key, encodeFrame(f), budget)
		}
	}:
	}
}

func (w *frameWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed && w.jobs != nil {
		close(w.jobs)
		<-w.done
	}
	w.closed = true
}

// SecondWindow exposes values, never the backing slice of a shared minute.
type SecondWindow struct {
	bars     []Kline
	frame    *minuteTradeSnapshot
	provider *AdaptiveResolutionProvider
}

func (w SecondWindow) Len() int       { return len(w.bars) }
func (w SecondWindow) At(i int) Kline { return w.bars[i] }

func (p *AdaptiveResolutionProvider) ReplayBars(ctx context.Context, market, symbol string, start, end int64) (SecondWindow, ResolutionEvidence, error) {
	bars, e, err := p.secondBars(ctx, market, symbol, start, end)
	w := SecondWindow{bars: bars}
	if len(bars) > 0 && e.Resolution == "1s_from_trades" {
		p.mu.Lock()
		f := p.minuteTrades
		if f != nil && len(f.derived.bars) == len(bars) && &f.derived.bars[0] == &bars[0] {
			w.frame, w.provider = f, p
		}
		p.mu.Unlock()
	}
	if w.frame == nil {
		for i := 1; i < len(bars); i++ {
			if bars[i].OpenTime < bars[i-1].OpenTime {
				bars = append([]Kline(nil), bars...)
				sort.Slice(bars, func(i, j int) bool { return bars[i].OpenTime < bars[j].OpenTime })
				w.bars = bars
				break
			}
		}
	}
	return w, e, err
}

// Inspect only derived bars that cover all source ticks. A sparse or
// native second must still resolve its own chronological evidence.
func (w SecondWindow) tailBounds(from int) (low, high float64, ok bool) {
	f := w.frame
	if f == nil || from < 0 || from >= len(w.bars) {
		return
	}
	low, high = w.bars[from].Low, w.bars[from].High
	for i := from; i < len(w.bars); i++ {
		b := &w.bars[i]
		s := (b.OpenTime - f.start) / 1000
		if s < 0 || s >= 60 || b.OpenTime != f.start+s*1000 || b.CloseTime != b.OpenTime+999 || !(b.Low > 0 && b.High >= b.Low && b.Close >= b.Low && b.Close <= b.High) || b.TradeCount <= 0 || int64(f.offsets[s+1]-f.offsets[s]) != b.TradeCount || f.seconds[s] == "" {
			return 0, 0, false
		}
		low, high = min(low, b.Low), max(high, b.High)
	}
	return low, high, true
}

// Called after the engine proves that every remaining tick passes the
// same gate but no rule can close. Preserve the original evidence order.
func (w SecondWindow) RejectTail(from int, hashes []string, reject func(float64, float64) bool) ([]string, int64) {
	low, high, ok := w.tailBounds(from)
	if !ok || !reject(low, high) {
		return hashes, 0
	}
	var rows int64
	for i := from; i < len(w.bars); i++ {
		b := &w.bars[i]
		hashes = append(hashes, w.frame.seconds[(b.OpenTime-w.frame.start)/1000])
		rows += b.TradeCount
	}
	w.provider.mu.Lock()
	w.provider.stats.TradeCacheHits += len(w.bars) - from
	w.provider.stats.MinuteTradeReuseHits += len(w.bars) - from
	w.provider.mu.Unlock()
	return hashes, rows
}

func (f *minuteTradeSnapshot) rowCount() int { return len(f.rows) + len(f.packed)/tradeBytes }
func (f *minuteTradeSnapshot) row(i int) ReplayTrade {
	if f.columnar {
		b := f.packed
		n := len(b) / tradeBytes
		le := binary.LittleEndian
		return ReplayTrade{int64(le.Uint64(b[8*i:]) + uint64(i)), f.start + int64(le.Uint16(b[8*n+2*i:])), math.Float64frombits(le.Uint64(b[10*n+8*i:])), math.Float64frombits(le.Uint64(b[18*n+8*i:])), math.Float64frombits(le.Uint64(b[26*n+8*i:])), b[34*n+i] == 1}
	}
	if f.packed != nil {
		return packedTrade(f.packed, i, f.start)
	}
	return f.rows[i]
}

func packedTrade(data []byte, i int, start int64) ReplayTrade {
	b := data[i*tradeBytes:][:tradeBytes]
	le := binary.LittleEndian
	return ReplayTrade{int64(le.Uint64(b)), start + int64(le.Uint16(b[8:])), math.Float64frombits(le.Uint64(b[10:])), math.Float64frombits(le.Uint64(b[18:])), math.Float64frombits(le.Uint64(b[26:])), b[34] == 1}
}

func (r *frameReader) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drain()
	r.mapping.release()
	r.mapped = false
	r.data = nil
	r.count = 0
}

// Prices copies just the requested price lanes, without decoding the
// timestamp, volume, ID or side columns of a verified trade frame.
func (w TradeWindow) Prices(from int, dst []float64) {
	if from < 0 || from > w.Len() || len(dst) > w.Len()-from {
		panic("price block outside trade window")
	}
	if w.count != 0 && w.frame.columnar {
		n := w.frame.rowCount()
		start := 10*n + 8*(w.first+from)
		data := w.frame.packed[start : start+8*len(dst)]
		for i := range dst {
			dst[i] = math.Float64frombits(binary.LittleEndian.Uint64(data[i*8:]))
		}
		return
	}
	for i := range dst {
		dst[i] = w.At(from + i).Price
	}
}
