package backtest

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/expr-lang/expr/parser"
)

// Shared syntax is read-only. Binding, execution, dependency watches and
// indicator slots remain local to a single replay. Never pass these trees
// to the Expr type checker or optimizer, which can mutate nodes.
var replaySyntax = struct {
	sync.RWMutex
	trees map[string]*parser.Tree
	bytes int
}{trees: make(map[string]*parser.Tree)}

func parseReplayRule(code string) (*parser.Tree, error) {
	replaySyntax.RLock()
	tree := replaySyntax.trees[code]
	replaySyntax.RUnlock()
	if tree != nil {
		return tree, nil
	}
	tree, err := parser.Parse(code)
	if err != nil || len(code) > 64<<10 {
		return tree, err
	}
	replaySyntax.Lock()
	defer replaySyntax.Unlock()
	if existing := replaySyntax.trees[code]; existing != nil {
		return existing, nil
	}
	// Bound both the number of entries and aggregate input length.
	if len(replaySyntax.trees) >= 512 || replaySyntax.bytes+len(code) > 1<<20 {
		clear(replaySyntax.trees)
		replaySyntax.bytes = 0
	}
	replaySyntax.trees[code] = tree
	replaySyntax.bytes += len(code)
	return tree, nil
}

// Consecutive parameter sweeps share immutable rule definitions. Keep
// just the last small document and never attach VM state to its rules.
type replayRuleSet struct {
	raw   string
	rules []Rule
}

var lastReplayRules atomic.Pointer[replayRuleSet]

func decodeReplayRules(raw string) ([]Rule, error) {
	if last := lastReplayRules.Load(); last != nil && last.raw == raw {
		return last.rules, nil
	}
	var rules []Rule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, err
	}
	if len(raw) <= 128<<10 && len(rules) <= 512 {
		lastReplayRules.Store(&replayRuleSet{raw, rules})
	}
	return rules, nil
}
