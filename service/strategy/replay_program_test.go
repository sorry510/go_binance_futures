package strategy

import (
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

func TestReplayProgramRoundTrip(t *testing.T) {
	type indicator struct{ Data []float64 }
	dir := filepath.Join(t.TempDir(), "rules")
	disk := openReplayDisk(dir)
	if disk == nil {
		t.Fatal("cache unavailable")
	}
	env := map[string]any{"x": 2.0, "indicator": indicator{[]float64{1, 3, 4}}}
	for _, code := range []string{
		"let p = x + 1.25; p > indicator.Data[0] && p <= indicator.Data[2]",
		"let m = mean(indicator.Data); abs(x-m) < max(x, 3.5)",
		"all(indicator.Data, {# > x}) || x < -0.25",
		"indicator.Data[int(x)] > 0",
	} {
		program, err := expr.Compile(code, expr.Env(env))
		if err != nil {
			t.Fatal(err)
		}
		key := compiledRuleKey{code: code, environment: ruleEnvironmentSignature(env), replay: true}
		disk.save(key, program)
		loaded := openReplayDisk(dir).load(key)
		if loaded == nil || !reflect.DeepEqual(program.Locations(), loaded.Locations()) {
			t.Fatalf("not restored %s", code)
		}
		for _, x := range []float64{-1, 0, 1, 2, 3, 5, 12} {
			env["x"] = x
			want, e := vm.Run(program, env)
			got, f := vm.Run(loaded, env)
			if !reflect.DeepEqual(want, got) || (e == nil) != (f == nil) || (e != nil && e.Error() != f.Error()) {
				t.Fatalf("%s x=%g got %v/%v want %v/%v", code, x, got, f, want, e)
			}
		}
		path, _ := disk.record(key)
		bytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, other := range []compiledRuleKey{{code: code + " ", environment: key.environment}, {code: code, environment: "other"}} {
			swapped, _ := disk.record(other)
			if err := os.WriteFile(swapped, bytes, 0600); err != nil {
				t.Fatal(err)
			}
			if disk.load(other) != nil {
				t.Fatal("foreign program accepted")
			}
		}
		bytes[len(bytes)-1] ^= 1
		if err := os.WriteFile(path, bytes, 0600); err != nil {
			t.Fatal(err)
		}
		if disk.load(key) != nil {
			t.Fatal("modified program accepted")
		}
	}
}

func TestReplayConcurrentPublication(t *testing.T) {
	d := openReplayDisk(filepath.Join(t.TempDir(), "rules"))
	if d == nil {
		t.Fatal("missing private directory")
	}
	key := compiledRuleKey{code: "x + 1"}
	p, err := expr.Compile(key.code, expr.Env(map[string]any{"x": 1}))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			d.save(key, p)
			if d.load(key) == nil {
				t.Error("partial publication")
			}
		})
	}
	wg.Wait()
}

func TestReplayPrefetchValidatesEverySlot(t *testing.T) {
	d := openReplayDisk(filepath.Join(t.TempDir(), "cache"))
	if d == nil {
		t.Fatal("cache disabled")
	}
	k := compiledRuleKey{code: "x * 2", environment: "int"}
	p, err := expr.Compile(k.code, expr.Env(map[string]any{"x": 1}))
	if err != nil {
		t.Fatal(err)
	}
	d.save(k, p)
	d.prefetch()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if d.load(k) == nil {
				t.Error("prefetch missed")
			}
		})
	}
	wg.Wait()
	next := openReplayDisk(d.dir)
	next.build += "changed"
	next.prefetch()
	if next.load(k) != nil {
		t.Fatal("wrong build reused")
	}
}

func TestReplayBindingRecordRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rules")
	d := openReplayDisk(dir)
	if d == nil {
		t.Fatal("cache disabled")
	}
	k := compiledRuleKey{code: "config\x00rules", environment: "adaptive-plan-v1"}
	d.publish(k, []byte("bindings"))
	next := openReplayDisk(dir)
	next.prefetch()
	if string(next.readPayload(k)) != "bindings" {
		t.Fatal("missing bindings after restart")
	}
	p, _ := d.record(k)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err = os.WriteFile(p, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if openReplayDisk(dir).readPayload(k) != nil {
		t.Fatal("corrupt plan accepted")
	}
}
