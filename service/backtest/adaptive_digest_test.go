package backtest

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestAdaptiveDigestRequiresIdenticalInput(t *testing.T) {
	v := make([]string, 4100)
	for i := range v {
		v[i] = fmt.Sprintf("%064x", len(v)-i)
	}
	check := func(base string, items []string) {
		want := mergeEvidenceHashes(base, slices.Clone(items))
		if got := replayEvidenceHash(base, slices.Clone(items)); got != want {
			t.Errorf("changed evidence for %q", base)
		}
	}
	check("a", v)
	check("a", v)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			copyOf := slices.Clone(v)
			copyOf[i*1000] = v[1]
			check("a", copyOf)
			check("b", copyOf)
			copyOf[2] = "bad"
			check("b", copyOf)
		})
	}
	wg.Wait()
	check("a", v)
}
