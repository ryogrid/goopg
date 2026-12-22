package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// foreignTree changes the foreign members of the target of an UPDATE or DELETE,
// while the operator of the statement changes the local ones. PostgreSQL has one
// loop over an append of all members. Here the rows of the foreign members are
// read first, then those of the local ones, and then the changes are made in the
// order of the members, so that no scan sees a change of the statement. Only a
// command that a server does alone is run at the time of the changes; it reads
// nothing else. A nil tree has no foreign members.
type foreignTree struct {
	plan     *optimizer.ModifyTree
	members  []optimizer.ModifyMember
	ops      []*foreignChangeOp // nil for local members
	next     int
	complete bool
	changed  int64
}

func newForeignTree(t *optimizer.ModifyTree, build func(optimizer.Node) (*foreignChangeOp, error)) (*foreignTree, error) {
	if t == nil {
		return nil, nil
	}
	tree := &foreignTree{plan: t, members: t.List, ops: make([]*foreignChangeOp, len(t.List))}
	for i, m := range t.List {
		if m.Node == nil {
			continue
		}
		var err error
		if tree.ops[i], err = build(m.Node); err != nil {
			return nil, err
		}
	}
	return tree, nil
}

func (t *foreignTree) open(ctx *Context) error {
	if t == nil {
		return nil
	}
	for i, op := range t.ops {
		if op == nil {
			continue
		}
		if t.plan.Excludes(ctx.Catalog, t.members[i].Table, func(p *optimizer.ParamRef) (string, bool) {
			d, err := evalExpr(p, nil, ctx)
			return d.Format(), err == nil && !d.IsNull()
		}) {
			t.ops[i] = nil
			continue
		}
		if err := op.Open(ctx); err != nil {
			return err
		}
	}
	return nil
}

// read gets the rows of the foreign members.
func (t *foreignTree) read() error {
	if t == nil {
		return nil
	}
	for _, op := range t.ops {
		if op != nil && op.direct == nil {
			if err := op.drain(); err != nil {
				return err
			}
		}
	}
	return nil
}

// locals puts the local tables of a statement into the order of the members, and
// leaves out the foreign ones. What is not a member comes last: the condition
// excludes its rows.
func (t *foreignTree) locals(tables []*catalog.Table) []*catalog.Table {
	if t == nil {
		return tables
	}
	var out []*catalog.Table
	member := map[uint32]bool{}
	for _, m := range t.members {
		member[m.Table.OID] = true
		if m.Node != nil {
			continue
		}
		for _, tbl := range tables {
			if tbl.OID == m.Table.OID {
				out = append(out, tbl)
				break
			}
		}
	}
	for _, tbl := range tables {
		if !member[tbl.OID] && tbl.ForeignServerName == "" {
			out = append(out, tbl)
		}
	}
	return out
}

// reach makes the changes of the foreign members before tbl, whose row is the
// next to be changed.
func (t *foreignTree) reach(tbl *catalog.Table, retRows *[]Row) error {
	if t == nil || t.next < len(t.ops) && t.ops[t.next] == nil && t.members[t.next].Table.OID == tbl.OID {
		return nil
	}
	for i := t.next; i < len(t.ops); i++ {
		if t.members[i].Table.OID == tbl.OID {
			return t.run(i, retRows)
		}
	}
	return nil
}

// finish makes all changes that are left.
func (t *foreignTree) finish(retRows *[]Row) (int64, error) {
	if t == nil {
		return 0, nil
	}
	err := t.run(len(t.ops), retRows)
	t.complete = err == nil
	return t.changed, err
}

func (t *foreignTree) run(end int, retRows *[]Row) error {
	for ; t.next < end; t.next++ {
		op := t.ops[t.next]
		if op == nil {
			continue
		}
		if err := op.change(); err != nil {
			return err
		}
		t.changed += op.processed
		*retRows = append(*retRows, op.retRows...)
		op.retRows = nil
	}
	return nil
}

// checkRoute refuses to move a row into a foreign table that the statement
// changes too (postgresBeginForeignInsert).
func (t *foreignTree) checkRoute(tbl *catalog.Table) error {
	if t == nil {
		return nil
	}
	for i, m := range t.members {
		if t.ops[i] != nil && m.Table.OID == tbl.OID {
			return &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot route tuples into foreign table to be updated \"%s\"", tbl.Name)}
		}
	}
	return nil
}

func (t *foreignTree) close() error {
	if t == nil {
		return nil
	}
	var first error
	for _, op := range t.ops {
		if op == nil || op.ctx == nil {
			continue
		}
		op.failed = op.failed || !t.complete
		if err := op.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
