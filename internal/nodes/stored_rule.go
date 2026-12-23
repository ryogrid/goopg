package nodes

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// RenumberRule is a stored rule action (pg_rewrite.ev_action) after column
// number gone has left relation relid and the columns behind it have moved up by
// one. used says that the query reads the column; the action is then of no use.
//
// It works on the text, since goopg cannot read every rule that PostgreSQL
// writes. PostgreSQL itself never has to do this: its dropped columns keep
// their number.
func RenumberRule(action string, relid uint32, gone int) (out string, used bool, err error) {
	t := &tokenizer{s: action}
	root, err := readText(t)
	if err != nil {
		return "", false, err
	}
	r := &ruleRenumberer{relid: strconv.FormatUint(uint64(relid), 10), gone: gone}
	r.walk(root)
	slices.SortStableFunc(r.edits, func(a, b textEdit) int {
		if a.from != b.from {
			return a.from - b.from
		}
		return b.to - a.to
	})
	var sb strings.Builder
	pos := 0
	for _, e := range r.edits {
		if e.from < pos {
			continue // inside of what is gone
		}
		sb.WriteString(action[pos:e.from])
		sb.WriteString(e.text)
		pos = e.to
	}
	sb.WriteString(action[pos:])
	return sb.String(), r.used, nil
}

// textNode is a value of the outfuncs.c text with its place in it: an atom, a
// list "(...)" or a node "{NAME :field value ...}".
type textNode struct {
	from, to int
	atom     string // of an atom, and the name of a node
	items    []*textNode
	fields   map[string]*textNode
}

func (n *textNode) isNode(name string) bool { return n != nil && n.fields != nil && n.atom == name }

func (n *textNode) field(name string) *textNode {
	if n == nil {
		return nil
	}
	return n.fields[name]
}

func (n *textNode) number(field string) int {
	v := n.field(field)
	if v == nil {
		return 0
	}
	i, err := strconv.Atoi(v.atom)
	if err != nil {
		return 0
	}
	return i
}

func readText(t *tokenizer) (*textNode, error) {
	tok, ok := t.next()
	if !ok {
		return nil, fmt.Errorf("stored rule ends too early")
	}
	n := &textNode{from: t.pos - len(tok)}
	switch tok {
	case "(":
		for {
			if next, ok := t.peek(); !ok {
				return nil, fmt.Errorf("stored rule ends in a list")
			} else if next == ")" {
				t.next()
				break
			}
			item, err := readText(t)
			if err != nil {
				return nil, err
			}
			n.items = append(n.items, item)
		}
	case "{":
		n.atom, _ = t.next()
		n.fields = map[string]*textNode{}
		field := ""
		for {
			next, ok := t.peek()
			if !ok {
				return nil, fmt.Errorf("stored rule ends in a node")
			}
			if next == "}" {
				t.next()
				break
			}
			if strings.HasPrefix(next, ":") {
				t.next()
				field = next[1:]
				continue
			}
			v, err := readText(t)
			if err != nil {
				return nil, err
			}
			// A field can have several tokens (a Datum); the first is enough.
			if n.fields[field] == nil {
				n.fields[field] = v
			}
		}
	case ")", "}":
		return nil, fmt.Errorf("stored rule has a stray %q", tok)
	default:
		n.atom = tok
	}
	n.to = t.pos
	return n, nil
}

type textEdit struct {
	from, to int
	text     string
}

type ruleRenumberer struct {
	relid string
	gone  int
	// levels has, for each query from the outermost in, the column that each
	// range table entry loses, in ascending order: a table loses one, a join of
	// it with itself two.
	levels [][][]int
	edits  []textEdit
	used   bool
}

// lost lists what entry varno of the query levelsup levels up loses.
func (r *ruleRenumberer) lost(varno, levelsup int) []int {
	l := len(r.levels) - 1 - levelsup
	if l < 0 || varno < 1 || varno > len(r.levels[l]) {
		return nil
	}
	return r.levels[l][varno-1]
}

func (r *ruleRenumberer) replace(n *textNode, text string) {
	r.edits = append(r.edits, textEdit{n.from, n.to, text})
}

// remove takes the items numbered gone out of list n; an empty list is a null
// pointer.
func (r *ruleRenumberer) remove(n *textNode, gone []int) {
	if n == nil {
		return
	}
	var kept []*textNode
	for i, item := range n.items {
		if slices.Contains(gone, i+1) {
			r.replace(item, "")
		} else {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 && len(n.items) > 0 {
		r.replace(n, "<>")
	}
	n.items = kept
}

// shift moves the column number in n up by as many as are gone in front of it.
func (r *ruleRenumberer) shift(n *textNode, gone []int) {
	if n == nil || len(gone) == 0 {
		return
	}
	i, err := strconv.Atoi(n.atom)
	if err != nil {
		return
	}
	by := 0
	for _, g := range gone {
		if g < i {
			by++
		}
	}
	if by > 0 {
		r.replace(n, strconv.Itoa(i-by))
	}
}

func (r *ruleRenumberer) walk(n *textNode) {
	switch {
	case n == nil:
	case n.isNode("QUERY"):
		r.query(n)
	case n.isNode("VAR"):
		up := n.number("varlevelsup")
		gone := r.lost(n.number("varno"), up)
		if slices.Contains(gone, n.number("varattno")) {
			r.used = true
		}
		r.shift(n.field("varattno"), gone)
		r.shift(n.field("varattnosyn"), r.lost(n.number("varnosyn"), up))
	case n.isNode("TARGETENTRY"):
		if o := n.field("resorigtbl"); o != nil && o.atom == r.relid {
			r.shift(n.field("resorigcol"), []int{r.gone})
		}
		r.children(n)
	case n.isNode("RTEPERMISSIONINFO"):
		if o := n.field("relid"); o != nil && o.atom == r.relid {
			for _, f := range []string{"selectedCols", "insertedCols", "updatedCols"} {
				// The members are column numbers less FirstLowInvalidHeapAttributeNumber.
				r.members(n.field(f), []int{r.gone + 7})
			}
		}
	default:
		r.children(n)
	}
}

func (r *ruleRenumberer) children(n *textNode) {
	for _, c := range n.items {
		r.walk(c)
	}
	for _, c := range n.fields {
		r.walk(c)
	}
}

// members takes gone out of "(b 1 2 3)", where the numbers behind it move, or
// out of "(i 1 2 3)", where they do too.
func (r *ruleRenumberer) members(n *textNode, gone []int) {
	if n == nil || len(gone) == 0 {
		return
	}
	for _, m := range n.items {
		if i, err := strconv.Atoi(m.atom); err == nil && slices.Contains(gone, i) {
			r.replace(m, "")
			continue
		}
		r.shift(m, gone)
	}
}

func (r *ruleRenumberer) query(q *textNode) {
	var rtable []*textNode
	if l := q.field("rtable"); l != nil {
		rtable = l.items
	}
	lost := make([][]int, len(rtable))
	r.levels = append(r.levels, lost)
	defer func() { r.levels = r.levels[:len(r.levels)-1] }()
	inputs := map[int][2]int{}
	joinInputs(q.field("jointree"), inputs)
	for i, rte := range rtable {
		// rtekind 0 is a relation, 2 a join; the entries a join reads are in
		// front of it.
		switch kind := rte.number("rtekind"); {
		case kind == 0 && rte.field("relid") != nil && rte.field("relid").atom == r.relid:
			lost[i] = []int{r.gone}
		case kind == 2:
			lost[i] = r.join(rte, inputs[i+1])
		}
		for _, f := range []string{"alias", "eref"} {
			// An alias can name fewer columns than there are.
			r.remove(rte.field(f).field("colnames"), lost[i])
		}
	}
	r.children(q)
}

// join takes what a join's inputs lose out of its own columns, and returns the
// places there.
func (r *ruleRenumberer) join(rte *textNode, inputs [2]int) []int {
	vars := rte.field("joinaliasvars")
	if vars == nil {
		return nil
	}
	var gone []int
	merged := rte.number("joinmergedcols")
	for i, v := range vars.items {
		if i >= merged && v.isNode("VAR") && v.number("varlevelsup") == 0 &&
			slices.Contains(r.lost(v.number("varno"), 0), v.number("varattno")) {
			gone = append(gone, i+1)
		}
	}
	r.remove(vars, gone)
	r.members(rte.field("joinleftcols"), r.lost(inputs[0], 0))
	r.members(rte.field("joinrightcols"), r.lost(inputs[1], 0))
	return gone
}

// joinInputs collects the range table entries of each join's two sides.
func joinInputs(n *textNode, out map[int][2]int) {
	if n == nil {
		return
	}
	if n.isNode("JOINEXPR") {
		out[n.number("rtindex")] = [2]int{n.field("larg").number("rtindex"), n.field("rarg").number("rtindex")}
	}
	if n.isNode("QUERY") {
		return
	}
	for _, c := range n.items {
		joinInputs(c, out)
	}
	for _, c := range n.fields {
		joinInputs(c, out)
	}
}
