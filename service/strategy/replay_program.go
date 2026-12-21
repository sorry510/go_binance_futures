package strategy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/builtin"
	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/vm"
	rt "github.com/expr-lang/expr/vm/runtime"
)

// Cache only the execution representation used by adaptive replays.
// No Go pointers, account state, or environment values are serialized.
type replayImage struct {
	Ops       []vm.Opcode
	Args      []int
	Locations []file.Location
	Constants []replayLiteral
	Builtins  []string
	Variables int
}
type replayLiteral struct {
	Kind  byte
	I     int
	F     float64
	S     string
	Field *rt.Field
}

type builtinSites map[file.Location]string

func (sites builtinSites) Visit(n *ast.Node) {
	if b, ok := (*n).(*ast.BuiltinNode); ok {
		if prior, exists := sites[b.Location()]; exists && prior != b.Name {
			sites[b.Location()] = ""
		} else {
			sites[b.Location()] = b.Name
		}
	}
}

func freezeReplay(p *vm.Program) *replayImage {
	if len(p.Bytecode) > 16384 {
		return nil
	}
	m := &replayImage{Ops: p.Bytecode, Args: p.Arguments, Locations: p.Locations()}
	var sites builtinSites
	for i, op := range p.Bytecode {
		n := p.Arguments[i]
		switch op {
		case vm.OpStore, vm.OpLoadVar:
			m.Variables = max(m.Variables, n+1)
		case vm.OpLoadFunc, vm.OpCall0, vm.OpCall1, vm.OpCall2, vm.OpCall3:
			if sites == nil {
				sites = make(builtinSites)
				node := p.Node()
				ast.Walk(&node, sites)
			}
			name := sites[m.Locations[i]]
			id, ok := builtin.Index[name]
			if !ok || builtin.Builtins[id].Func == nil || n < 0 || n > len(m.Builtins) {
				return nil
			}
			if n == len(m.Builtins) {
				m.Builtins = append(m.Builtins, name)
			} else if m.Builtins[n] != name {
				return nil
			}
		case vm.OpMethod, vm.OpLoadMethod, vm.OpCall, vm.OpCallFast, vm.OpCallTyped, vm.OpCallSafe, vm.OpProfileStart, vm.OpProfileEnd:
			return nil
		}
	}
	for _, v := range p.Constants {
		var l replayLiteral
		switch x := v.(type) {
		case int:
			l.Kind, l.I = 'i', x
		case float64:
			l.Kind, l.F = 'f', x
		case string:
			l.Kind, l.S = 's', x
		case *rt.Field:
			l.Kind, l.Field = 'r', x
		default:
			return nil
		}
		m.Constants = append(m.Constants, l)
	}
	return m
}

func (m *replayImage) program(code string) *vm.Program {
	if len(m.Ops) == 0 || len(m.Ops) != len(m.Args) || len(m.Ops) != len(m.Locations) || m.Variables < 0 || m.Variables > len(m.Ops) {
		return nil
	}
	constants := make([]any, len(m.Constants))
	for i, l := range m.Constants {
		switch l.Kind {
		case 'i':
			constants[i] = l.I
		case 'f':
			constants[i] = l.F
		case 's':
			constants[i] = l.S
		case 'r':
			if l.Field == nil {
				return nil
			}
			constants[i] = l.Field
		default:
			return nil
		}
	}
	functions := make([]vm.Function, len(m.Builtins))
	for i, name := range m.Builtins {
		id, ok := builtin.Index[name]
		if !ok || builtin.Builtins[id].Func == nil {
			return nil
		}
		functions[i] = builtin.Builtins[id].Func
	}
	return vm.NewProgram(file.NewSource(code), nil, m.Locations, m.Variables, constants, m.Ops, m.Args, functions, nil, nil)
}

// A private directory and authenticated records keep malformed files out
// of the VM. Slot collisions are misses. Replacing the executable invalidates
// field offsets, builtin IDs and bytecode together.
const maxReplayBytes = 128 << 10

type replayDisk struct {
	dir, build string
	key        []byte
	prefetched map[string]func() []byte
}

var localReplayDisk = sync.OnceValue(func() *replayDisk {
	dir := os.Getenv("ADAPTIVE_RULE_CACHE_DIR")
	if dir == "off" {
		return nil
	}
	if dir == "" {
		if strings.HasSuffix(os.Args[0], ".test") {
			return nil
		}
		home, err := os.UserCacheDir()
		if err != nil {
			return nil
		}
		dir = filepath.Join(home, "go_binance_futures", "adaptive-rules-v1")
	}
	disk := openReplayDisk(dir)
	if disk != nil {
		disk.prefetch()
	}
	return disk
})

func openReplayDisk(dir string) *replayDisk {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	stat, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	if os.MkdirAll(dir, 0700) != nil {
		return nil
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil
	}
	path := filepath.Join(dir, "key")
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
		var secret [32]byte
		rand.Read(secret[:])
		_, err = f.Write(secret[:])
		if f.Close() != nil || err != nil {
			return nil
		}
	}
	keyInfo, err := os.Lstat(path)
	if err != nil || !keyInfo.Mode().IsRegular() || keyInfo.Mode().Perm()&0077 != 0 || keyInfo.Size() != 32 {
		return nil
	}
	key, err := os.ReadFile(path)
	if err != nil || len(key) != 32 {
		return nil
	}
	return &replayDisk{dir: dir, build: fmt.Sprintf("1/%s/%d/%d", exe, stat.Size(), stat.ModTime().UnixNano()), key: key}
}

func (d *replayDisk) record(k compiledRuleKey) (string, []byte) {
	id := sha256.Sum256([]byte(d.build + "\x00" + k.environment + "\x00" + k.code))
	prefix := "entry-"
	if k.environment == "adaptive-plan-v1" {
		prefix = "plans-"
	}
	return filepath.Join(d.dir, fmt.Sprintf("%s%03x", prefix, int(id[0])*4+int(id[1]&3))), id[:]
}

// Prime a bounded snapshot of the previous process's records. The
// reader and first caller share one read. A newly written slot is already
// represented by the in-memory LRU and becomes visible on next launch.
func (d *replayDisk) prefetch() {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	d.prefetched = make(map[string]func() []byte)
	var queue []func() []byte
	for _, e := range entries {
		if len(e.Name()) != 9 || (!strings.HasPrefix(e.Name(), "entry-") && !strings.HasPrefix(e.Name(), "plans-")) || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(d.dir, e.Name())
		read := sync.OnceValue(func() []byte { return readReplayRecord(path) })
		d.prefetched[path] = read
		queue = append(queue, read)
		if len(queue) == 2048 {
			break
		}
	}
	if len(queue) > 0 {
		go func() {
			budget := 4 << 20
			for _, read := range queue {
				if budget < maxReplayBytes {
					break
				}
				budget -= len(read())
			}
		}()
	}
}

func readReplayRecord(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxReplayBytes || info.Size() <= sha256.Size {
		return nil
	}
	raw := make([]byte, info.Size())
	_, err = io.ReadFull(f, raw)
	if err != nil || len(raw) <= sha256.Size || len(raw) > maxReplayBytes {
		return nil
	}
	return raw
}

func (d *replayDisk) readPayload(k compiledRuleKey) []byte {
	if d == nil {
		return nil
	}
	path, id := d.record(k)
	var raw []byte
	if d.prefetched != nil {
		read := d.prefetched[path]
		if read == nil {
			return nil
		}
		raw = read()
	} else {
		raw = readReplayRecord(path)
	}
	if len(raw) <= sha256.Size {
		return nil
	}
	mac := hmac.New(sha256.New, d.key)
	mac.Write(id)
	mac.Write(raw[sha256.Size:])
	if !hmac.Equal(raw[:sha256.Size], mac.Sum(nil)) {
		return nil
	}
	return raw[sha256.Size:]
}

func (d *replayDisk) load(k compiledRuleKey) *vm.Program {
	raw := d.readPayload(k)
	if raw == nil {
		return nil
	}
	image := unpackReplay(raw)
	if image == nil {
		return nil
	}
	return image.program(k.code)
}

type replayWrite struct {
	plan    func() []byte
	disk    *replayDisk
	key     compiledRuleKey
	program *vm.Program
}

var replayWrites = sync.OnceValue(func() chan replayWrite {
	q := make(chan replayWrite, 16)
	go func() {
		for task := range q {
			if task.plan != nil {
				task.disk.publish(task.key, task.plan())
			} else {
				task.disk.save(task.key, task.program)
			}
		}
	}()
	return q
})

// A saturated queue drops optional writes, never execution work.
func (d *replayDisk) enqueue(k compiledRuleKey, p *vm.Program) {
	if d == nil {
		return
	}
	select {
	case replayWrites() <- replayWrite{disk: d, key: k, program: p}:
	default:
	}
}

func (d *replayDisk) save(k compiledRuleKey, p *vm.Program) {
	// The external AST walker panics on unknown node types. A new
	// optimizer node must not terminate a background cache worker.
	defer func() { _ = recover() }()
	if d == nil {
		return
	}
	image := freezeReplay(p)
	if image == nil {
		return
	}
	d.publish(k, image.pack())
}

// ReplayPlan retrieves authenticated binding instructions independently
// of the environment-specific VM programs. Callers must not mutate the data.
func ReplayPlan(identity string) []byte {
	return localReplayDisk().readPayload(compiledRuleKey{environment: "adaptive-plan-v1", code: identity})
}

// SaveReplayPlan queues an immutable plan, never live environment values.
func SaveReplayPlan(identity string, encode func() []byte) {
	if d := localReplayDisk(); d != nil {
		select {
		case replayWrites() <- replayWrite{disk: d, key: compiledRuleKey{environment: "adaptive-plan-v1", code: identity}, plan: encode}:
		default:
		}
	}
}

func (d *replayDisk) publish(k compiledRuleKey, data []byte) {
	if len(data) == 0 {
		return
	}
	if len(data)+sha256.Size > maxReplayBytes {
		return
	}
	path, id := d.record(k)
	mac := hmac.New(sha256.New, d.key)
	mac.Write(id)
	mac.Write(data)
	f, err := os.CreateTemp(d.dir, ".rule-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(mac.Sum(nil), data...))
	if f.Close() == nil && err == nil {
		_ = os.Rename(f.Name(), path)
	}
}

// Signed varints preserve negative operands. Keep source locations so
// VM diagnostics on cache hits use the original expression positions.
func (m *replayImage) pack() []byte {
	b := make([]byte, 0, 8*len(m.Ops))
	put := func(n int) { b = binary.AppendVarint(b, int64(n)) }
	str := func(s string) { put(len(s)); b = append(b, s...) }
	put(m.Variables)
	put(len(m.Ops))
	for i, op := range m.Ops {
		b = append(b, byte(op))
		put(m.Args[i])
		put(m.Locations[i].From)
		put(m.Locations[i].To)
	}
	put(len(m.Builtins))
	for _, name := range m.Builtins {
		str(name)
	}
	put(len(m.Constants))
	for _, c := range m.Constants {
		b = append(b, c.Kind)
		switch c.Kind {
		case 'i':
			put(c.I)
		case 's':
			str(c.S)
		case 'f':
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(c.F))
		case 'r':
			put(len(c.Field.Index))
			for _, v := range c.Field.Index {
				put(v)
			}
			put(len(c.Field.Path))
			for _, v := range c.Field.Path {
				str(v)
			}
		}
	}
	return b
}

// Decode only after authentication. All lengths are bounded by the
// remaining payload, including nested field paths.
func unpackReplay(b []byte) *replayImage {
	bad := false
	get := func() int {
		v, n := binary.Varint(b)
		if n <= 0 {
			bad = true
			return 0
		}
		b = b[n:]
		return int(v)
	}
	size := func() int {
		v := get()
		if v < 0 || v > len(b) {
			bad = true
			return 0
		}
		return v
	}
	str := func() string { n := size(); s := string(b[:n]); b = b[n:]; return s }
	m := &replayImage{Variables: get()}
	n := size()
	if n == 0 || n > 16384 || n > len(b)/4 {
		return nil
	}
	m.Ops = make([]vm.Opcode, n)
	m.Args = make([]int, n)
	m.Locations = make([]file.Location, n)
	for i := range m.Ops {
		if len(b) < 4 {
			return nil
		}
		m.Ops[i] = vm.Opcode(b[0])
		b = b[1:]
		m.Args[i] = get()
		m.Locations[i] = file.Location{From: get(), To: get()}
	}
	m.Builtins = make([]string, size())
	for i := range m.Builtins {
		m.Builtins[i] = str()
	}
	m.Constants = make([]replayLiteral, size())
	for i := range m.Constants {
		if len(b) == 0 {
			return nil
		}
		c := &m.Constants[i]
		c.Kind = b[0]
		b = b[1:]
		switch c.Kind {
		case 'i':
			c.I = get()
		case 's':
			c.S = str()
		case 'f':
			if len(b) < 8 {
				return nil
			}
			c.F = math.Float64frombits(binary.LittleEndian.Uint64(b))
			b = b[8:]
		case 'r':
			field := &rt.Field{Index: make([]int, size())}
			for j := range field.Index {
				field.Index[j] = get()
			}
			field.Path = make([]string, size())
			for j := range field.Path {
				field.Path[j] = str()
			}
			c.Field = field
		default:
			return nil
		}
	}
	if bad || len(b) != 0 {
		return nil
	}
	return m
}
