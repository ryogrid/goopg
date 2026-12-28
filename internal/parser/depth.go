package parser

import "reflect"

// Go ends the process when a goroutine has 1 GB of stack, and all that walks over a
// parse tree recurses. So the parser gives no deeper tree than PostgreSQL 18.3 works on
// with max_stack_depth = 2MB; its limit is between 2000 and 10900 levels, by the kind
// of node.
const maxTreeDepth = 11000

// MaxWalkDepth is above the depth, in reflect values, of any tree of the parser. A walk
// that stops earlier misses a part of the statement.
const MaxWalkDepth = 20 * maxTreeDepth

// stackLimit is YYMAXDEPTH, the symbols on the stack of the parser. The grammar here is
// right recursive in set operations, PostgreSQL's is not: they have room of their own.
func (l *lexerState) stackLimit() int {
	limit := 10000
	for i := range l.toks {
		if isSetOperation(&l.toks[i]) {
			limit += 8
		}
	}
	return limit
}

func isSetOperation(t *Token) bool {
	return t.Kind != TokenSymbol && (eqFold(t.Value, "union") || eqFold(t.Value, "intersect") || eqFold(t.Value, "except"))
}

const memoryExhausted = "memory exhausted"

// LongChain: a chain of more terms with AND or OR is a balanced tree, a shorter one is
// left-deep.
const LongChain = 500

// Statements whose trees cannot have more levels are not looked at.
const shallowTree = LongChain

// checkTreeDepth refuses a tree that is too deep. PostgreSQL makes one node of a chain
// of AND or OR, which can be of any length; here a long one becomes a balanced tree.
func checkTreeDepth(l *lexerState) {
	if len(l.toks) <= shallowTree || l.err != nil || treeDepthBound(l.toks) <= shallowTree {
		return
	}
	for i := range l.out {
		if !limitDepth(reflect.ValueOf(&l.out[i]).Elem(), 0) {
			l.err = &SyntaxError{Code: "54001", Message: "stack depth limit exceeded", Raw: true, Pos: -1}
			return
		}
	}
}

// treeDepthBound is not less than the depth of the tree of toks. What commas separate
// are siblings, except that a set operation or a join stands above all before it.
func treeDepthBound(toks []Token) int {
	type level struct{ always, now, inner, most int }
	var up []level
	var l level
	close := func() int { return max(l.most, l.always+l.now+l.inner) }
	for i := range toks {
		switch t := &toks[i]; {
		case t.Kind == TokenSymbol && (t.Value == "(" || t.Value == "["):
			up = append(up, l)
			l = level{}
		case t.Kind == TokenSymbol && (t.Value == ")" || t.Value == "]") && len(up) > 0:
			depth := close()
			l, up = up[len(up)-1], up[:len(up)-1]
			l.inner = max(l.inner, depth)
			l.now++
		case t.Kind == TokenSymbol && (t.Value == "," || t.Value == ";"):
			l.most = close()
			l.now, l.inner = 0, 0
		case isSetOperation(t) || t.Kind != TokenSymbol && eqFold(t.Value, "join"):
			l.always++
			l.most++
		default:
			l.now++
		}
	}
	depth := close()
	for i := len(up) - 1; i >= 0; i-- {
		l = up[i]
		l.inner = max(l.inner, depth)
		depth = close()
	}
	return depth
}

var setOpClauseType = reflect.TypeFor[*SetOpClause]()

// limitDepth reports whether the tree of v, which can be set, is not too deep.
func limitDepth(v reflect.Value, depth int) bool {
	if depth > maxTreeDepth {
		return false
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return true
		}
		if op, ok := v.Interface().(*BinaryOp); ok && (op.Op == OpAnd || op.Op == OpOr) && v.CanSet() {
			if operands := chainOperands(op); len(operands) > LongChain {
				for i := range operands {
					if !limitDepth(reflect.ValueOf(&operands[i]).Elem(), depth+1) {
						return false
					}
				}
				v.Set(reflect.ValueOf(BalancedChain(op.pos, op.Op, operands)))
				return true
			}
		}
		return limitDepth(v.Elem(), depth)
	case reflect.Pointer:
		if v.Type() != setOpClauseType { // a member of a set operation is one level
			depth++
		}
		return v.IsNil() || limitDepth(v.Elem(), depth)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && !limitDepth(v.Field(i), depth) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		if canHoldName(v.Type().Elem()) {
			for i := range v.Len() {
				if !limitDepth(v.Index(i), depth) {
					return false
				}
			}
		}
	}
	return true
}

// chainOperands are the operands of a AND b AND c, from left to right.
func chainOperands(op *BinaryOp) []Expr {
	var out []Expr
	rest := []Expr{op}
	for len(rest) > 0 {
		e := rest[len(rest)-1]
		rest = rest[:len(rest)-1]
		if b, ok := e.(*BinaryOp); ok && b.Op == op.Op {
			rest = append(rest, b.Right, b.Left)
		} else {
			out = append(out, e)
		}
	}
	return out
}

// BalancedChain joins the terms with op, which is AND or OR.
func BalancedChain(pos int, op OpCode, terms []Expr) Expr {
	if len(terms) == 1 {
		return terms[0]
	}
	half := len(terms) / 2
	return &BinaryOp{pos: pos, Op: op, Left: BalancedChain(pos, op, terms[:half]), Right: BalancedChain(pos, op, terms[half:])}
}
