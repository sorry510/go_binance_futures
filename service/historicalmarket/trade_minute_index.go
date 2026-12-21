package historicalmarket

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/klauspost/compress/s2"
)

// Each UTC minute has a fixed slot (offset, length, preceding row count,
// SHA-256) and an independently compressed CSV block. The source ZIP is
// still verified by FetchArchive before any lookup.
const (
	minuteMagic       = "BTMIN01\n"
	minuteIndexSuffix = ".minutes-v1"
	minuteSlot        = 48
	minuteHeader      = len(minuteMagic) + 1440*minuteSlot
	maxMinuteCSV      = 32 << 20
)

var indexBuilders sync.Map

func minuteChecksum(a PublicDataArchive, start int64, meta, data []byte) []byte {
	h := sha256.New()
	h.Write([]byte(a.SHA256))
	h.Write(binary.LittleEndian.AppendUint64(nil, uint64(start)))
	h.Write(meta)
	h.Write(data)
	return h.Sum(nil)
}

// Only manage files created by this version. A foreign file at the
// target path must never be replaced or pruned.
func derivedFileSize(path, signature string) (int64, bool) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, true
	}
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	var magic [len(minuteMagic)]byte
	if _, err = io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != signature {
		return 0, false
	}
	return info.Size(), true
}

// Split only previously validated plain records. The regular visitor
// still parses all numeric fields, performs range checks and reports errors.
type tradeMinuteBlock struct {
	raw    []byte
	before int
}

func (b *tradeMinuteBlock) visit(ctx context.Context, visit func([]string, int) error) error {
	var fields [6]string
	records := string(b.raw)
	for records != "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, rest, _ := strings.Cut(records, "\n")
		records = rest
		line = strings.TrimSuffix(line, "\r")
		for i := range fields {
			fields[i], line, _ = strings.Cut(line, ",")
		}
		b.before++
		if err := visit(fields[:], b.before); err != nil {
			return err
		}
	}
	return nil
}

func readMinuteBlock(a PublicDataArchive, start int64) *tradeMinuteBlock {
	file, err := os.Open(a.Path + minuteIndexSuffix)
	if err != nil {
		return nil
	}
	defer file.Close()
	var slot [minuteSlot]byte
	if !readIndexSlots(file, minuteMagic, int64(len(minuteMagic))+start/60000%1440*minuteSlot, slot[:]) {
		return nil
	}
	le := binary.LittleEndian
	off, n := int64(le.Uint64(slot[:])), int(le.Uint32(slot[8:]))
	if off < int64(minuteHeader) || n <= 0 || n > s2.MaxEncodedLen(maxMinuteCSV) {
		return nil
	}
	data := make([]byte, n)
	if _, err = file.ReadAt(data, off); err != nil || !bytes.Equal(slot[16:], minuteChecksum(a, start, slot[:16], data)) {
		return nil
	}
	size, err := s2.DecodedLen(data)
	if err != nil || size > maxMinuteCSV {
		return nil
	}
	raw, err := s2.Decode(nil, data)
	if err != nil {
		return nil
	}
	return &tradeMinuteBlock{raw: raw, before: int(le.Uint32(slot[12:]))}
}

// Called under parseMu. Only canonical daily archives resolved by this
// client are eligible. Failed builds are bypassed for the rest of the run.
func (c *PublicDataClient) indexedMinute(ctx context.Context, a PublicDataArchive, start, end int64) *tradeMinuteBlock {
	if ctx.Err() != nil || c.ownsCacheDir || start <= 0 || start%60000 != 0 || end-start != 59999 || a.Spec.Kind != ArchiveKindTrades || a.Spec.Period != ArchivePeriodDaily || !validSHA256Hex(a.SHA256) {
		return nil
	}
	c.mu.Lock()
	known, ok := c.archives[a.URL]
	c.mu.Unlock()
	if !ok || known.Path != a.Path || known.SHA256 != a.SHA256 || known.Spec != a.Spec || known.Size != a.Size {
		return nil
	}
	if c.prefetch != nil && c.prefetch.path == a.Path {
		c.finishPrefetch(false)
	}
	if hit := readMinuteBlock(a, start); hit != nil {
		return hit
	}
	// For a short remaining range or an early probe, stream only as far
	// as needed. Continue that stream instead of re-inflating its prefix.
	// Existing indexes always win, and explicit prebuilds stay exhaustive.
	// Late probes have already paid most of the DEFLATE prefix cost;
	// indexing that prefix prevents a full rescan after a parameter change.
	offset := start % 86400000
	if c.demandRead && c.replayEnd >= start && ((c.replayEnd-start < 60*60000 && offset < 12*3600000) ||
		offset < 3*3600000 || (c.tradeScanner != nil && c.tradeScanner.archiveURL == a.URL &&
		c.tradeScanner.archiveSHA == a.SHA256 && c.tradeScanner.lastTime < start)) {
		return nil
	}
	if c.indexAttempt == a.Path+a.SHA256 || ctx.Err() != nil {
		return nil
	}
	c.indexAttempt = a.Path + a.SHA256
	// Competing clients can always use their original scanner without
	// waiting on a different run's context or disk.
	if _, busy := indexBuilders.LoadOrStore(a.Path, true); busy {
		return nil
	}
	defer indexBuilders.Delete(a.Path)
	if _, owned := derivedFileSize(a.Path+minuteIndexSuffix, minuteMagic); !owned {
		return nil
	}
	if c.maxCacheBytes > 0 && a.Size+int64(minuteHeader) > c.maxCacheBytes {
		return nil
	}
	day := start - start%86400000
	c.prefetchNextDay(ctx, a, day)
	if !c.buildMinuteIndex(ctx, a, day) {
		return nil
	}
	return readMinuteBlock(a, start)
}

func (c *PublicDataClient) buildMinuteIndex(ctx context.Context, a PublicDataArchive, day int64) bool {
	out, err := os.CreateTemp(c.cacheDir, ".bt3-index-*.part")
	if err != nil {
		return false
	}
	defer os.Remove(out.Name())
	defer out.Close()
	if _, err = out.Seek(int64(minuteHeader), io.SeekStart); err != nil {
		return false
	}
	scan, err := openCSVWithInflater(a, newIndexInflater)
	if err != nil {
		return false
	}
	c.scannerOpens++
	defer closePublicDataCSVScanner(scan)
	// Keep ZIP inflation, line splitting and S2 encoding on separate
	// workers. A fixed buffer pool bounds outstanding decoded minutes.
	type block struct {
		data   []byte
		before uint32
	}
	free := make(chan []byte, 3)
	for range cap(free) {
		free <- nil
	}
	blocks := make(chan block, cap(free))
	work, cancel := context.WithCancel(ctx)
	var complete bool
	go func() {
		defer close(blocks)
		complete = splitTradeMinutes(work, scan.buffer, day, func(data []byte, before uint32) ([]byte, bool) {
			select {
			case <-work.Done():
				return nil, false
			case next := <-free:
				blocks <- block{data, before}
				return next[:0], true
			}
		})
	}()
	defer func() {
		cancel()
		for range blocks {
		}
	}()
	header := make([]byte, minuteHeader)
	copy(header, minuteMagic)
	dst := bufio.NewWriterSize(out, 1<<20)
	offset := int64(minuteHeader)
	var encoded []byte
	current := 0
	for b := range blocks {
		encoded = s2.Encode(encoded, b.data)
		free <- b.data
		slot := header[len(minuteMagic)+current*minuteSlot:][:minuteSlot]
		binary.LittleEndian.PutUint64(slot, uint64(offset))
		binary.LittleEndian.PutUint32(slot[8:], uint32(len(encoded)))
		binary.LittleEndian.PutUint32(slot[12:], b.before)
		copy(slot[16:], minuteChecksum(a, day+int64(current)*60000, slot[:16], encoded))
		if c.maxCacheBytes > 0 && offset+int64(len(encoded))+a.Size > c.maxCacheBytes {
			return false
		}
		if _, err := dst.Write(encoded); err != nil {
			return false
		}
		offset += int64(len(encoded))
		current++
	}
	if !complete || current != 1440 {
		return false
	}
	if ctx.Err() != nil || dst.Flush() != nil {
		return false
	}
	if _, err = out.WriteAt(header, 0); err != nil || out.Close() != nil {
		return false
	}
	return os.Rename(out.Name(), a.Path+minuteIndexSuffix) == nil
}

func splitTradeMinutes(ctx context.Context, src *bufio.Reader, day int64, emit func([]byte, uint32) ([]byte, bool)) bool {
	var minute []byte
	var rows, before uint32
	current := 0
	flush := func() bool {
		var ok bool
		minute, ok = emit(minute, before)
		before = rows
		current++
		return ok
	}
	// The fast splitter accepts only unquoted, minute-ordered exchange rows.
	// Preserve the original CSV parser for unusual input and error reporting.
	for {
		if rows == ^uint32(0) || (rows%1024 == 0 && ctx.Err() != nil) {
			return false
		}
		line, err := src.ReadSlice('\n')
		if err != nil && err != io.EOF {
			return false
		}
		if len(line) == 0 {
			break
		}
		if rows == 0 && bytes.Equal(bytes.TrimRight(line, "\r\n"), []byte("id,price,qty,quote_qty,time,is_buyer_maker")) {
			rows++
			before = rows
			continue
		}
		at, ok := plainTradeMillis(line)
		if !ok || at < day || at >= day+86400000 {
			return false
		}
		m := int((at - day) / 60000)
		if m < current {
			return false
		}
		for current < m {
			if !flush() {
				return false
			}
		}
		if len(minute)+len(line) > maxMinuteCSV {
			return false
		}
		minute = append(minute, line...)
		rows++
	}
	for current < 1440 {
		if !flush() {
			return false
		}
	}
	return true
}
