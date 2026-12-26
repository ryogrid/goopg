// Package plpgsql parses PL/pgSQL routine bodies stored verbatim in
// the catalog into structured AST nodes the future interpreter can
// walk. M0015 Stage A step 4: parser + AST only — interpreter and
// SPI bridge land in step 5.
//
// The parser reuses goopg's main SQL lexer (parser.Lex) for
// tokenisation; PL/pgSQL keywords (BEGIN / END / RETURN / etc.) are
// declared in `internal/parser/token.go`. Inline SQL expressions
// (e.g. the value in `RETURN expr`) parse via the public
// `parser.ParseExpr` so type-checking / planning / execution can
// reuse the same AST machinery as top-level SELECT targets.
//
// See docs/design/0015-0004-plpgsql-body-parser-and-ast.md.
package plpgsql

import (
	"github.com/goopg/goopg/internal/parser"
)

// Stmt is a PL/pgSQL routine-body statement node. Implementations
// must be value-comparable enough that future interpreter tests
// can equality-check expected shapes; the embedded `pos` keeps
// error messages pointed at the source.
type Stmt interface {
	// Pos returns the 0-based byte offset within the routine body
	// where this statement begins.
	Pos() int
	plpgsqlStmtNode()
}

// Block is the upstream PL/pgSQL block:
//
//	[ DECLARE <declarations> ]
//	BEGIN
//	    <statements>
//	END [ ';' ]
//
// Stage A 4a accepted the BEGIN/END skeleton with RETURN as the only
// statement; 4b adds the optional DECLARE prefix and assignment so
// trivial functions with locals (`x := 1; RETURN x;`) parse.
type Block struct {
	pos          int
	Label        string
	Declarations []*Declaration
	Statements   []Stmt
	// VariableConflict is what #variable_conflict says, on the outermost block.
	VariableConflict string
	// Declared are the declarations of the whole body, for its outermost block.
	Declared []*Declaration
	// Sources tell where the expressions of the whole body stand, for its outermost block.
	Sources map[parser.Expr]Source
	// Numbered tells whether the whole body has a parameter as $n, for its outermost block.
	Numbered bool
	// Returns are the RETURN statements of the whole body, for its outermost block.
	Returns []Return
	// Queries are the SQL statements of the whole body, for its outermost block.
	Queries []Query
}

// Query is an SQL statement whose text begins at Pos.
type Query struct {
	Text   string
	Pos    int
	Select bool // of PERFORM: SELECT stands for that word
}

// Return is a RETURN, to check against the result type of the routine.
type Return struct {
	Kind string // "", "NEXT" or "QUERY"
	Pos  int
	// ValuePos is what follows RETURN: the value, or the semicolon if there is none.
	ValuePos int
	HasValue bool
}

// Source is the query of an expression as PostgreSQL makes it, which is a whole
// assignment for the value of one. Offset is to add to the positions in the expression.
type Source struct {
	Text   string
	Offset int
	Assign bool
	Query  bool // it is no expression, as in `x := a FROM t`
}

func (b *Block) Pos() int         { return b.pos }
func (b *Block) plpgsqlStmtNode() {}

// Declaration is one entry in a `DECLARE` section:
//
//	varname [CONSTANT] type [NOT NULL] [DEFAULT expr | := expr] ';'
//
// The parser refuses the assignments to a CONSTANT, as PostgreSQL's compiler does.
type Declaration struct {
	pos      int
	typePos  int
	Name     string
	Type     parser.ColumnType
	// TypeOf is what stands before %TYPE, unless that is a variable declared in the body, or
	// before %ROWTYPE, for which IsRow is set. Type then only tells whether it is an array.
	TypeOf   []string
	IsRow    bool
	// AliasFor is the variable for which this is another name; there is no type then.
	AliasFor []string
	// Cursor is set for a bound cursor.
	Cursor *CursorDecl
	alias    *Declaration
	outer    bool // it stands for a name of Outer
	Default  parser.Expr // nil when no DEFAULT / := initializer
	Constant bool
	NotNull  bool
	// Collate is the name after COLLATE.
	Collate    parser.ObjectName
	CollatePos int
}

func (d *Declaration) Pos() int { return d.pos }

// TypePos is the position of the type in the body.
func (d *Declaration) TypePos() int { return d.typePos }

// AssignStmt is `target := value;`. Stage A 4b accepts simple
// variable targets only; future slices extend this for record-
// field and array-element assignment.
type AssignStmt struct {
	pos    int
	Target string
	Value  parser.Expr
}

func (a *AssignStmt) Pos() int         { return a.pos }
func (a *AssignStmt) plpgsqlStmtNode() {}

// PartAssignStmt is `target[1:2].field := value;`, an assignment to a part of the
// variable Target that a name with one dot does not say.
type PartAssignStmt struct {
	pos    int
	Target string
	Path   []parser.Indirection
	Value  parser.Expr
}

func (a *PartAssignStmt) Pos() int         { return a.pos }
func (a *PartAssignStmt) plpgsqlStmtNode() {}

// IfStmt is `IF condition THEN statements [ ELSIF condition THEN
// statements ]* [ ELSE statements ] END IF;`.
type IfStmt struct {
	pos     int
	Cond    parser.Expr
	Then    []Stmt
	Elsifs  []*Elsif
	Else    []Stmt
}

func (i *IfStmt) Pos() int         { return i.pos }
func (i *IfStmt) plpgsqlStmtNode() {}

type Elsif struct {
	pos  int
	Cond parser.Expr
	Then []Stmt
}

// CaseStmt is `CASE [test] WHEN expression [, ...] THEN statements ... [ ELSE statements ]
// END CASE;`. With a test expression the conditions compare its value, which is in the
// variable Var.
type CaseStmt struct {
	pos     int
	Test    parser.Expr
	Var     string
	Whens   []CaseWhen
	Else    []Stmt
	HasElse bool
}

type CaseWhen struct {
	Cond parser.Expr
	Then []Stmt
}

func (c *CaseStmt) Pos() int         { return c.pos }
func (c *CaseStmt) plpgsqlStmtNode() {}

// AssertStmt is `ASSERT condition [, message];`.
type AssertStmt struct {
	pos     int
	Cond    parser.Expr
	Message parser.Expr
}

func (a *AssertStmt) Pos() int         { return a.pos }
func (a *AssertStmt) plpgsqlStmtNode() {}

// LoopStmt is `LOOP statements END LOOP;`. Stage A 4d adds the
// bare loop; WHILE and FOR variants arrive in the same slice.
type LoopStmt struct {
	pos  int
	Label string
	Body []Stmt
}

func (l *LoopStmt) Pos() int         { return l.pos }
func (l *LoopStmt) plpgsqlStmtNode() {}

// WhileStmt is `WHILE condition LOOP statements END LOOP;`.
type WhileStmt struct {
	pos  int
	Label string
	Cond parser.Expr
	Body []Stmt
}

func (w *WhileStmt) Pos() int         { return w.pos }
func (w *WhileStmt) plpgsqlStmtNode() {}

// ForStmt is `FOR var IN [REVERSE] lower..upper [BY step] LOOP
// statements END LOOP;`. Stage A 4d only supports integer-range
// FOR loops.
type ForStmt struct {
	pos     int
	Label   string
	Var     string
	Reverse bool
	Lower   parser.Expr
	Upper   parser.Expr
	Step    parser.Expr // nil if missing
	Body    []Stmt
}

func (f *ForStmt) Pos() int         { return f.pos }
func (f *ForStmt) plpgsqlStmtNode() {}

// ForSelectStmt is `FOR target IN query LOOP stmts END LOOP;` or
// `FOR target IN EXECUTE expr [USING expr, ...] LOOP ...`.
type ForSelectStmt struct {
	pos     int
	Label   string
	Targets []string     // a record or a list of scalar variables
	SQL     string       // the query, if Execute is nil
	Execute *ExecuteStmt // its query and USING
	Body    []Stmt
}

func (f *ForSelectStmt) Pos() int         { return f.pos }
func (f *ForSelectStmt) plpgsqlStmtNode() {}

// ExitStmt is `EXIT [ label ] [ WHEN condition ];`.
type ExitStmt struct {
	pos  int
	Label string
	Cond parser.Expr // optional
}

func (e *ExitStmt) Pos() int         { return e.pos }
func (e *ExitStmt) plpgsqlStmtNode() {}

// ContinueStmt is `CONTINUE [ label ] [ WHEN condition ];`.
type ContinueStmt struct {
	pos  int
	Label string
	Cond parser.Expr // optional
}

func (c *ContinueStmt) Pos() int         { return c.pos }
func (c *ContinueStmt) plpgsqlStmtNode() {}

// PerformStmt is `PERFORM query;` — PostgreSQL runs the rest of the
// statement as `SELECT <query>`, discards the result rows, and sets FOUND
// from whether any row was produced.
//
// Expr is set (the scalar fast path) when the text after PERFORM parses as a
// plain expression, e.g. `PERFORM foo()`. Query always holds the raw source
// after PERFORM so a full query form (`PERFORM TRUE FROM t WHERE …`) can be
// executed as SQL. M0118-0009 (design 0118-0097).
type PerformStmt struct {
	pos   int
	Expr  parser.Expr
	Query string
}

func (p *PerformStmt) Pos() int         { return p.pos }
func (p *PerformStmt) plpgsqlStmtNode() {}

// NullStmt is the PL/pgSQL `NULL;` no-op statement — a placeholder that does
// nothing (e.g. an empty EXCEPTION handler body `WHEN ... THEN NULL;`).
// M0118-0009 (subxid-overflow gen_subxids).
type NullStmt struct {
	pos int
}

func (n *NullStmt) Pos() int         { return n.pos }
func (n *NullStmt) plpgsqlStmtNode() {}

// GetDiagStmt is `GET [CURRENT | STACKED] DIAGNOSTICS target = item [, …]`
// (pl_gram.y stmt_getdiag). Item is the upper-case item name, e.g.
// ROW_COUNT or MESSAGE_TEXT. M0146-0081.
type GetDiagStmt struct {
	pos     int
	Stacked bool
	Items   []GetDiagItem
}

// GetDiagItem is one `target = item` pair of a GET DIAGNOSTICS statement.
type GetDiagItem struct {
	Target string
	Item   string
}

func (g *GetDiagStmt) Pos() int         { return g.pos }
func (g *GetDiagStmt) plpgsqlStmtNode() {}

// TxControlStmt is a PL/pgSQL transaction-control statement: `COMMIT;` or
// `ROLLBACK;`. Permitted only in a non-atomic execution context (a top-level
// DO block or a procedure invoked outside an explicit transaction block); in
// an atomic context it raises SQLSTATE 2D000 (invalid transaction
// termination). After a COMMIT/ROLLBACK the surrounding routine continues in a
// fresh transaction. M0118-0008 (plpgsql-toast).
type TxControlStmt struct {
	pos      int
	Rollback bool // false = COMMIT, true = ROLLBACK
	Chain    bool
}

func (t *TxControlStmt) Pos() int         { return t.pos }
func (t *TxControlStmt) plpgsqlStmtNode() {}

// ReturnStmt is `RETURN expr;`. Stage A only emits scalar return
// values; SETOF / TABLE / RETURN NEXT / RETURN QUERY arrive in
// Stage B.
type ReturnStmt struct {
	pos  int
	Expr parser.Expr
}

func (r *ReturnStmt) Pos() int          { return r.pos }
func (r *ReturnStmt) plpgsqlStmtNode() {}

// ReturnNextStmt is `RETURN NEXT expr;` — emits one row from a SETOF
// PL/pgSQL function and continues execution. M0097-0073.
type ReturnNextStmt struct {
	pos  int
	Expr parser.Expr
}

// ReturnQueryStmt implements RETURN QUERY <select>; — executes a query and
// returns all rows as the function's output. Used in SETOF-returning functions. M0097-0024.
type ReturnQueryStmt struct {
	pos        int
	QuerySrc   string // raw SQL text of the SELECT
	// Dynamic is RETURN QUERY EXECUTE; QuerySrc is empty then.
	Dynamic *ExecuteStmt
}

func (s *ReturnQueryStmt) Pos() int           { return s.pos }
func (s *ReturnQueryStmt) plpgsqlStmtNode()   {}

func (r *ReturnNextStmt) Pos() int          { return r.pos }
func (r *ReturnNextStmt) plpgsqlStmtNode() {}

// SQLStmt is an embedded SQL DML/query statement in a PL/pgSQL body.
// The raw SQL text is stored verbatim; at execution time the executor
// substitutes OLD.* / NEW.* references with the trigger context rows,
// then plans and executes via the normal SQL path. M0096-0012.
type SQLStmt struct {
	pos  int
	SQL  string // raw SQL text (untransformed)
}

func (s *SQLStmt) Pos() int          { return s.pos }
func (s *SQLStmt) plpgsqlStmtNode() {}

// SelectIntoStmt is `SELECT ... INTO [STRICT] target[, target...] FROM ...`
// inside a PL/pgSQL body. Unlike SQL's SELECT-INTO (which is CREATE TABLE AS),
// PL/pgSQL reinterprets the INTO clause as variable assignment: the query is
// the SELECT with the INTO clause removed, and the first result row's columns
// are bound positionally to the named target variable(s). A single record /
// composite target receives all result columns; scalar targets receive one
// column each. M0118-0008 (plpgsql-toast).
type SelectIntoStmt struct {
	pos     int
	SQL     string   // the SELECT query with the INTO clause stripped
	Targets []string // target variable name(s), lower-cased preserved as written
	Strict  bool     // STRICT modifier (exactly one row required)
	// DML marks INSERT/UPDATE/DELETE/MERGE … RETURNING … INTO. PG treats
	// it as implicitly strict about extra rows: more than one row is an
	// error even without STRICT, while zero rows still bind NULL
	// (pl_exec.c exec_stmt_execsql, mod_stmt). M0146-0080.
	DML bool
}

func (s *SelectIntoStmt) Pos() int          { return s.pos }
func (s *SelectIntoStmt) plpgsqlStmtNode() {}

// SQLStateConditionPrefix marks an ExceptionHandler condition written as
// `SQLSTATE 'xxxxx'`; the five-character code follows the prefix. Any other
// condition is a condition name (plerrcodes.h) or OTHERS.
const SQLStateConditionPrefix = "sqlstate:"

// ExceptionHandler is one WHEN clause in an EXCEPTION block.
// Conditions are condition names, OTHERS, or SQLStateConditionPrefix+code.
// M0097-0012.
type ExceptionHandler struct {
	Conditions []string
	Body       []Stmt
}

// ExceptionBlock wraps a BEGIN...EXCEPTION...END section.
// TryBody is the protected statement list. M0097-0012.
type ExceptionBlock struct {
	pos      int
	TryBody  []Stmt
	Handlers []*ExceptionHandler
}

func (e *ExceptionBlock) Pos() int         { return e.pos }
func (e *ExceptionBlock) plpgsqlStmtNode() {}

// ExecuteStmt is `EXECUTE expr [INTO [STRICT] var, ...] [USING expr, ...]`.
// Executes a dynamically-constructed SQL string. M0100-0005.
type ExecuteStmt struct {
	pos     int
	Query   parser.Expr   // expression producing the SQL string
	Into    []string      // target variables (empty if no INTO clause)
	Strict  bool          // STRICT modifier on INTO (exactly one row required)
	Using   []parser.Expr // USING argument expressions (may be nil)
}

func (e *ExecuteStmt) Pos() int          { return e.pos }
func (e *ExecuteStmt) plpgsqlStmtNode() {}

// RaiseStmt is `RAISE [level] ...` (pl_gram.y stmt_raise). Level defaults to exception.
type RaiseStmt struct {
	pos           int
	Level         string
	HasFormat     bool
	Format        string // the message with its % placeholders, as many as Params
	Params        []parser.Expr
	ConditionName string // RAISE condition_name
	SQLState      string // RAISE SQLSTATE 'xxxxx'
	Options       []RaiseOption
	// ReRaise marks a bare `RAISE;` (re-throw the error being handled).
	ReRaise bool
}

// RaiseOption is one `USING name = expr` item of a RAISE statement.
type RaiseOption struct {
	Name string // MESSAGE, DETAIL, HINT, ERRCODE, COLUMN, CONSTRAINT, DATATYPE, TABLE, SCHEMA
	Expr parser.Expr
}

func (r *RaiseStmt) Pos() int          { return r.pos }
func (r *RaiseStmt) plpgsqlStmtNode() {}

// ForeachStmt is `FOREACH target [, ...] [SLICE n] IN ARRAY expression LOOP ... END LOOP`.
type ForeachStmt struct {
	pos     int
	Label   string
	Targets []string
	Slice   int
	Array   parser.Expr
	Body    []Stmt
}

func (f *ForeachStmt) Pos() int         { return f.pos }
func (f *ForeachStmt) plpgsqlStmtNode() {}
