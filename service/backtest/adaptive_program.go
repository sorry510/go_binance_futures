package backtest

import "github.com/expr-lang/expr/ast"

// Branch targets are instruction indexes or terminal boolean results.
// Keep the original left-to-right evaluation order even for mixed &&/||.
const (
	tickFalse = -1
	tickTrue  = -2
)

type tickBranch struct {
	limit      float64
	pass, fail int16
	test       uint16
	op         uint8
	roi        bool
}

// A numeric branch contains its operand and both continuations. A zero
// opcode delegates to the ordinary compiled expression at the same point.
var tickOps = map[string]uint8{"<": 1, "<=": 2, ">": 3, ">=": 4, "==": 5, "!=": 6}

func (i tickBranch) check(t *adaptiveTicks, tests []func() any) bool {
	if i.op == 0 {
		return tests[i.test]().(bool)
	}
	x, w := t.currentPrice, &t.price
	if i.roi {
		x, w = t.currentROI, &t.roi
	}
	t.observe(w, x, i.limit)
	switch i.op {
	case 1:
		return x < i.limit
	case 2:
		return x <= i.limit
	case 3:
		return x > i.limit
	case 4:
		return x >= i.limit
	case 5:
		return x == i.limit
	default:
		return x != i.limit
	}
}

func tickLogical(n *ast.BinaryNode) bool {
	switch n.Operator {
	case "&&", "and", "||", "or":
		return true
	}
	return false
}

// Link the right-hand continuation first. Compile the leaf tests in
// source order so bindings and dynamic index checks retain their scope.
// The existing window VM checks the assembled rule on its first use.
func (c *windowCompiler) tickProgram(root *ast.BinaryNode) windowExpr {
	var code []tickBranch
	var leaves []ast.Node
	var link func(ast.Node, int, int) int
	link = func(node ast.Node, pass, fail int) int {
		if n, ok := node.(*ast.BinaryNode); ok && tickLogical(n) {
			right := link(n.Right, pass, fail)
			if n.Operator == "&&" || n.Operator == "and" {
				return link(n.Left, right, fail)
			}
			return link(n.Left, pass, right)
		}
		leaves = append(leaves, node)
		code = append(code, tickBranch{pass: int16(pass), fail: int16(fail)})
		return len(code) - 1
	}
	start := link(root, tickTrue, tickFalse)
	if start > 32767 {
		return windowExpr{}
	}
	var tests []func() any
	t := c.ticks
	live := false
	for i := start; i >= 0; i-- {
		if n, ok := leaves[i].(*ast.BinaryNode); ok && tickOps[n.Operator] != 0 {
			left, right, op := n.Left, n.Right, n.Operator
			limit, literal := tickLimit(right)
			if !literal {
				switch left.(type) {
				case *ast.IntegerNode, *ast.FloatNode:
					left, right, op = right, left, reverseTickComparison[op]
					limit, literal = tickLimit(right)
				}
			}
			id, named := left.(*ast.IdentifierNode)
			roi := named && id.Value == "ROI"
			if literal && tickOps[op] != 0 && (roi || isMinutePrice(left)) {
				// Register field bounds and live reads just as for a scalar leaf.
				if x := c.compile(left); x.number == nil || !x.live {
					return windowExpr{}
				}
				code[i].op, code[i].roi, code[i].limit = tickOps[op], roi, limit
				live = true
				continue
			}
		}
		leaf := c.compile(leaves[i])
		if leaf.eval == nil {
			return windowExpr{}
		}
		live = live || leaf.live
		code[i].test = uint16(len(tests))
		tests = append(tests, c.memo(leaf).eval)
	}
	return windowExpr{live: live, eval: func() any {
		pc := int16(start)
		for pc >= 0 {
			inst := &code[pc]
			if inst.check(t, tests) {
				pc = inst.pass
			} else {
				pc = inst.fail
			}
		}
		return pc == tickTrue
	}}
}
