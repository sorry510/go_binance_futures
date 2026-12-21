package backtest

import (
	"encoding/binary"
	"hash/maphash"
	"math"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/expr-lang/expr/ast"
)

// Persist the full source-order binding tree for every enabled rule,
// including both sides of a short circuit. Runtime closures, prices and
// position bindings are always rebuilt against the current dataset.
type bindingPlan struct {
	nodes     map[string]ast.Node
	direct    map[string]bool
	completed map[string]bool
	mfiRows   map[string]int
}

// Share immutable syntax and static type checks only. Dataset-specific
// field bindings and dynamic checks stay in compileRuleWindow.
type compiledExpression struct {
	code, image     string
	node            ast.Node
	opening, direct bool
}

var expressions [128]atomic.Pointer[compiledExpression]

func expressionSlot(r Rule) *atomic.Pointer[compiledExpression] {
	return &expressions[maphash.String(entrySeed, r.Code)%uint64(len(expressions))]
}

func (e *compiledExpression) matches(r Rule) bool {
	return e != nil && e.code == r.Code && e.opening == entryRule(r)
}

// Parse independent expressions in bounded lanes. Install them in source
// order and leave all failures to the normal rule evaluation path.
func prepareBindings(rules []Rule, bytes int) *bindingPlan {
	type result struct {
		node   ast.Node
		direct bool
	}
	parsed := make([]result, len(rules))
	lanes := 1
	if bytes >= 3072 {
		lanes = min(runtime.GOMAXPROCS(0), len(rules), 4)
	}
	if lanes == 0 {
		return nil
	}
	run := func(first int) {
		for i := first; i < len(rules); i += lanes {
			r := rules[i]
			if !r.Enable {
				continue
			}
			slot := expressionSlot(r)
			if hit := slot.Load(); hit.matches(r) {
				parsed[i] = result{hit.node, hit.direct}
				continue
			}
			tree, err := parseReplayRule(r.Code)
			if err != nil {
				continue
			}
			parsed[i] = result{tree.Node, entryRule(r) && make(directScope).kind(tree.Node) == booleanKind}
			if len(r.Code) <= 16<<10 {
				slot.Store(&compiledExpression{code: r.Code, node: tree.Node, opening: entryRule(r), direct: parsed[i].direct})
			}
		}
	}
	var wg sync.WaitGroup
	for i := 1; i < lanes; i++ {
		wg.Go(func() { run(i) })
	}
	run(0)
	wg.Wait()
	p := &bindingPlan{nodes: make(map[string]ast.Node, len(rules)), direct: make(map[string]bool, len(rules))}
	for i, r := range rules {
		if !r.Enable {
			continue
		}
		if parsed[i].node == nil {
			return nil
		}
		p.nodes[r.Code] = parsed[i].node
		if parsed[i].direct {
			p.direct[r.Code] = true
		}
	}
	return p
}

func (plan *bindingPlan) encode(rules []Rule) []byte {
	if plan == nil {
		return nil
	}
	completed := plan.completed
	b := make([]byte, 0, 4096)
	put := func(x int) { b = binary.AppendVarint(b, int64(x)) }
	str := func(s string) { put(len(s)); b = append(b, s...) }
	flag := func(x bool) {
		if x {
			put(1)
		} else {
			put(0)
		}
	}
	put(len(completed))
	for name, v := range completed {
		str(name)
		flag(v)
	}
	var write func(ast.Node)
	ok := true
	write = func(n ast.Node) {
		if !ok {
			return
		}
		switch x := n.(type) {
		case nil:
			put(0)
		case *ast.IdentifierNode:
			put(1)
			str(x.Value)
		case *ast.IntegerNode:
			put(2)
			put(x.Value)
		case *ast.FloatNode:
			put(3)
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(x.Value))
		case *ast.StringNode:
			put(4)
			str(x.Value)
		case *ast.BoolNode:
			put(5)
			flag(x.Value)
		case *ast.BinaryNode:
			put(6)
			str(x.Operator)
			write(x.Left)
			write(x.Right)
		case *ast.UnaryNode:
			put(7)
			str(x.Operator)
			write(x.Node)
		case *ast.MemberNode:
			put(8)
			flag(x.Optional)
			flag(x.Method)
			write(x.Node)
			write(x.Property)
		case *ast.SliceNode:
			put(9)
			write(x.Node)
			write(x.From)
			write(x.To)
		case *ast.VariableDeclaratorNode:
			put(10)
			str(x.Name)
			write(x.Value)
			write(x.Expr)
		case *ast.BuiltinNode:
			if x.Threshold != nil || x.Map != nil {
				ok = false
				return
			}
			put(11)
			str(x.Name)
			flag(x.Throws)
			put(len(x.Arguments))
			for _, a := range x.Arguments {
				write(a)
			}
		case *ast.PredicateNode:
			put(12)
			write(x.Node)
		case *ast.PointerNode:
			put(13)
			str(x.Name)
		case *ast.ArrayNode:
			put(14)
			put(len(x.Nodes))
			for _, a := range x.Nodes {
				write(a)
			}
		case *ast.ConditionalNode:
			put(15)
			flag(x.Ternary)
			write(x.Cond)
			write(x.Exp1)
			write(x.Exp2)
		default:
			ok = false
		}
	}
	for _, r := range rules {
		if !r.Enable {
			continue
		}
		flag(plan.direct[r.Code])
		at := len(b)
		b = binary.LittleEndian.AppendUint32(b, 0)
		write(plan.nodes[r.Code])
		binary.LittleEndian.PutUint32(b[at:], uint32(len(b)-at-4))
		if !ok || len(b) > 128<<10 {
			return nil
		}
	}
	return b
}

// This decoder is used only after the disk layer authenticates the
// complete record. Unknown instructions and partial records are misses.
func decodeBindings(data []byte, rules []Rule) (plan *bindingPlan) {
	if len(data) == 0 {
		return nil
	}
	defer func() {
		if recover() != nil {
			plan = nil
		}
	}()
	get := func() int {
		v, n := binary.Varint(data)
		if n <= 0 {
			panic("invalid plan")
		}
		data = data[n:]
		return int(v)
	}
	size := func() int {
		v := get()
		if v < 0 || v > len(data) {
			panic("invalid length")
		}
		return v
	}
	// One immutable backing string for all decoded tokens.
	text := string(data)
	str := func() string {
		n := size()
		start := len(text) - len(data)
		data = data[n:]
		return text[start : start+n]
	}
	flag := func() bool { return get() != 0 }
	plan = &bindingPlan{direct: make(map[string]bool, len(rules)), nodes: make(map[string]ast.Node, len(rules)), completed: make(map[string]bool)}
	for range size() {
		name := str()
		plan.completed[name] = flag()
	}
	var read func() ast.Node
	list := func() []ast.Node {
		a := make([]ast.Node, size())
		for i := range a {
			a[i] = read()
		}
		return a
	}
	read = func() ast.Node {
		switch get() {
		case 0:
			return nil
		case 1:
			return &ast.IdentifierNode{Value: str()}
		case 2:
			return &ast.IntegerNode{Value: get()}
		case 3:
			v := math.Float64frombits(binary.LittleEndian.Uint64(data))
			data = data[8:]
			return &ast.FloatNode{Value: v}
		case 4:
			return &ast.StringNode{Value: str()}
		case 5:
			return &ast.BoolNode{Value: flag()}
		case 6:
			return &ast.BinaryNode{Operator: str(), Left: read(), Right: read()}
		case 7:
			return &ast.UnaryNode{Operator: str(), Node: read()}
		case 8:
			return &ast.MemberNode{Optional: flag(), Method: flag(), Node: read(), Property: read()}
		case 9:
			return &ast.SliceNode{Node: read(), From: read(), To: read()}
		case 10:
			return &ast.VariableDeclaratorNode{Name: str(), Value: read(), Expr: read()}
		case 11:
			return &ast.BuiltinNode{Name: str(), Throws: flag(), Arguments: list()}
		case 12:
			return &ast.PredicateNode{Node: read()}
		case 13:
			return &ast.PointerNode{Name: str()}
		case 14:
			return &ast.ArrayNode{Nodes: list()}
		case 15:
			return &ast.ConditionalNode{Ternary: flag(), Cond: read(), Exp1: read(), Exp2: read()}
		default:
			panic("unknown instruction")
		}
	}
	for _, r := range rules {
		if r.Enable {
			direct := flag()
			plan.direct[r.Code] = direct
			n := int(binary.LittleEndian.Uint32(data))
			data = data[4:]
			if n <= 0 || n > len(data) {
				return nil
			}
			start := len(text) - len(data)
			image := text[start : start+n]
			slot := expressionSlot(r)
			if hit := slot.Load(); hit.matches(r) && hit.image == image && hit.direct == direct {
				plan.nodes[r.Code] = hit.node
				data = data[n:]
				continue
			}
			left := len(data) - n
			node := read()
			if node == nil || len(data) != left {
				return nil
			}
			plan.nodes[r.Code] = node
			if len(r.Code) <= 16<<10 && len(text) <= 128<<10 {
				slot.Store(&compiledExpression{code: r.Code, image: image, node: node, opening: entryRule(r), direct: direct})
			}
		}
	}
	if len(data) != 0 {
		return nil
	}
	return plan
}
