package backtest

import (
	"hash/maphash"
	"strings"
	"sync/atomic"
)

// Replays can observe identical historical evidence even when the strategy
// and fills differ. Match every byte before reusing a sorted digest. Keep
// four compact copies (at most 16 MiB), never references to trade frames.
type evidenceSequence struct {
	base, ordered, digest string
}

var recentEvidence [4]atomic.Pointer[evidenceSequence]

func (s *evidenceSequence) matches(base string, hashes []string) bool {
	if s == nil || s.base != base || len(s.ordered) != 64*len(hashes) {
		return false
	}
	for i, v := range hashes {
		if v != s.ordered[i*64:(i+1)*64] {
			return false
		}
	}
	return true
}

func replayEvidenceHash(base string, hashes []string) string {
	if len(hashes) < 4096 || len(hashes) > 65536 || len(base) > 256 {
		return mergeEvidenceHashes(base, hashes)
	}
	key := maphash.String(entrySeed, hashes[len(hashes)-1]) ^ uint64(len(hashes))
	slot := &recentEvidence[key%uint64(len(recentEvidence))]
	if prev := slot.Load(); prev.matches(base, hashes) {
		return prev.digest
	}
	var b strings.Builder
	b.Grow(len(hashes) * 64)
	for _, v := range hashes {
		if len(v) != 64 {
			return mergeEvidenceHashes(base, hashes)
		}
		b.WriteString(v)
	}
	digest := mergeEvidenceHashes(base, hashes)
	slot.Store(&evidenceSequence{base: strings.Clone(base), ordered: b.String(), digest: digest})
	return digest
}
