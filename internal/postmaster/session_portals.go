package postmaster

import (
	"fmt"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// sessionPortals gives PL/pgSQL the cursors of a connection.
type sessionPortals struct{ c *connTxState }

// newName is what CreateNewPortal calls a portal.
func (p sessionPortals) newName() string {
	for {
		p.c.unnamedPortals++
		name := fmt.Sprintf("<unnamed portal %d>", p.c.unnamedPortals)
		if !p.Exists(name) {
			return name
		}
	}
}

func (p sessionPortals) Open(ctx *executor.Context, name string, plan optimizer.Node, stmt parser.Stmt, sql string, options parser.CursorOptions) (string, error) {
	if name == "" {
		name = p.newName()
	}
	sess, _ := ctx.Session.(*executor.BasicSession)
	cur := p.c.cursorCreate(name, sql, options, sess)
	cur.whole = executor.ChangesRows(stmt)
	if err := startPortal(ctx, cur, plan, stmt, p.c.SessCtx); err != nil {
		_ = p.c.cursorClose(name)
		return "", err
	}
	return name, nil
}

func (p sessionPortals) Exists(name string) bool {
	_, ok := p.c.cursorLookup(name)
	return ok
}

func (p sessionPortals) Fetch(ctx *executor.Context, f *parser.FetchStmt) ([]executor.Row, int, optimizer.Schema, error) {
	cur, ok := p.c.cursorLookup(f.CursorName)
	if !ok {
		return nil, 0, nil, undefinedCursor(f.CursorName)
	}
	fetched, n, err := cur.fetch(ctx.Ctx, ctx, f)
	if err != nil || f.Move {
		return nil, n, cur.Schema, err
	}
	rows, err := fetched.all()
	return rows, n, cur.Schema, err
}

func (p sessionPortals) Close(name string) error {
	_, err := closeCursor(p.c, name)
	return err
}

func (p sessionPortals) Pin(name string) (unpin func()) {
	cur, ok := p.c.cursorLookup(name)
	if !ok {
		return func() {}
	}
	cur.pinned = true
	return func() { cur.pinned = false }
}

func (p sessionPortals) Next(ctx *executor.Context, name string, n int) ([]executor.Row, optimizer.Schema, error) {
	cur, ok := p.c.cursorLookup(name)
	if !ok {
		return nil, nil, undefinedCursor(name)
	}
	if cur.again == nil { // not all rows of a loop are to stay in memory
		cur.options = cur.options&^parser.CursorScroll | parser.CursorNoScroll
	}
	fetched, err := cur.run(ctx.Ctx, ctx, true, int64(n), false)
	if err != nil {
		return nil, nil, err
	}
	rows, err := fetched.all()
	return rows, cur.Schema, err
}

func (p sessionPortals) HoldPinned(ctx *executor.Context) error {
	for _, cur := range p.c.openCursors() {
		if !cur.pinned || cur.held {
			continue
		}
		if cur.whole {
			return &executor.ExecError{Code: "2D000", Message: "cannot perform transaction commands inside a cursor loop that is not read-only"}
		}
		if err := cur.hold(ctx); err != nil {
			return err
		}
	}
	return nil
}

// hold is HoldPortal: the cursor reads the rest of its rows.
func (cur *cursorEntry) hold(stmt *executor.Context) error {
	if cur.Rows.First() > 0 && cur.options&parser.CursorNoScroll == 0 {
		if err := cur.recall(stmt.Ctx, cur.Pos); err != nil {
			return err
		}
	}
	if err := fillCursor(stmt.Ctx, stmt, cur, -1, false); err != nil {
		return err
	}
	cur.held = true
	return nil
}

func (c *connTxState) openCursors() (out []*cursorEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cur := range c.Cursors {
		out = append(out, cur)
	}
	return out
}

// pinnedCursors is the error of CLOSE ALL when a loop reads a cursor.
func (c *connTxState) pinnedCursors() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, cur := range c.Cursors {
		if err := pinnedCursor(name, cur); err != nil {
			return err
		}
	}
	return nil
}

// pinnedCursor is the error of PortalDrop for a cursor that a loop reads.
func pinnedCursor(name string, cur *cursorEntry) error {
	if !cur.pinned {
		return nil
	}
	return &executor.ExecError{Code: "24000", Message: fmt.Sprintf("cannot drop pinned portal \"%s\"", name)}
}
