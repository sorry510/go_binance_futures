package strategy

import (
	"container/list"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

// Expr programs are immutable. Only the compilation is shared; each expr.Run
// creates its own VM, so evaluating concurrent symbols never shares state.
// The key includes the *actual* environment types, not just the rule/code:
// Futures, Spot and COIN-M have different Position/Positions layouts.
const maxCompiledRules = 256

type compiledRuleKey struct {
	code           string
	environment    string
	asBool         bool
	allowUndefined bool
	replay         bool
}

type compiledRuleEntry struct {
	key     compiledRuleKey
	program *vm.Program
}

type compiledRuleCache struct {
	mu      sync.Mutex
	entries map[compiledRuleKey]*list.Element
	recent  list.List
}

var sharedCompiledRules = compiledRuleCache{
	entries: make(map[compiledRuleKey]*list.Element),
}

// CompileRule caches successful Expr compilation using exact source text,
// environment variable names/types, and compiler options. No cached result
// ever contains prices, indicator values, positions or exchange account data.
// A bounded LRU avoids unbounded memory use during strategy research.
func CompileRule(code string, environment map[string]interface{}, asBool, allowUndefined bool) (*vm.Program, error) {
	return compileRule(code, environment, asBool, allowUndefined, false, ruleEnvironmentSignature(environment))
}

// ReplayCompiler is valid only for the current evaluation. Compute the
// environment type signature once, even when many rules share it.
func ReplayCompiler(environment map[string]any) func(string) (*vm.Program, error) {
	signature := ruleEnvironmentSignature(environment)
	return func(code string) (*vm.Program, error) {
		return compileRule(code, environment, false, false, true, signature)
	}
}

func compileRule(code string, environment map[string]any, asBool, allowUndefined, replay bool, signature string) (*vm.Program, error) {
	if strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("empty strategy expression")
	}
	key := compiledRuleKey{
		code:           code,
		replay:         replay,
		environment:    signature,
		asBool:         asBool,
		allowUndefined: allowUndefined,
	}
	sharedCompiledRules.mu.Lock()

	if entry := sharedCompiledRules.entries[key]; entry != nil {
		sharedCompiledRules.recent.MoveToFront(entry)
		p := entry.Value.(compiledRuleEntry).program
		sharedCompiledRules.mu.Unlock()
		return p, nil
	}

	sharedCompiledRules.mu.Unlock()
	var disk *replayDisk
	if replay && len(code) >= 192 && len(code) <= 64<<10 {
		disk = localReplayDisk()
	}
	if hit := disk.load(key); hit != nil {
		return rememberProgram(key, hit), nil
	}
	options := []expr.Option{expr.Env(environment)}
	if asBool {
		options = append(options, expr.AsBool())
	}
	if allowUndefined {
		options = append(options, expr.AllowUndefinedVariables())
	}
	program, err := expr.Compile(code, options...)
	if err != nil {
		// Invalid expressions are not cached: corrected code must compile.
		return nil, err
	}
	disk.enqueue(key, program)
	return rememberProgram(key, program), nil
}

func rememberProgram(key compiledRuleKey, program *vm.Program) *vm.Program {
	sharedCompiledRules.mu.Lock()
	defer sharedCompiledRules.mu.Unlock()
	if entry := sharedCompiledRules.entries[key]; entry != nil {
		sharedCompiledRules.recent.MoveToFront(entry)
		return entry.Value.(compiledRuleEntry).program
	}
	entry := sharedCompiledRules.recent.PushFront(compiledRuleEntry{key: key, program: program})
	sharedCompiledRules.entries[key] = entry
	if sharedCompiledRules.recent.Len() > maxCompiledRules {
		oldest := sharedCompiledRules.recent.Back()
		delete(sharedCompiledRules.entries, oldest.Value.(compiledRuleEntry).key)
		sharedCompiledRules.recent.Remove(oldest)
	}
	return program
}

func ruleEnvironmentSignature(environment map[string]interface{}) string {
	names := make([]string, 0, len(environment))
	for name := range environment {
		names = append(names, name)
	}
	sort.Strings(names)
	var out strings.Builder
	out.Grow(len(names) * 40)
	var digits [24]byte
	for _, name := range names {
		out.Write(strconv.AppendInt(digits[:0], int64(len(name)), 10))
		out.WriteByte(':')
		out.WriteString(name)
		// Keep the existing length-prefixed type signature byte-for-byte.
		typ := reflect.TypeOf(environment[name])
		signature, pkg := "<nil>", ""
		n := len(signature)
		if typ != nil {
			signature = typ.String()
			n = len(signature)
			if typ.Name() != "" {
				pkg = typ.PkgPath()
				n += 1 + len(pkg)
			}
		}
		out.Write(strconv.AppendInt(digits[:0], int64(n), 10))
		out.WriteByte(':')
		out.WriteString(signature)
		if n != len(signature) {
			out.WriteByte('@')
			out.WriteString(pkg)
		}
		out.WriteByte(';')
	}
	return out.String()
}
