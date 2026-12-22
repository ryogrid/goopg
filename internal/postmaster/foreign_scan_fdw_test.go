package postmaster

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/fdw"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// memFdw is a foreign-data wrapper over rows in memory. The server option push
// says whether it checks comparisons of an int4 column itself; it returns NULL
// for every column it was not asked for, so a column missing from Needed
// changes the result.
type memFdw struct {
	mu     sync.Mutex
	tables map[string][]executor.Row
	log    []string
	open   int
	// failAt makes the scan of a table fail at a row; failBegin at the start.
	failAt    map[string]int
	failBegin string
	marks     []string
	users     []uint32
	addr      string
	pushed    int // conjuncts the wrapper took
}

type memPlan struct {
	src string
	// conds[i] compares a column with FdwExprs[i].
	conds  []memCond
	sorted []int // column and direction, or nil
	desc   bool
	mark   optimizer.LockStrength
}

type memCond struct {
	col int
	op  parser.OpCode
}

var memMarks = map[optimizer.LockStrength]string{
	optimizer.LockStrengthForKeyShare: "KEY SHARE", optimizer.LockStrengthForShare: "SHARE",
	optimizer.LockStrengthForNoKeyUpdate: "NO KEY UPDATE", optimizer.LockStrengthForUpdate: "UPDATE",
}

func (f *memFdw) event(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, fmt.Sprintf(format, args...))
}

func (f *memFdw) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := strings.Join(f.log, " ")
	f.log = nil
	return s
}

func memOption(opts []string, name, def string) string {
	for _, o := range opts {
		if k, v, ok := strings.Cut(o, "="); ok && k == name {
			return v
		}
	}
	return def
}

// split separates the conjuncts the wrapper checks from the others.
func (f *memFdw) split(c *optimizer.FdwRelContext) (conds []memCond, vals, local []optimizer.Expr) {
	push := memOption(c.Scan.Server.Options, "push", "") == "true"
	for _, q := range c.Restrict {
		if cond, val, ok := memPushable(q); ok && push {
			conds, vals = append(conds, cond), append(vals, val)
		} else {
			local = append(local, q)
		}
	}
	return conds, vals, local
}

func memPushable(q optimizer.Expr) (memCond, optimizer.Expr, bool) {
	b, ok := q.(*optimizer.BinaryOp)
	if !ok {
		return memCond{}, nil, false
	}
	flip := map[parser.OpCode]parser.OpCode{parser.OpEq: parser.OpEq, parser.OpLt: parser.OpGt, parser.OpGt: parser.OpLt}
	op := b.Op
	if _, ok := flip[op]; !ok {
		return memCond{}, nil, false
	}
	l, r := b.Left, b.Right
	if _, ok := l.(*optimizer.ColumnRef); !ok {
		l, r, op = r, l, flip[op]
	}
	col, ok := l.(*optimizer.ColumnRef)
	if !ok || !strings.HasPrefix(col.Type.Name, "int") {
		return memCond{}, nil, false
	}
	switch r.(type) {
	case *optimizer.OuterColumnRef, *optimizer.ExecParamRef, *optimizer.ParamRef, *optimizer.IntegerConst:
		return memCond{col.Index, op}, r, true
	}
	return memCond{}, nil, false
}

func (f *memFdw) src(s *optimizer.ForeignScan) string {
	return memOption(s.Table.ForeignOptions, "src", s.Table.Name)
}

func (f *memFdw) GetForeignRelSize(c *optimizer.FdwRelContext) error {
	if c.Env.Session == nil || c.Env.InMemory() == nil || c.Scan.RTIndex == 0 {
		return fmt.Errorf("incomplete planning context")
	}
	if v, ok := c.Env.Session.FdwSetting("search_path"); !ok || v == "" {
		return fmt.Errorf("no settings while planning")
	}
	f.mu.Lock()
	f.users = append(f.users, c.Env.Session.FdwUserOID(c.Scan.PrivilegeCheckRole, c.Scan.PrivilegeCheckRoleSet))
	f.mu.Unlock()
	c.Tuples = 1000
	c.SetBaserelSizeEstimates()
	return nil
}

func (f *memFdw) GetForeignPaths(c *optimizer.FdwRelContext) error {
	c.AddPath(c.NewPath(c.Rel.Rows, 100, 200, nil, nil))
	if len(c.QueryPathkeys) == 1 {
		k := c.QueryPathkeys[0]
		if col, ok := k.Expr.(*optimizer.ColumnRef); ok && col.Index-c.Offset == 0 {
			c.AddPath(c.NewPath(c.Rel.Rows, 100, 200.5, c.QueryPathkeys, &memPlan{sorted: []int{0}, desc: !k.SortAsc}))
		}
	}
	return nil
}

func (f *memFdw) GetForeignPlan(c *optimizer.FdwRelContext, best *optimizer.Path) (*optimizer.ForeignPlan, error) {
	p := &memPlan{src: f.src(c.Scan), mark: c.Scan.RowMark}
	if sorted, ok := best.FdwPrivate.(*memPlan); ok {
		p.sorted, p.desc = sorted.sorted, sorted.desc
	}
	conds, vals, local := f.split(c)
	p.conds = conds
	f.pushed += len(conds)
	if p.mark != 0 {
		f.mu.Lock()
		f.marks = append(f.marks, c.Scan.Table.Name+":"+memMarks[p.mark])
		f.mu.Unlock()
	}
	return &optimizer.ForeignPlan{LocalQuals: local, FdwExprs: vals, FdwPrivate: p}, nil
}

type memScan struct {
	f      *memFdw
	ctx    *executor.Context
	scan   *optimizer.ForeignScan
	plan   *memPlan
	vals   []executor.Datum
	rows   []int
	pos    int
	failed bool
}

func (f *memFdw) BeginForeignScan(ctx *executor.Context, scan *optimizer.ForeignScan) (executor.ForeignScanState, error) {
	p := scan.FdwPrivate.(*memPlan)
	f.event("begin(%s)", p.src)
	if f.failBegin == p.src {
		return nil, &executor.ExecError{Code: "08001", Message: "could not connect"}
	}
	f.mu.Lock()
	f.open++
	f.mu.Unlock()
	return &memScan{f: f, ctx: ctx, scan: scan, plan: p, pos: -1}, nil
}

func (s *memScan) Next() (executor.Row, storage.ItemPointer, error) {
	var tid storage.ItemPointer
	if s.pos < 0 {
		vals, err := executor.EvalForeignExprs(s.ctx, s.scan)
		if err != nil {
			return nil, tid, err
		}
		s.vals, s.rows, s.pos = vals, nil, 0
		for i, row := range s.f.tables[s.plan.src] {
			if s.matches(row) {
				s.rows = append(s.rows, i)
			}
		}
		if s.plan.sorted != nil {
			t := s.f.tables[s.plan.src]
			sort.SliceStable(s.rows, func(i, j int) bool {
				a, b := t[s.rows[i]][0].Int, t[s.rows[j]][0].Int
				return a < b != s.plan.desc && a != b
			})
		}
	}
	if at, ok := s.f.failAt[s.plan.src]; ok && s.pos == at {
		s.failed = true
		return nil, tid, &executor.ExecError{Code: "HV000", Message: "connection lost"}
	}
	if s.pos == len(s.rows) {
		return nil, tid, executor.EOF
	}
	i := s.rows[s.pos]
	s.pos++
	row := append(executor.Row(nil), s.f.tables[s.plan.src][i]...)
	for c := range row {
		if !s.scan.Needed[c] {
			row[c] = executor.NullDatum
		}
	}
	tid = storage.ItemPointer{Block: 0, Offset: uint16(i + 1)}
	return row, tid, nil
}

func (s *memScan) matches(row executor.Row) bool {
	for i, c := range s.plan.conds {
		if row[c.col].IsNull() || s.vals[i].IsNull() {
			return false
		}
		a, b := row[c.col].Int, s.vals[i].Int
		if c.op == parser.OpEq && a != b || c.op == parser.OpLt && a >= b || c.op == parser.OpGt && a <= b {
			return false
		}
	}
	return true
}

func (s *memScan) ReScan() error {
	s.f.event("rescan(%s)", s.plan.src)
	s.pos = -1
	return nil
}

func (s *memScan) End() error {
	s.f.event("end(%s)", s.plan.src)
	s.f.mu.Lock()
	s.f.open--
	s.f.mu.Unlock()
	return nil
}

func (f *memFdw) ExplainForeignScan(scan *optimizer.ForeignScan, es *executor.ForeignExplain) error {
	p := scan.FdwPrivate.(*memPlan)
	var conds []string
	for _, c := range p.conds {
		conds = append(conds, scan.Table.Columns[c.col].Name)
	}
	es.Text("Memory Conds", strings.Join(conds, ","))
	if es.Verbose {
		es.Integer("Memory Rows", int64(len(f.tables[p.src])))
	}
	return nil
}

// memTables are the tables of the tests. For each one there are a foreign
// table in schema rem and a local one with the same rows in schema loc.
var memTables = map[string]string{
	"a":  "(1,10,'a1'),(2,20,'a2'),(3,30,NULL),(4,NULL,'a4'),(5,50,'a5')",
	"b":  "(2,20,'b2'),(3,31,'b3'),(3,32,'b3x'),(6,60,'b6')",
	"c":  "(3,300,'c3'),(5,500,'c5'),(7,NULL,'c7')",
	"p1": "(1,1,'p1a'),(5,2,'p1b')",
	"p2": "(11,1,'p2a'),(15,2,'p2b')",
}

const memColumns = "(id int, n int, t text)"

// startMemFdw starts a server with the test wrapper and its tables.
func startMemFdw(t *testing.T, push bool) (*memFdw, *sql.DB) {
	t.Helper()
	f := &memFdw{tables: map[string][]executor.Row{}, failAt: map[string]int{}}
	fdw.Register("memfdw", "mem_handler", f)
	t.Cleanup(func() { fdw.Unregister("memfdw", "mem_handler") })
	addr, _, stop := startCopyExecServer(t)
	f.addr = addr
	t.Cleanup(stop)
	db, err := sql.Open("postgres", "host="+addrHost(addr)+" port="+addrPort(addr)+" user=postgres dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		db.Close()
		if f.open != 0 {
			t.Errorf("%d foreign scans were not closed", f.open)
		}
	})
	memExec(t, db,
		"CREATE FUNCTION mem_handler() RETURNS fdw_handler AS 'memfdw' LANGUAGE c",
		"CREATE FOREIGN DATA WRAPPER memfdw HANDLER mem_handler",
		fmt.Sprintf("CREATE SERVER mem FOREIGN DATA WRAPPER memfdw OPTIONS (push '%v')", push),
		"CREATE SCHEMA loc", "CREATE SCHEMA rem")
	for name, rows := range memTables {
		memExec(t, db,
			"CREATE TABLE loc."+name+memColumns,
			"INSERT INTO loc."+name+" VALUES "+rows,
			"CREATE FOREIGN TABLE rem."+name+memColumns+" SERVER mem")
		res, err := db.Query("SELECT id, n, t FROM loc." + name)
		if err != nil {
			t.Fatal(err)
		}
		for res.Next() {
			var id, n sql.NullInt64
			var s sql.NullString
			if err := res.Scan(&id, &n, &s); err != nil {
				t.Fatal(err)
			}
			row := executor.Row{executor.NewIntDatum(id.Int64), executor.NullDatum, executor.NullDatum}
			if n.Valid {
				row[1] = executor.NewIntDatum(n.Int64)
			}
			if s.Valid {
				row[2] = executor.NewStringDatum(s.String)
			}
			f.tables[name] = append(f.tables[name], row)
		}
		res.Close()
	}
	return f, db
}

func memExec(t *testing.T, db *sql.DB, sqls ...string) {
	t.Helper()
	for _, s := range sqls {
		if _, err := db.ExecContext(context.Background(), s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// memQuery returns the rows of a query, each as text.
func memQuery(db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, q string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		line := make([]string, len(cols))
		for i, v := range vals {
			line[i] = v.String
			if !v.Valid {
				line[i] = "~"
			}
		}
		out = append(out, strings.Join(line, "|"))
	}
	return out, rows.Err()
}
