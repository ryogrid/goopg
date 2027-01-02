package parser

import (
	"math"
	"slices"

	"github.com/goopg/goopg/internal/utils/misc"
)

// Node is implemented by every AST node. Pos returns the byte offset
// of the node's first token, used by error messages.
type Node interface {
	Pos() int
}

// Stmt is implemented by every top-level SQL statement.
type Stmt interface {
	Node
	stmtNode()
}

// ObjectName is a (possibly schema-qualified) relation/object name.
// "schema.table" or just "table". Quoted parts retain their case.
type ObjectName struct {
	pos    int
	Schema string // empty when unqualified
	Name   string
}

func (o ObjectName) Pos() int { return o.pos }

// String renders the name in canonical form (without quoting).
func (o ObjectName) String() string {
	if o.Schema == "" {
		return o.Name
	}
	return o.Schema + "." + o.Name
}

// BeginStmt — `BEGIN [WORK | TRANSACTION] [transaction_mode ...]`.
//
// IsolationLevel holds the parsed isolation level name (e.g. "read committed",
// "repeatable read", "serializable", "read uncommitted") when ISOLATION LEVEL
// was supplied; "" means use the session default.  M0096-0002.
type BeginStmt struct {
	pos            int
	IsolationLevel string // "" = use session default
	ReadOnly       bool   // true when START TRANSACTION READ ONLY / BEGIN READ ONLY
	// ReadWrite is true when READ WRITE was given (and not overridden by a
	// later READ ONLY): it overrides default_transaction_read_only, and is
	// refused during recovery. M0149-0009a.
	ReadWrite bool
	// Deferrable is true when the DEFERRABLE transaction mode was supplied
	// (and NOT cleared by a later NOT DEFERRABLE). For a SERIALIZABLE READ ONLY
	// transaction it requests the GetSafeSnapshot deferral (predicate.c): the
	// transaction waits for a safe snapshot instead of risking a 40001 abort.
	// M0118-0001 (read-only-anomaly-3).
	Deferrable    bool
	NotDeferrable bool // NOT DEFERRABLE, against default_transaction_deferrable
	Start         bool // START TRANSACTION, which has a command tag of its own
}

func (s *BeginStmt) Pos() int  { return s.pos }
func (s *BeginStmt) stmtNode() {}

// SetTransactionStmt — `SET [LOCAL] TRANSACTION transaction_mode ...`.
type SetTransactionStmt struct {
	pos            int
	IsolationLevel string // "" = not specified; set isolation level on session
	Local          bool
	// Session is SET SESSION CHARACTERISTICS AS TRANSACTION, which sets the
	// defaults of the transactions to come.
	Session bool
	// ReadOnly / ReadWrite: READ ONLY or READ WRITE was given (the later one
	// wins); neither when the statement names no access mode. M0149-0009a.
	ReadOnly  bool
	ReadWrite bool
	// Deferrable / NotDeferrable: likewise.
	Deferrable    bool
	NotDeferrable bool
	// Snapshot is SET TRANSACTION SNAPSHOT 'id' (ImportSnapshot); "" for the
	// other forms. M0110-0001r.
	Snapshot string `dump:"omitempty"`
}

func (s *SetTransactionStmt) Pos() int  { return s.pos }
func (s *SetTransactionStmt) stmtNode() {}

// CommitStmt — `COMMIT [WORK | TRANSACTION] [AND [NO] CHAIN]`. Aliased by `END`.
type CommitStmt struct {
	pos   int
	Chain bool
}

func (s *CommitStmt) Pos() int  { return s.pos }
func (s *CommitStmt) stmtNode() {}

// RollbackStmt — `ROLLBACK [WORK | TRANSACTION] [AND [NO] CHAIN]`. Aliased by `ABORT`.
type RollbackStmt struct {
	pos   int
	Chain bool
}

func (s *RollbackStmt) Pos() int  { return s.pos }
func (s *RollbackStmt) stmtNode() {}

// SavepointStmt — `SAVEPOINT name`.
type SavepointStmt struct {
	pos  int
	Name string
}

func (s *SavepointStmt) Pos() int  { return s.pos }
func (s *SavepointStmt) stmtNode() {}

// ReleaseSavepointStmt — `RELEASE [SAVEPOINT] name`.
type ReleaseSavepointStmt struct {
	pos  int
	Name string
}

func (s *ReleaseSavepointStmt) Pos() int  { return s.pos }
func (s *ReleaseSavepointStmt) stmtNode() {}

// RollbackToSavepointStmt — `ROLLBACK TO [SAVEPOINT] name`.
type RollbackToSavepointStmt struct {
	pos  int
	Name string
}

func (s *RollbackToSavepointStmt) Pos() int  { return s.pos }
func (s *RollbackToSavepointStmt) stmtNode() {}

// VacuumStmt — `VACUUM [(opt [, opt …])] [target [, …]]`.
// Both legacy syntax (VACUUM [VERBOSE] [ANALYZE] [FULL] [FREEZE] …)
// and parenthesized syntax (VACUUM (option …) …) are accepted.
// Most parenthesized-only options are stored but treated as no-ops
// at execution time; they exist so vacuumdb SQL round-trips without
// a parser error.
type VacuumStmt struct {
	pos int
	// Options settable via both legacy and parenthesized syntax.
	Verbose bool
	Analyze bool
	Full    bool
	Freeze  bool
	// Options only in parenthesized syntax (treated as no-ops at execution).
	DisablePageSkipping bool
	NoIndexCleanup      bool
	ForceIndexCleanup   bool
	NoTruncate          bool
	ForceTruncate       bool
	NoProcessMain       bool
	NoProcessToast      bool
	SkipDatabaseStats   bool
	OnlyDatabaseStats   bool
	SkipLocked          bool
	ParallelWorkers     int          // -1 = not specified
	BufferUsageLimit    string       // "" = not specified
	Targets             []ObjectName // empty -> all relations
	// TargetCols is parallel to Targets; TargetCols[i] is nil when
	// Targets[i] carries no column list.
	TargetCols [][]string
	TargetOnly []bool // parallel to Targets
}

func (s *VacuumStmt) Pos() int  { return s.pos }
func (s *VacuumStmt) stmtNode() {}

// AnalyzeStmt — `ANALYZE [(opt [, opt …])] [target [, …]]`.
type AnalyzeStmt struct {
	pos        int
	Verbose    bool
	SkipLocked bool
	Targets    []ObjectName
	// TargetCols is parallel to Targets; TargetCols[i] is nil when
	// Targets[i] carries no column list.
	TargetCols [][]string
	TargetOnly []bool // parallel to Targets
}

func (s *AnalyzeStmt) Pos() int  { return s.pos }
func (s *AnalyzeStmt) stmtNode() {}

// ReindexStmt — `REINDEX [(VERBOSE)] [CONCURRENTLY]
// {INDEX|TABLE|DATABASE|SCHEMA|SYSTEM} [IF EXISTS] name`.
// M0095-0005: no-op executor stub; parser accepts the full syntax so
// reindexdb can interact with goopg without syntax errors.
type ReindexStmt struct {
	pos          int
	Verbose      bool
	Concurrently bool
	// Object type: one of "INDEX", "TABLE", "DATABASE", "SCHEMA", "SYSTEM".
	ObjectType string
	Name       string // qualified relation / database / schema name
	// Tablespace is the TABLESPACE option ("" = none). M0095-0004n4.
	Tablespace string
}

func (s *ReindexStmt) Pos() int  { return s.pos }
func (s *ReindexStmt) stmtNode() {}

// PrepareStmt — `PREPARE name [(param_type, …)] AS query`.
// M0096-0006: executor stores the query text keyed by name for later EXECUTE.
type PrepareStmt struct {
	pos        int
	Name       string
	ParamTypes []string // declared parameter types; nil if no list was given
	Query      Stmt     // the SELECT/INSERT/UPDATE/DELETE being prepared
}

func (s *PrepareStmt) Pos() int  { return s.pos }
func (s *PrepareStmt) stmtNode() {}

// PrepareTransactionStmt — `PREPARE TRANSACTION 'gid'`.
// M0118-0009 (prepared-transactions): the two-phase-commit prepare phase.
// Distinct from PrepareStmt (the prepared-statement PREPARE) — they share the
// PREPARE keyword but the TRANSACTION keyword disambiguates them in the parser.
type PrepareTransactionStmt struct {
	pos int
	Gid string // the global transaction identifier (a string literal)
}

func (s *PrepareTransactionStmt) Pos() int  { return s.pos }
func (s *PrepareTransactionStmt) stmtNode() {}

// CommitPreparedStmt — `COMMIT PREPARED 'gid'`.
// M0118-0009 (prepared-transactions): commits a previously prepared txn by gid.
type CommitPreparedStmt struct {
	pos int
	Gid string
}

func (s *CommitPreparedStmt) Pos() int  { return s.pos }
func (s *CommitPreparedStmt) stmtNode() {}

// RollbackPreparedStmt — `ROLLBACK PREPARED 'gid'`.
// M0118-0009 (prepared-transactions): rolls back a previously prepared txn.
type RollbackPreparedStmt struct {
	pos int
	Gid string
}

func (s *RollbackPreparedStmt) Pos() int  { return s.pos }
func (s *RollbackPreparedStmt) stmtNode() {}

// ExecuteStmt — `EXECUTE name [(param, …)]`.
// M0096-0006: executor retrieves and runs the named prepared statement.
type ExecuteStmt struct {
	pos    int
	Name   string
	Params []Expr
}

func (s *ExecuteStmt) Pos() int  { return s.pos }
func (s *ExecuteStmt) stmtNode() {}

// DeallocateStmt — `DEALLOCATE [PREPARE] name | ALL`.
// M0096-0006: removes a named prepared statement (or all).
type DeallocateStmt struct {
	pos  int
	Name string // "" means ALL
}

func (s *DeallocateStmt) Pos() int  { return s.pos }
func (s *DeallocateStmt) stmtNode() {}

// ── CURSOR (M0097-0003) ─────────────────────────────────────────────────────

// DeclareCursorStmt — `DECLARE name [options] CURSOR [WITH|WITHOUT HOLD] FOR query`.
type DeclareCursorStmt struct {
	pos     int
	Name    string
	Options CursorOptions
	Query   Stmt // the SELECT statement
}

func (s *DeclareCursorStmt) Pos() int  { return s.pos }
func (s *DeclareCursorStmt) stmtNode() {}

// CursorOptions are the CURSOR_OPT_ flags of a DECLARE CURSOR statement.
type CursorOptions int64

const (
	CursorBinary CursorOptions = 1 << iota
	CursorScroll
	CursorNoScroll
	CursorInsensitive
	CursorAsensitive
	CursorHold
)

type FetchDirection uint8

const (
	FetchForward FetchDirection = iota
	FetchBackward
	FetchAbsolute // Count is a row, from the end if it is negative
	FetchRelative
)

// FetchAll is the Count of ALL.
const FetchAll = math.MaxInt64

// FetchStmt — `FETCH|MOVE [direction] [FROM|IN] cursor_name`.
type FetchStmt struct {
	pos        int
	CursorName string
	Direction  FetchDirection
	Count      int64
	Move       bool
}

func (s *FetchStmt) Pos() int  { return s.pos }
func (s *FetchStmt) stmtNode() {}

// CloseStmt — `CLOSE {cursor_name|ALL}`.
type CloseStmt struct {
	pos  int
	Name string // "" means ALL
}

func (s *CloseStmt) Pos() int  { return s.pos }
func (s *CloseStmt) stmtNode() {}

// ── MERGE INTO (M0096-0010) ─────────────────────────────────────────────────

// MergeActionKind discriminates the action in a MERGE WHEN clause.
type MergeActionKind int

// OverridingKind is the OVERRIDING clause of an INSERT: which value an identity
// column gets.
type OverridingKind int

const (
	OverridingNotSet OverridingKind = iota
	OverridingUserValue
	OverridingSystemValue
)

const (
	MergeActionUpdate MergeActionKind = iota + 1
	MergeActionDelete
	MergeActionInsert
	// MergeActionDoNothing — WHEN … THEN DO NOTHING. M0097-0016.
	MergeActionDoNothing
)

// MergeWhenClause describes one WHEN MATCHED / WHEN NOT MATCHED arm.
type MergeWhenClause struct {
	pos     int
	Matched bool // true = WHEN MATCHED, false = WHEN NOT MATCHED
	// BySource is true for WHEN NOT MATCHED BY SOURCE. M0097-0016.
	BySource bool
	// ByTarget is true for WHEN NOT MATCHED BY TARGET (same as NOT MATCHED). M0097-0016.
	ByTarget  bool
	Condition Expr // optional AND condition; nil when absent
	Action    MergeActionKind

	// For UPDATE: set assignments and optional WHERE.
	UpdateAssigns []UpdateAssign

	// For INSERT: column list and value expressions.
	InsertColumns []string
	// InsertColumnPos has the positions of InsertColumns.
	InsertColumnPos []int
	// InsertColumnPaths is InsertStmt.ColumnPaths for them.
	InsertColumnPaths [][]Indirection `dump:"omitempty"`
	InsertValues  []Expr // nil → DEFAULT VALUES
	Overriding    OverridingKind `dump:"omitempty"`
}

func (w *MergeWhenClause) Pos() int { return w.pos }

// MergeStmt — `MERGE INTO target USING source ON cond WHEN … THEN …`.
// M0096-0010.
type MergeStmt struct {
	pos     int
	Target  RangeVar // merge target table (with optional alias)
	Source  RangeVar // USING source (table or subquery, with alias)
	On      Expr     // join condition
	Clauses []*MergeWhenClause
	// Returning holds the RETURNING target list. M0097-0016.
	// Parsed but not executed (v0 no-op).
	Returning []ResTarget
	// ReturningOptions are the entries of RETURNING WITH (…).
	ReturningOptions []ReturningOption `dump:"omitempty"`
	// With is a leading WITH clause (gram.y MergeStmt: opt_with_clause),
	// whose CTEs the source, ON and WHEN clauses may reference. M0146-0085.
	With *WithClause
}

func (s *MergeStmt) Pos() int  { return s.pos }
func (s *MergeStmt) stmtNode() {}

// TriggerEvent discriminates BEFORE/AFTER and INSERT/UPDATE/DELETE.
// M0096-0012.
type TriggerTiming int

const (
	TriggerBefore TriggerTiming = iota + 1
	TriggerAfter
	TriggerInsteadOf
)

// TriggerTransition is an entry of REFERENCING; Side is "old" or "new", or "row" for
// the OLD ROW and NEW ROW that are refused.
type TriggerTransition struct{ Side, Name string }

// CreateTriggerStmt — `CREATE [CONSTRAINT] TRIGGER name
//
//	BEFORE|AFTER|INSTEAD OF {INSERT|UPDATE|DELETE[, ...]}
//	ON table FOR [EACH] {ROW|STATEMENT}
//	EXECUTE {FUNCTION|PROCEDURE} funcname()`.
//
// M0096-0012.
type CreateTriggerStmt struct {
	pos        int
	Replace    bool // OR REPLACE
	Name       string
	Table      ObjectName
	Timing     TriggerTiming
	Events     []string // "insert", "update", "delete", "truncate"
	// UpdateColumns is the optional column list of an `UPDATE OF col1, col2`
	// trigger (a column-specific UPDATE trigger). Empty for every other form.
	// DU-002 slice 326.
	UpdateColumns []string
	// IsConstraint marks a `CREATE CONSTRAINT TRIGGER`. Such triggers always fire
	// AFTER, FOR EACH ROW, and carry a deferrability spec. Deferrable /
	// InitDeferred capture `[NOT] DEFERRABLE [INITIALLY {IMMEDIATE|DEFERRED}]`
	// (default: NOT DEFERRABLE INITIALLY IMMEDIATE). DU-002 slice 327.
	IsConstraint bool
	Deferrable   bool
	InitDeferred bool
	// OldTransitionTable / NewTransitionTable capture the REFERENCING clause's
	// `OLD TABLE AS <name>` / `NEW TABLE AS <name>` transition-relation names
	// (an AFTER trigger's statement-level row sets). Empty when absent. PG stores
	// these in pg_trigger.tgoldtable / tgnewtable and pg_get_triggerdef emits
	// `REFERENCING OLD TABLE AS … NEW TABLE AS …` between the ON-table name and
	// FOR EACH ROW. DU-002 slice 328.
	OldTransitionTable string
	NewTransitionTable string
	// Transitions is the whole REFERENCING clause, for the checks of the executor.
	Transitions []TriggerTransition
	ForEachRow  bool // true = ROW, false = STATEMENT
	// WhenExpr is the parsed `WHEN (condition)` qualification — a boolean
	// expression evaluated before the trigger fires, typically comparing
	// OLD.<col>/NEW.<col> values. nil when absent. PG stores it as a serialized
	// node tree in pg_trigger.tgqual and pg_get_triggerdef re-emits `WHEN (…)`
	// between FOR EACH and EXECUTE FUNCTION with the OLD/NEW qualifiers preserved
	// (lowercased). goopg records it for dump fidelity (the condition is not yet
	// evaluated at trigger-firing time). DU-002 slice 329.
	WhenExpr     Expr
	WhenSQL      string // as written, for what cannot be deparsed
	FuncName     ObjectName
	FuncArgs     []string // trigger function arguments (EXECUTE PROCEDURE name('arg1', 'arg2'))
	// IfNotExists: PostgreSQL 14+ only, not supported yet.
}

func (s *CreateTriggerStmt) Pos() int  { return s.pos }
func (s *CreateTriggerStmt) stmtNode() {}

// CreateRuleStmt is CREATE [OR REPLACE] RULE name AS ON event TO table
// [WHERE qual] DO [ALSO | INSTEAD] {NOTHING | action | (action; ...)}.
type CreateRuleStmt struct {
	pos     int
	Name    string
	Event   string // "SELECT" | "INSERT" | "UPDATE" | "DELETE"
	Table   ObjectName
	Instead bool
	Replace bool
	Qual    Expr // nil without WHERE
	// Action is the source text of the actions, with their parentheses; "" is
	// NOTHING.
	Action string
}

func (s *CreateRuleStmt) Pos() int  { return s.pos }
func (s *CreateRuleStmt) stmtNode() {}

// DropRuleStmt — `DROP RULE [IF EXISTS] name ON table [CASCADE|RESTRICT]`.
// Rules are not implemented; the executor emits "rule does not exist" always.
type DropRuleStmt struct {
	pos      int
	Name     string
	Table    ObjectName
	IfExists bool
}

func (s *DropRuleStmt) Pos() int  { return s.pos }
func (s *DropRuleStmt) stmtNode() {}

// AlterTriggerRenameStmt is ALTER TRIGGER Name ON Table RENAME TO NewName.
type AlterTriggerRenameStmt struct {
	pos     int
	Name    string
	Table   ObjectName
	NewName string
}

func (s *AlterTriggerRenameStmt) Pos() int  { return s.pos }
func (s *AlterTriggerRenameStmt) stmtNode() {}

// AlterRuleRenameStmt — `ALTER RULE name ON table RENAME TO newname`. This is
// the only ALTER RULE form in PG's grammar (gram.y AlterRuleStmt). Mirrors
// postgres/src/backend/rewrite/rewriteDefine.c:793 RenameRewriteRule.
// M0134-0065.
type AlterRuleRenameStmt struct {
	pos     int
	Name    string
	Table   ObjectName
	NewName string
}

func (s *AlterRuleRenameStmt) Pos() int  { return s.pos }
func (s *AlterRuleRenameStmt) stmtNode() {}

// DropTriggerStmt — `DROP TRIGGER [IF EXISTS] name ON table [CASCADE|RESTRICT]`.
// M0096-0012.
type DropTriggerStmt struct {
	pos      int
	Name     string
	Table    ObjectName
	IfExists bool
}

func (s *DropTriggerStmt) Pos() int  { return s.pos }
func (s *DropTriggerStmt) stmtNode() {}

// CreatePolicyStmt — `CREATE POLICY name ON table [AS {PERMISSIVE|RESTRICTIVE}]
// [FOR {ALL|SELECT|INSERT|UPDATE|DELETE}] [TO role [, ...]] [USING (expr)]
// [WITH CHECK (expr)]`. Row-level security is NOT enforced by goopg's executor
// (it has no RLS engine); CREATE POLICY exists so a row-security policy
// round-trips through pg_dump (pg_policy → dumpPolicy). DU-002 slice 323.
type CreatePolicyStmt struct {
	pos        int
	Name       string
	Table      ObjectName
	Permissive bool     // AS PERMISSIVE (default true) vs AS RESTRICTIVE
	Command    string   // "all" | "select" | "insert" | "update" | "delete"
	Roles      []string // TO role list; empty or contains "public" ⇒ PUBLIC
	Using      Expr     // USING (expr); nil if absent
	WithCheck  Expr     // WITH CHECK (expr); nil if absent

	// UsingSQL and WithCheckSQL are the expressions as written. They are what
	// the catalog keeps when the expression cannot be deparsed. M0149-0122.
	UsingSQL, WithCheckSQL string
}

func (s *CreatePolicyStmt) Pos() int  { return s.pos }
func (s *CreatePolicyStmt) stmtNode() {}

// DropPolicyStmt — `DROP POLICY [IF EXISTS] name ON table [CASCADE|RESTRICT]`.
// DU-002 slice 323.
type DropPolicyStmt struct {
	pos      int
	Name     string
	Table    ObjectName
	IfExists bool
}

func (s *DropPolicyStmt) Pos() int  { return s.pos }
func (s *DropPolicyStmt) stmtNode() {}

// DropOwnedStmt — `DROP OWNED BY role [, …] [CASCADE | RESTRICT]` (gram.y
// DropOwnedStmt). Roles are lower-cased role names. M0095-0004m1.
type DropOwnedStmt struct {
	pos      int
	Roles    []string
	Behavior DropBehavior
}

func (s *DropOwnedStmt) Pos() int  { return s.pos }
func (s *DropOwnedStmt) stmtNode() {}

// ClusterStmt — `CLUSTER [VERBOSE] [tablename [USING indexname]]`.
// M0095-0008: no-op executor stub.  When a table name is provided the
// executor verifies the table exists; without a table it always succeeds.
type ClusterStmt struct {
	pos       int
	Verbose   bool
	Target    *ObjectName // nil when CLUSTER is called with no table
	IndexName string      // optional USING clause
}

func (s *ClusterStmt) Pos() int  { return s.pos }
func (s *ClusterStmt) stmtNode() {}

// ExplainFormat selects the rendering format for ExplainStmt
// output. M0018-0001 introduces the AST shape; the renderer
// honours TEXT today and JSON in 0018-0002 / 0018-0004.
type ExplainFormat int

const (
	ExplainFormatText ExplainFormat = iota
	ExplainFormatJSON
	ExplainFormatXML
	ExplainFormatYAML
)

// ExplainOptions carries the parsed EXPLAIN options (M0018-0001).
// All flags default to their PG-zero-value form so a bare
// `EXPLAIN <stmt>` (no keyword form, no parenthesised list)
// produces an ExplainOptions struct that's byte-for-byte
// equivalent to the pre-M0018 zero-value behaviour.
//
// `Set` (M0018-0004) tracks which options the user wrote
// explicitly. The executor consults it under ANALYZE to
// distinguish "user said off" (Set.Timing=true && Timing=false)
// from "user said nothing" (Set.Timing=false) — the latter
// defaults to ON matching upstream's default-true semantics.
type ExplainOptions struct {
	Analyze     bool
	Verbose     bool
	Costs       bool
	Buffers     bool
	Settings    bool
	Timing      bool
	Summary     bool
	GenericPlan bool
	Wal         bool
	Memory      bool
	Format      ExplainFormat
	Set         ExplainOptionsSet
}

// ExplainOptionsSet records which ExplainOptions fields the user
// wrote explicitly. Allows the executor to distinguish a user-set
// false from an unset zero-value bool.
type ExplainOptionsSet struct {
	Analyze, Verbose, Costs, Buffers, Settings, Timing, Summary, Format,
	GenericPlan, Wal, Memory bool
}

// ExplainStmt — `EXPLAIN [ANALYZE] [VERBOSE] <stmt>` or
// `EXPLAIN (option [VALUE], ...) <stmt>`. Both surface forms
// produce the same AST shape. The Options field carries the
// parsed flags; v0 renderer (`internal/executor/operators_explain.go`)
// consumes Format today and the rest land alongside their
// renderer / instrumentation slices.
//
// Pre-M0018 `EXPLAIN <stmt>` callers see Options == zero-value
// (no flags, Format=Text) which is byte-for-byte the
// pre-existing behaviour.
type ExplainStmt struct {
	pos     int
	Options ExplainOptions
	Inner   Stmt
}

func (s *ExplainStmt) Pos() int  { return s.pos }
func (s *ExplainStmt) stmtNode() {}

// CheckpointStmt — `CHECKPOINT`. Triggers a synchronous checkpoint
// (see milestone 0002 §Checkpointing). The bare verb is the only
// form upstream accepts as well.
type CheckpointStmt struct{ pos int }

func (s *CheckpointStmt) Pos() int  { return s.pos }
func (s *CheckpointStmt) stmtNode() {}

// ShowStmt — `SHOW name | SHOW ALL`.
type ShowStmt struct {
	pos  int
	All  bool
	Name string
}

func (s *ShowStmt) Pos() int  { return s.pos }
func (s *ShowStmt) stmtNode() {}

// SetStmt — `SET [LOCAL|SESSION] name = value | TO value | TO DEFAULT`.
type SetStmt struct {
	pos     int
	Local   bool
	Name    string
	Value   string // raw textual value; quotes stripped for string literals
	Default bool   // TO DEFAULT (Value is unused)
	// Args is the typed value list (gram.y var_list) the executor flattens
	// with the variable's flags (misc.FlattenSetArgs); nil for the dedicated
	// forms (TIME ZONE, ROLE, SESSION AUTHORIZATION), which use Value.
	Args []misc.SetArg
}

func (s *SetStmt) Pos() int  { return s.pos }
func (s *SetStmt) stmtNode() {}

// AlterSystemStmt — `ALTER SYSTEM SET name { TO | = } value[, ...] | DEFAULT`
// and `ALTER SYSTEM RESET { name | ALL }` (gram.y AlterSystemStmt, whose
// setstmt is a VariableSetStmt of kind VAR_SET_VALUE / VAR_SET_DEFAULT /
// VAR_RESET / VAR_RESET_ALL). Value is the SET value-atom join (quotes
// stripped, list items joined with ", "), as SetStmt.Value; it is unused when
// Default, Reset or ResetAll is set. M0122-0008.
type AlterSystemStmt struct {
	pos      int
	Name     string
	Value    string
	Default  bool // SET name TO DEFAULT
	Reset    bool // RESET name
	ResetAll bool // RESET ALL
	// Args is the typed value list, flattened by the executor exactly as
	// SetStmt.Args (AlterSystemSetConfigFile calls the same
	// flatten_set_variable_args through ExtractSetVariableArgs).
	Args []misc.SetArg
}

func (s *AlterSystemStmt) Pos() int  { return s.pos }
func (s *AlterSystemStmt) stmtNode() {}

// SetConstraintsStmt — `SET CONSTRAINTS { ALL | name [, ...] }
// { DEFERRED | IMMEDIATE }`. Controls the check timing of DEFERRABLE
// constraints for the current transaction. Deferred=true → DEFERRED. When All
// is true Names is empty. 0119-0004 (M0119-0004).
type SetConstraintsStmt struct {
	pos      int
	All      bool
	Names    []ObjectName
	Deferred bool
}

func (s *SetConstraintsStmt) Pos() int  { return s.pos }
func (s *SetConstraintsStmt) stmtNode() {}

// ResetStmt — `RESET name | RESET ALL`.
type ResetStmt struct {
	pos  int
	All  bool
	Name string
}

func (s *ResetStmt) Pos() int  { return s.pos }
func (s *ResetStmt) stmtNode() {}

// DiscardStmt represents DISCARD { ALL | SEQUENCES | PLANS | TEMP | TEMPORARY }.
type DiscardStmt struct {
	pos  int
	Mode string // "ALL", "SEQUENCES", "PLANS", "TEMP", "TEMPORARY"
}

func (s *DiscardStmt) Pos() int  { return s.pos }
func (s *DiscardStmt) stmtNode() {}

// ListenStmt is `LISTEN channel` — registers the current session's interest in
// asynchronous notifications on Channel. The channel is an identifier (or
// double-quoted name); it is matched case-foldingly the same way PostgreSQL
// folds an unquoted identifier. M0118-0009 (async-notify).
type ListenStmt struct {
	pos     int
	Channel string
}

func (s *ListenStmt) Pos() int  { return s.pos }
func (s *ListenStmt) stmtNode() {}

// NotifyStmt is `NOTIFY channel [, 'payload']` — queues a notification that is
// delivered to every session LISTENing on Channel when the notifying
// transaction commits. HasPayload distinguishes an explicit empty payload from
// none (both deliver an empty payload string; tracked for fidelity). M0118-0009.
type NotifyStmt struct {
	pos        int
	Channel    string
	Payload    string
	HasPayload bool
}

func (s *NotifyStmt) Pos() int  { return s.pos }
func (s *NotifyStmt) stmtNode() {}

// UnlistenStmt is `UNLISTEN channel` or `UNLISTEN *` — removes one (or all, when
// All is true) of the current session's channel registrations. M0118-0009.
type UnlistenStmt struct {
	pos     int
	Channel string
	All     bool
}

func (s *UnlistenStmt) Pos() int  { return s.pos }
func (s *UnlistenStmt) stmtNode() {}

// ResTarget is one entry in a SELECT target list: `expr [AS alias]`.
type ResTarget struct {
	pos   int
	Alias string // empty when no AS clause
	Expr  Expr
}

func (r ResTarget) Pos() int { return r.pos }

// RangeVar is a relation reference appearing in a FROM clause:
// `[schema.]table [AS alias]`. Subquery is non-nil when the
// FROM item is a derived table — `(SELECT …) AS alias`. In that
// case Name is empty and the parsed inner SELECT lives in
// Subquery; the alias is required (matches upstream).
type RangeVar struct {
	pos       int
	Schema    string
	Name      string
	Alias     string   // empty when no AS clause
	Columns   []string // optional column-alias list: (SELECT …) AS t (c1, c2)
	Subquery  *SelectStmt
	TableFunc *TableFuncRef // M0096-0006: table-valued function (e.g. generate_series)
	Only      bool          // FROM ONLY tablename — skip inheritance children
	Lateral   bool          // the LATERAL keyword was written before this item; it may
	// reference earlier FROM items, which is what makes a FROM
	// permutation unsafe (planner/joinorder.go, M0125-0034)
	GroupedJoinUnaliased bool // synthetic unaliased parenthesized JOIN; R104
	// OfTarget marks the function of a `(f(...)).*` in the select list, which is
	// no FROM item of the query: `*` and plain names do not see its columns.
	OfTarget bool `dump:"omitempty"`

	// TableSample carries a TABLESAMPLE clause written on this FROM item
	// (M0134-0175). Upstream models this as a separate RangeTableSample node
	// that WRAPS the relation (gram.y:13616 `relation_expr opt_alias_clause
	// tablesample_clause`); goopg's FROM item is a flat RangeVar value, so
	// the sample descriptor hangs off the RangeVar instead. Nil when the
	// item carries no TABLESAMPLE clause.
	TableSample *RangeTableSample

	// ViewBody is the query of the view that Name is, with conditions of this
	// query in it. The planner sets it.
	ViewBody *SelectStmt `dump:"omitempty"`

	// BelowJoin says that the statement has the item below a JOIN that the planner took
	// away (see JoinExpr.Written).
	BelowJoin bool `dump:"omitempty"`

	groupedJoin bool `dump:"omitempty"`
}

// InParentheses says that Subquery stands for a JOIN in parentheses, with or
// without an alias.
func (r RangeVar) InParentheses() bool { return r.groupedJoin }

// GroupedJoin returns the join that Subquery stands for if its parentheses have
// no alias. Such a join is planned as an operand of the join that r is in, and
// its tables are visible there.
func (r RangeVar) GroupedJoin() (FromExpr, bool) {
	if !r.GroupedJoinUnaliased || r.Subquery == nil || len(r.Subquery.FromExprs) != 1 {
		return FromExpr{}, false
	}
	return r.Subquery.FromExprs[0], true
}

// MayBeLateral reports whether r can read the FROM items before it: a LATERAL
// subquery, a function, or a join that has one.
func (r RangeVar) MayBeLateral() bool {
	if r.GroupedJoinUnaliased || r.groupedJoin {
		return slices.ContainsFunc(r.Subquery.FromExprs, FromExpr.MayBeLateral)
	}
	return r.Lateral || r.TableFunc != nil
}

// MayBeLateral is RangeVar.MayBeLateral for all of f.
func (f FromExpr) MayBeLateral() bool {
	return f.Base.MayBeLateral() || slices.ContainsFunc(f.Joins, func(j JoinExpr) bool { return j.Right.MayBeLateral() })
}

// RangeTableSample is a TABLESAMPLE clause — gram.y:14001's RangeTableSample.
// Method is the downcased sampling-method name as written ("system",
// "bernoulli", or anything else the user typed — validation that the method
// EXISTS is the executor's job, exactly as upstream defers it to
// `parse_tablesample_method` so the error carries the right SQLSTATE).
// Args holds the method's argument list (one float4 percentage for both
// built-in methods) and Repeatable the optional REPEATABLE seed expression,
// nil when the clause was omitted.
type RangeTableSample struct {
	pos        int // the METHOD NAME's offset — gram.y stamps `@2`, not the TABLESAMPLE keyword
	Method     string
	Args       []Expr
	Repeatable Expr
}

func (r RangeTableSample) Pos() int { return r.pos }

// TableFuncRef is a table-valued function used in the FROM clause.
// Handles generate_series, unnest, user-defined SETOF functions, and ROWS FROM.
type TableFuncRef struct {
	pos            int
	Name           string
	Args           []Expr
	WithOrdinality bool            // WITH ORDINALITY appends a bigint ordinal column
	RowsFuncs      []RowsFromEntry // non-nil when ROWS FROM(...) syntax was used
	// ColDefs is the column definition list written behind the alias of the item.
	ColDefs []ColumnDefinition `dump:"omitempty"`
	ArgNames       []string        `dump:"omitempty"` // as FuncCall.ArgNames
	Variadic       bool            `dump:"omitempty"` // the last argument is marked VARIADIC
}

// RowsFromEntry is one function call in a ROWS FROM(...) list.
type RowsFromEntry struct {
	pos      int
	Name     string
	Args     []Expr
	ArgNames []string           `dump:"omitempty"` // as FuncCall.ArgNames
	Variadic bool               `dump:"omitempty"` // the last argument is marked VARIADIC
	ColDefs  []ColumnDefinition `dump:"omitempty"`
}

func (r RowsFromEntry) Pos() int { return r.pos }

// ColumnDefinition is one column of the list that says what a function
// returning record returns: a TableFuncElement of gram.y.
type ColumnDefinition struct {
	pos       int
	Name      string
	Type      ColumnType
	SetOf     bool
	Collation *ObjectName `dump:"omitempty"`
	collPos   int
}

func (d ColumnDefinition) Pos() int          { return d.pos }
// CollationPos is the position of COLLATE.
func (d ColumnDef) CollationPos() int { return d.collatePos }

// CollationRef is the name after COLLATE as it was written, at the position of COLLATE.
func (d ColumnDef) CollationRef() ObjectName {
	return ObjectName{pos: d.collatePos, Schema: d.CollationSchema, Name: d.Collation}
}

func (d *ColumnDef) setCollation(q qname) {
	n := objectNameFromQn(q)
	d.Collation, d.CollationSchema, d.collatePos = n.Name, n.Schema, n.pos
}

func (d ColumnDefinition) CollationPos() int { return d.collPos }

func (r TableFuncRef) Pos() int { return r.pos }

func (r RangeVar) Pos() int { return r.pos }

// JoinType classifies one JOIN variant.
type JoinType int

const (
	JoinInner JoinType = iota
	JoinLeft
	JoinRight
	JoinFull
	JoinCross
	JoinSemi  // planner-internal: SEMI join (EXISTS → JOIN_SEMI)
	JoinAnti // planner-internal: ANTI join (NOT EXISTS → JOIN_ANTI)
	// JoinRightSemi / JoinRightAnti are planner-internal path jointypes:
	// PG 18's JOIN_RIGHT_SEMI / JOIN_RIGHT_ANTI, a semi/anti join performed
	// with the SpecialJoinInfo's RHS as the outer (probe) and its LHS hashed
	// (M0146-0005dj). Never written in SQL, never in a SpecialJoinInfo.
	JoinRightSemi
	JoinRightAnti
)

// JoinExpr is one JOIN clause attached to a FROM base item.
type JoinExpr struct {
	pos     int
	Type    JoinType
	Natural bool
	Right   RangeVar
	On      Expr
	Using   []string
	// UsingAlias names the merged columns, JOIN ... USING (x) AS UsingAlias.
	UsingAlias string    `dump:"omitempty"`
	written    *JoinType `dump:"omitempty"` // see Reduce
	// NoMatch says of a RIGHT JOIN that conditions above keep only the rows without
	// a match. For a LEFT JOIN that is JoinAnti.
	NoMatch bool `dump:"omitempty"`
}

func (j JoinExpr) Pos() int { return j.pos }

// Written says that the statement has the JOIN: the planner makes some out of commas.
// An unqualified name does not mean a system column of a relation below a JOIN, whose
// namespace entry has none (transformFromClauseItem).
func (j JoinExpr) Written() bool { return j.pos > 0 }

// Reduce gives the join another type because conditions above it make the two
// equal. The columns that USING merges stay those of WrittenType.
func (j *JoinExpr) Reduce(to JoinType) {
	if j.written == nil {
		was := j.Type
		j.written = &was
	}
	j.Type = to
}

func (j JoinExpr) WrittenType() JoinType {
	if j.written != nil {
		return *j.written
	}
	return j.Type
}

// FromExpr is one FROM item plus its trailing JOIN chain.
type FromExpr struct {
	pos   int
	Base  RangeVar
	Joins []JoinExpr
}

func (f FromExpr) Pos() int { return f.pos }

// SetOpType classifies SQL set operations.
type SetOpType int

const (
	SetOpUnion SetOpType = iota
	SetOpIntersect
	SetOpExcept
)

// SetOpClause is one trailing UNION/INTERSECT/EXCEPT branch.
// Chains are represented by SetOp on the right-hand SelectStmt.
type SetOpClause struct {
	pos   int
	Type  SetOpType
	All   bool
	Right *SelectStmt
}

func (s SetOpClause) Pos() int { return s.pos }

// SortBy is one entry in an ORDER BY list.
type SortBy struct {
	pos        int
	usingPos   int
	Expr       Expr
	Desc       bool   // true for DESC, false for ASC (the default)
	UsingOp    string // operator name from ORDER BY x USING op; "" if not used
	NullsFirst *bool  // nil = use default (ASC→nulls last, DESC→nulls first); &true = NULLS FIRST; &false = NULLS LAST
}

func (s SortBy) Pos() int { return s.pos }

// UsingPos is the position of UsingOp.
func (s SortBy) UsingPos() int { return s.usingPos }

// CommonTableExpr is one `WITH cte_name [(col, ...)] AS (SELECT ...)`
// entry. Stage A of M0016 restricts the body to a SelectStmt; the
// parser rejects data-modifying CTE bodies (INSERT / UPDATE /
// DELETE inside the parenthesised body) at parse time. See
// docs/design/0016-0001-with-parser-ast-and-name-resolution.md.
type CommonTableExpr struct {
	pos          int
	Name         string
	Columns      []string // optional column-alias list; nil when absent
	Query        *SelectStmt
	DMLBody      Stmt   // INSERT/UPDATE/DELETE/MERGE CTE body (nil for SELECT CTEs)
	Materialized string // "", "materialized", or "not materialized" (M0097-0047)
	// Search and Cycle are the SEARCH / CYCLE clauses of a recursive CTE
	// (gram.y opt_search_clause / opt_cycle_clause); RewriteSearchCycle turns
	// them into extra columns of the query at parse time. M0150-0165.
	Search *CTESearchClause `dump:"omitempty"`
	Cycle  *CTECycleClause  `dump:"omitempty"`
}

// CTESearchClause is `SEARCH {DEPTH|BREADTH} FIRST BY cols SET seq`.
type CTESearchClause struct {
	pos          int
	Cols         []string
	BreadthFirst bool
	SeqColumn    string
}

// CTECycleClause is `CYCLE cols SET mark [TO v DEFAULT d] USING path`.
type CTECycleClause struct {
	pos         int
	Cols        []string
	MarkColumn  string
	MarkValue   Expr // nil: TRUE
	MarkDefault Expr // nil: FALSE
	PathColumn  string
}

// Pos returns the position of the CTE's declaring identifier.
func (c *CommonTableExpr) Pos() int { return c.pos }

// WithClause is the optional `WITH [RECURSIVE] cte [, ...]` prefix
// on SELECT / INSERT / UPDATE / DELETE. The parser accepts the
// RECURSIVE keyword even though execution support lands in
// 0016-0003 — clean syntax-level errors are the same regardless of
// execution support.
type WithClause struct {
	pos       int
	Recursive bool
	CTEs      []*CommonTableExpr
}

// Pos returns the position of the WITH keyword.
func (w *WithClause) Pos() int { return w.pos }

// SelectStmt — `[WITH ...] SELECT [DISTINCT] target_list
//
//	[FROM from_item [, …]] [WHERE expr]
//	[GROUP BY expr [, …]] [HAVING expr]
//	[ORDER BY sort_list] [LIMIT n] [OFFSET n]
//	[{UNION|INTERSECT|EXCEPT} [ALL|DISTINCT] SELECT ...].
//
// The optional `With` field (M0016-0001) is nil when no WITH
// clause precedes the SELECT — pre-M0016 tests are byte-for-byte
// unchanged.
// LockStrength enumerates the row-locking strength a `FOR …` clause
// requests. v0 supports the two upstream strengths most commonly
// emitted by ORMs: `FOR UPDATE` (write intent) and `FOR SHARE`
// (read intent). `FOR NO KEY UPDATE` / `FOR KEY SHARE` are
// upstream extensions out of scope for M0021 — adding them is a
// future loop on top of the same AST shape.
type LockStrength int

const (
	// LockStrengthForUpdate — `FOR UPDATE`. Write-intent row
	// lock; mirrors upstream's LCS_FORUPDATE.
	LockStrengthForUpdate LockStrength = iota + 1
	// LockStrengthForShare — `FOR SHARE`. Read-intent row lock;
	// mirrors upstream's LCS_FORSHARE.
	LockStrengthForShare
	// LockStrengthForNoKeyUpdate — `FOR NO KEY UPDATE`. Weaker write-intent
	// lock that skips key columns. v0 maps this to LockStrengthForUpdate
	// semantics (M0096-0004; separate key-level lock modes are out of scope).
	LockStrengthForNoKeyUpdate
	// LockStrengthForKeyShare — `FOR KEY SHARE`. Weaker read-intent lock
	// covering only key columns. v0 maps this to LockStrengthForShare
	// semantics (M0096-0004; separate key-level lock modes are out of scope).
	LockStrengthForKeyShare
)

// LockWaitPolicy enumerates the wait modifier on a row-locking
// clause. Block (the default) waits until the lock is released or
// a deadlock is detected; NoWait fails immediately on contention;
// SkipLocked silently omits contended rows from the result.
type LockWaitPolicy int

const (
	// LockWaitBlock is the default — wait for contended row locks.
	LockWaitBlock LockWaitPolicy = iota
	// LockWaitNoWait — `NOWAIT`. Fail with SQLSTATE 55P03 on
	// contention. Mirrors upstream's LockWaitError.
	LockWaitNoWait
	// LockWaitSkipLocked — `SKIP LOCKED`. Silently drop contended
	// rows. Mirrors upstream's LockWaitSkip.
	LockWaitSkipLocked
)

// LockingClause holds one parsed `FOR { UPDATE | SHARE } [ OF
// table_name [, …] ] [ NOWAIT | SKIP LOCKED ]` tail. PostgreSQL
// allows multiple locking clauses per SELECT (each with its own OF
// list and wait policy) so we store them as an ordered slice on
// SelectStmt.
//
// Targets is empty when no `OF` list was supplied — the lock
// applies to every range variable in the FROM clause; otherwise
// each name must resolve to a FROM-clause alias / table at
// analyze time.
type LockingClause struct {
	pos        int
	Strength   LockStrength
	Targets    []string
	WaitPolicy LockWaitPolicy
	// names are the Targets as written, with schema and position.
	names []RangeVar `dump:"omitempty"`
}

// LockedOperand is SetOpOperand with the locking clauses written behind its
// parentheses (insertSelectOptions).
func (s *SelectStmt) LockedOperand() *SelectStmt {
	if len(s.Locking) == 0 {
		return s.SetOpOperand
	}
	op := *s.SetOpOperand
	op.Locking = append(op.Locking[:len(op.Locking):len(op.Locking)], s.Locking...)
	return &op
}

// Target is the i-th name behind OF as it was written.
func (c *LockingClause) Target(i int) RangeVar {
	if i < len(c.names) {
		return c.names[i]
	}
	return RangeVar{pos: c.pos, Name: c.Targets[i]}
}

// String is LCS_asString.
func (s LockStrength) String() string {
	switch s {
	case LockStrengthForNoKeyUpdate:
		return "FOR NO KEY UPDATE"
	case LockStrengthForShare:
		return "FOR SHARE"
	case LockStrengthForKeyShare:
		return "FOR KEY SHARE"
	}
	return "FOR UPDATE"
}

// Pos returns the position of the leading `FOR` keyword.
func (c *LockingClause) Pos() int { return c.pos }

type SelectStmt struct {
	pos      int
	With     *WithClause
	Distinct bool
	// DistinctOn holds the expression list from DISTINCT ON (expr [, ...]).
	// When non-nil, s.Distinct is false. The planner resolves these
	// expressions to surface unknown-column errors. M0097-regress.
	DistinctOn []Expr
	Targets    []ResTarget
	// From keeps a flattened range-var list for v0 planner
	// compatibility.
	From []RangeVar
	// FromExprs preserves explicit JOIN structure.
	FromExprs []FromExpr
	Where     Expr // nil when absent
	GroupBy   []Expr
	Having    Expr
	OrderBy   []SortBy
	Limit     Expr // nil when absent; integer expression in v0
	Offset    Expr // nil when absent
	// WithTies is true when `FETCH FIRST n ROWS WITH TIES` was used.
	// M0097-0042: returns additional rows tied on the ORDER BY key.
	WithTies bool
	SetOp    *SetOpClause
	// Parenthesized is set when EVERYTHING this SelectStmt holds — its
	// target list, its SetOp chain and its own ORDER BY / LIMIT / OFFSET —
	// was written inside one pair of parentheses, with nothing appended
	// after the closing ')'. Two consumers rely on it: the parser's
	// lift-from-right-branch rule (a parenthesised branch keeps its own
	// sort/limit, M0097-0042) and the planner, which stops flattening at
	// such a branch because the user grouped it explicitly.
	//
	// When text DOES follow the ')', the parser builds a grouping node
	// instead (see SetOpOperand) and this flag stays false on it.
	Parenthesized bool
	// SetOpOperand makes this SelectStmt a GROUPING node: it stands for the
	// parenthesised set-op operand `( SetOpOperand )` and has no Targets /
	// From / Where of its own. Its value IS the operand's value; its own
	// SetOp / OrderBy / Limit / Offset slots carry whatever was written
	// AFTER the closing ')'. An operand without a SetOp, sort, limit, WITH or
	// FOR of its own needs no such node: the parentheses mean nothing there.
	//
	// This is what makes goopg's set-op AST a TREE rather than a linked
	// list. PostgreSQL needs no flag at all here: `select_with_parens` is a
	// leaf operand of `select_clause` in gram.y, so a set-operator, ORDER BY
	// or LIMIT written after the ')' necessarily attaches to a node ABOVE the
	// parenthesised query and transformSetOperationStmt()
	// (postgres/src/backend/parser/analyze.c) always receives a proper tree.
	// goopg used to append that trailing text into the parenthesised query's
	// OWN chain and then describe the damage with three annotations —
	// ParenBranches (M0125-0006), InnerSegmentCount (M0097-0044) and
	// InnerSortLimit (M0125-0017). Two PG behaviours were unreachable that
	// way, because head branch and whole compound shared one OrderBy/Limit
	// slot: `(A ORDER BY 1 LIMIT 2) UNION ALL (C) ORDER BY 1 DESC` lost the
	// outer sort, and `((A ORDER BY 1 LIMIT 2) UNION ALL C) LIMIT 1` lost the
	// inner LIMIT. A grouping node gives each its own node, and all three
	// annotations are retired. M0125-0020.
	SetOpOperand *SelectStmt
	// Locking holds parsed `FOR UPDATE / FOR SHARE [OF …]
	// [NOWAIT | SKIP LOCKED]` clauses (M0021-0001). Empty for
	// every pre-M0021 SELECT — preserves byte-for-byte
	// invariance across the existing parser/planner test suite.
	Locking []*LockingClause
	// ValuesRows is set when this SelectStmt represents a bare
	// `VALUES (r1), (r2), ...` statement (used as a subquery source
	// in FROM, e.g. `FROM (VALUES ...) t(col)`). When set, Targets
	// and From are empty. M0097-0003.
	ValuesRows [][]Expr
	// WindowClause holds the named window definitions from a trailing
	// `WINDOW name AS (...), ...` clause (M0020 named-window slice).
	// Referenced from a FuncCall's `OVER name` tail via WindowDef.RefName;
	// the analyzer resolves the reference by copying the matching
	// definition's PartitionBy/OrderBy into the referencing WindowDef.
	WindowClause []NamedWindowDef
	// GroupingSets is non-nil when the GROUP BY clause used GROUPING
	// SETS / ROLLUP / CUBE. GroupBy still holds the flattened union of
	// every expression referenced by any generated set (so pre-existing
	// consumers — analyzer resolution, FOR UPDATE's "not allowed with
	// GROUP BY" check, positional GROUP BY — keep working unmodified);
	// GroupingSets carries the actual expanded set list, which the planner
	// lowers into a single grouping-sets Aggregate node (M0125-0048; it
	// used to rewrite it into a UNION ALL of plain-GROUP-BY branches).
	// M0122-0004.
	GroupingSets *GroupingSetsSpec
}

// GroupingSetsSpec is the fully expanded form of a GROUP BY clause that
// used GROUPING SETS / ROLLUP / CUBE. SQL:1999 §7.9 defines the result of
// such a clause as equivalent to grouping by each listed set independently
// and taking the UNION ALL of the results. goopg computes that result the
// way PostgreSQL does — one pass over the source, one hash table per set
// (see prepareGroupingSets in internal/planner).
type GroupingSetsSpec struct {
	pos int
	// Flattened records that the planner has already rewritten the owning
	// statement's GroupBy list into the deduplicated union of Sets.
	// planSelect re-enters on the head operand of a set-op chain, so the
	// rewrite has to be idempotent. M0125-0048.
	Flattened bool
	// Items is the clause as it was written.
	Items []*GroupingSet
	// Distinct is GROUP BY DISTINCT: equal sets of the expansion count once.
	Distinct bool
	// Sets holds one entry per generated grouping set: the list of
	// original GROUP BY expressions active in that set. ROLLUP(a,b,c)
	// expands to the n+1 prefixes {a,b,c},{a,b},{a},{}; CUBE(a,b,c)
	// expands to all 2^n subsets; an explicit GROUPING SETS(...) list is
	// taken verbatim. Multiple comma-separated grouping elements (plain
	// columns and/or constructs) combine via cross product, e.g.
	// `GROUP BY a, ROLLUP(b, c)` = {a} x {[b,c],[b],[]}.
	Sets [][]Expr
}

func (g *GroupingSetsSpec) Pos() int { return g.pos }

type GroupingSetKind uint8

const (
	GroupingSetSimple GroupingSetKind = iota // Exprs, or () without any
	GroupingSetRollup
	GroupingSetCube
	GroupingSetSets
)

// GroupingSet is one element of a GROUP BY clause with grouping sets.
type GroupingSet struct {
	Kind  GroupingSetKind
	Exprs []Expr
	Items []*GroupingSet
}

// NamedWindowDef is one `name AS (window_definition)` item from a
// SELECT statement's WINDOW clause.
type NamedWindowDef struct {
	Name string
	Def  *WindowDef
}

func (s *SelectStmt) Pos() int  { return s.pos }
func (s *SelectStmt) stmtNode() {}

// InsertStmt — `[WITH ...] INSERT INTO target [(col, …)]
//
//	VALUES (val, …) [, …] [ON CONFLICT …] [RETURNING target_list]`.
//
// v0 supports literal VALUES rows only; `INSERT … SELECT` is
// deferred. The optional `With` field (M0016-0001) is nil when no
// WITH clause precedes the INSERT. The optional `OnConflict` field
// (M0017-0001) is nil when no ON CONFLICT clause is present —
// existing INSERT call sites are byte-for-byte unchanged.
type InsertStmt struct {
	pos     int
	With    *WithClause
	Target  RangeVar
	Columns []string    // empty when no column list — INSERT defaults to declared order
	// ColumnPos has the positions of Columns.
	ColumnPos []int
	// ColumnPaths has the parts of Columns that the values go to (`(a[1], f.x)`), nil if
	// all are whole columns.
	ColumnPaths [][]Indirection `dump:"omitempty"`
	Rows    [][]Expr    // each row is a parenthesised tuple; nil when Select != nil or DefaultValues
	Select  *SelectStmt // INSERT … SELECT support (M0096-0006); nil when Rows != nil
	// DefaultValues is true for `INSERT INTO t DEFAULT VALUES` — the
	// all-defaults form. Mutually exclusive with Rows/Select; Rows stays
	// nil at parse time. The planner expands this into a single row of
	// DefaultMarkers sized to the target's insertable columns. M0103-0007
	// rung 17.
	DefaultValues bool
	Overriding    OverridingKind `dump:"omitempty"`
	// Written is how many columns the rows had before the planner added those
	// that take their default; 0 if it added none.
	Written    int `dump:"omitempty"`
	OnConflict *OnConflictClause
	Returning     []ResTarget
	// ReturningOptions are the entries of RETURNING WITH (…).
	ReturningOptions []ReturningOption `dump:"omitempty"`
}

// ReturningOption is another name for the row before the change (OLD) or after
// it (NEW) in a RETURNING list.
type ReturningOption struct {
	pos  int
	New  bool
	Name string
}

func (o ReturningOption) Pos() int { return o.pos }

// returningClause is a RETURNING clause for the grammar.
type returningClause struct {
	options []ReturningOption
	targets []ResTarget
}

// OnConflictAction enumerates the action the conflict resolver runs
// when an inserted row collides with an existing one. Mirrors
// upstream's `OnConflictAction` enum (parsenodes.h).
type OnConflictAction int

const (
	// OnConflictNone is the zero value reserved for "no ON
	// CONFLICT clause" — InsertStmt.OnConflict==nil — so a stray
	// zero-value OnConflictClause never gets misread as a valid
	// action.
	OnConflictNone OnConflictAction = iota
	// OnConflictNothing — `ON CONFLICT … DO NOTHING`. Skips
	// conflicting rows silently.
	OnConflictNothing
	// OnConflictUpdate — `ON CONFLICT … DO UPDATE SET … [WHERE …]`.
	// Re-applies the SET assignments to the existing row.
	OnConflictUpdate
)

// OnConflictTarget is the conflict-arbiter spec: which unique
// constraint or set of columns participates in conflict detection.
// Exactly one of (Columns, Constraint) is populated for the two
// upstream forms; both nil/empty means the no-target shape
// `ON CONFLICT DO NOTHING`. The constraint-name form lands as Stage
// B in M0017; the parser already accepts it so the AST shape is
// stable across stages.
type OnConflictTarget struct {
	pos     int
	Columns []string // populated for `ON CONFLICT (col [, col, …])`
	// Exprs holds the parsed expression for expression-based conflict columns
	// (e.g. lower(key)). Parallel to Columns: Exprs[i] is non-nil when
	// Columns[i] == "" (expression column); nil for plain column names.
	Exprs      []Expr
	Constraint string // populated for `ON CONFLICT ON CONSTRAINT name`
	// Where holds the optional partial-index predicate from
	// `ON CONFLICT (cols) WHERE predicate`. nil when absent.
	Where Expr
}

// Pos returns the position of the leading token of the target
// (the `(` for the column-list form or `ON` for the constraint-name
// form).
func (t OnConflictTarget) Pos() int { return t.pos }

// OnConflictClause holds the parsed `ON CONFLICT …` tail of an
// INSERT statement. Target is nil for the no-target `ON CONFLICT
// DO NOTHING` form. UpdateSet / UpdateWhere are populated only when
// Action == OnConflictUpdate.
type OnConflictClause struct {
	pos         int
	Target      *OnConflictTarget
	Action      OnConflictAction
	UpdateSet   []UpdateAssign // populated when Action == OnConflictUpdate
	UpdateWhere Expr           // optional; nil when no WHERE follows the SET list
}

// Pos returns the position of the leading `ON` token.
func (c *OnConflictClause) Pos() int { return c.pos }

func (s *InsertStmt) Pos() int  { return s.pos }
func (s *InsertStmt) stmtNode() {}

// Indirection is a step from a column to a part of it that a statement assigns to
// (gram.y indirection_el): a field, `*` or a subscript, whose Base is nil.
type Indirection struct {
	Field     string              `dump:"omitempty"`
	Star      bool                `dump:"omitempty"`
	Subscript *ArraySubscriptExpr `dump:"omitempty"`
}

// UpdateAssign is one `column = expr` pair in an UPDATE SET clause.
type UpdateAssign struct {
	pos     int
	Column  string        // single-column form: "col = expr"
	Path    []Indirection `dump:"omitempty"` // the part of Column assigned to: "col[1].f = expr"
	Columns []string      // multi-column form: "(c1, c2, …) = (e1, e2, …)"
	// ColumnPos and ColumnPaths are those of Columns, as in InsertStmt.
	ColumnPos   []int           `dump:"omitempty"`
	ColumnPaths [][]Indirection `dump:"omitempty"`
	Expr        Expr            // RHS: single expr, or *RowExpr for multi-column form
}

// AssignTarget is a column that a SET clause assigns to, or the part of it at Path.
type AssignTarget struct {
	Column string
	Pos    int
	Path   []Indirection
}

// Targets lists the columns of the clause.
func (a *UpdateAssign) Targets() []AssignTarget {
	if len(a.Columns) == 0 {
		return []AssignTarget{{a.Column, a.pos, a.Path}}
	}
	out := make([]AssignTarget, len(a.Columns))
	for i, c := range a.Columns {
		out[i] = AssignTarget{Column: c, Pos: a.pos}
		if i < len(a.ColumnPos) {
			out[i].Pos = a.ColumnPos[i]
		}
		if i < len(a.ColumnPaths) {
			out[i].Path = a.ColumnPaths[i]
		}
	}
	return out
}

func (a UpdateAssign) Pos() int { return a.pos }

// UpdateStmt — `[WITH ...] UPDATE target SET col = expr [, …]
//
//	[FROM from_list] [WHERE expr] [RETURNING target_list]`.
//
// The optional `With` field (M0016-0001) is nil when no WITH clause
// precedes the UPDATE. The optional `From` field (M0097-0065) holds
// the FROM-clause tables that provide additional columns for SET and
// WHERE expressions (PostgreSQL non-standard extension).
type UpdateStmt struct {
	pos       int
	With      *WithClause
	Target    RangeVar
	Set       []UpdateAssign
	From      []RangeVar // FROM-clause tables (nil when absent). M0097-0065.
	Where     Expr       // nil when absent
	CurrentOf string     // cursor name for WHERE CURRENT OF cursor. M0097-0069.
	Returning []ResTarget
	// ReturningOptions are the entries of RETURNING WITH (…).
	ReturningOptions []ReturningOption `dump:"omitempty"`
}

func (s *UpdateStmt) Pos() int  { return s.pos }
func (s *UpdateStmt) stmtNode() {}

// DeleteStmt — `[WITH ...] DELETE FROM target [WHERE expr]
//
//	[RETURNING target_list]`. USING-clause joins in DELETE are
//
// deferred. The optional `With` field (M0016-0001) is nil when no
// WITH clause precedes the DELETE.
type DeleteStmt struct {
	pos       int
	With      *WithClause
	Target    RangeVar
	Using     []RangeVar // USING-clause tables (nil when absent). M0097-0076.
	Where     Expr       // nil when absent
	CurrentOf string     // cursor name for WHERE CURRENT OF cursor. M0097-0069.
	Returning []ResTarget
	// ReturningOptions are the entries of RETURNING WITH (…).
	ReturningOptions []ReturningOption `dump:"omitempty"`
}

func (s *DeleteStmt) Pos() int  { return s.pos }
func (s *DeleteStmt) stmtNode() {}

// ColumnType is the textual type spec on a column or function arg.
// Args are the optional parameter list — `char(22)` carries [22],
// `numeric(10,2)` carries [10, 2]. Schema-qualified type names
// (e.g. `pg_catalog.int4`) populate Schema.
type ColumnType struct {
	pos     int
	Schema  string
	Name    string
	Args    []int64
	IsArray bool // true if type has [] array suffix (e.g. int[], text[]); M0097-0071
	// OfColumn is the name of a column whose type this is (`t.a%TYPE`).
	OfColumn []string `dump:"omitempty"`
}

func (c ColumnType) Pos() int { return c.pos }

// ColumnDef is one column declaration in CREATE TABLE.
// FKAction describes the referential action for ON DELETE / ON UPDATE.
// M0096-0011.
type FKAction int

const (
	FKActionNoAction   FKAction = iota // NO ACTION (default; deferrable)
	FKActionRestrict                   // RESTRICT (always immediate)
	FKActionCascade                    // CASCADE
	FKActionSetNull                    // SET NULL
	FKActionSetDefault                 // SET DEFAULT
)

type ColumnDef struct {
	pos     int
	collatePos int `dump:"-"`
	Name    string
	Type    ColumnType
	NotNull bool
	Primary bool // inline `PRIMARY KEY` constraint
	// KeyConstraintPos is the position of the inline PRIMARY KEY, UNIQUE or
	// REFERENCES constraint, for errors about it.
	KeyConstraintPos int
	Unique  bool // inline `UNIQUE` constraint
	// UniqueNullsNotDistinct is true when an inline column UNIQUE was declared
	// `UNIQUE NULLS NOT DISTINCT` (PostgreSQL 15+). It is threaded into
	// catalog.Index.NullsNotDistinct so pg_get_constraintdef re-emits the
	// clause. Only meaningful when Unique is true. DU-002 slice 136.
	UniqueNullsNotDistinct bool
	// UniqueConstraintName is the explicit constraint name from an inline named
	// column UNIQUE (`a int CONSTRAINT myname UNIQUE`). Empty for the anonymous
	// form, in which case the backing index name is auto-generated
	// (`tbl_col_key`). Only meaningful when Unique is true. DU-002 slice 137.
	UniqueConstraintName string
	// UniqueDeferrable / UniqueInitiallyDeferred capture a `[NOT] DEFERRABLE
	// [INITIALLY DEFERRED | INITIALLY IMMEDIATE]` trailer on an inline column
	// UNIQUE constraint (`a int UNIQUE DEFERRABLE INITIALLY DEFERRED`). They
	// thread onto the backing catalog.Index so pg_get_constraintdef / pg_dump
	// re-emit the clause and pg_constraint emits condeferrable/condeferred.
	// INITIALLY DEFERRED implies DEFERRABLE; IMMEDIATE is the default (both
	// false). Only meaningful when Unique is true. Dump-fidelity only — deferred
	// CHECKING is not implemented (constraints enforced per-row). DU-002 slice 141.
	UniqueDeferrable        bool
	UniqueInitiallyDeferred bool
	// PrimaryDeferrable / PrimaryInitiallyDeferred capture a `[NOT] DEFERRABLE
	// [INITIALLY DEFERRED | INITIALLY IMMEDIATE]` trailer on an inline column
	// PRIMARY KEY constraint (`a int PRIMARY KEY DEFERRABLE INITIALLY DEFERRED`).
	// They thread onto the backing catalog.Index so pg_get_constraintdef / pg_dump
	// re-emit the clause and pg_constraint emits condeferrable/condeferred.
	// INITIALLY DEFERRED implies DEFERRABLE; IMMEDIATE is the default (both
	// false). Only meaningful when Primary is true. Dump-fidelity only — deferred
	// CHECKING is not implemented (constraints enforced per-row). DU-002 slice 142.
	PrimaryDeferrable        bool
	PrimaryInitiallyDeferred bool
	// GeneratedAlways is true for `GENERATED ALWAYS AS (expr) STORED` columns.
	// M0096-0008.
	GeneratedAlways bool
	// GeneratedExpr holds the raw SQL expression text (without surrounding parens)
	// for a generated column. Empty for ordinary columns.
	GeneratedExpr string
	// GeneratedVirtual is true when the generated column is declared VIRTUAL
	// (explicitly, or implicitly via the bare `GENERATED ALWAYS AS (expr)` form,
	// whose PG18 default is VIRTUAL); false for an explicit STORED. M0110-0001
	// (DU-002 slice 194).
	GeneratedVirtual bool
	// IdentityColumn is true for `GENERATED [ALWAYS|BY DEFAULT] AS IDENTITY` columns.
	// The sequence is registered during CREATE TABLE; INSERT uses nextval() as default.
	IdentityColumn bool
	// IdentityAlways is true when the identity generation is ALWAYS (vs BY DEFAULT).
	// ALWAYS means user-provided values are rejected; BY DEFAULT allows them.
	IdentityAlways bool
	// IdentityStart is the START WITH value from the sequence options clause, or 0
	// to use the type-default start (1 for ascending sequences). M0097-0024.
	IdentityStart int64
	// IdentityIncrement/Min/Max/Cache hold the remaining sequence options from an
	// identity column's `(sequence_options)` clause (nil = not given → type/PG
	// default). IdentityCycle records the CYCLE flag. These thread to the backing
	// sequence so pg_dump's `ADD GENERATED ... AS IDENTITY (...)` round-trips the
	// non-default options (INCREMENT BY, MINVALUE, MAXVALUE, CACHE, CYCLE), not
	// just START WITH. DU-002 (pg_dump 002–010).
	IdentityIncrement *int64
	IdentityMin       *int64
	IdentityMax       *int64
	IdentityCache     *int64
	IdentityCycle     bool
	// IdentityHasStart tells START WITH 0 from no START.
	IdentityHasStart bool `dump:"omitempty"`
	// SEQUENCE NAME, and "logged" or "unlogged".
	IdentitySequence ObjectName `dump:"omitempty"`
	IdentityLogged   string     `dump:"omitempty"`

	// DefaultExpr holds the parsed AST of the column's DEFAULT clause when
	// one was given (`col INT DEFAULT 0`). nil for columns without a DEFAULT.
	// M0103-0007 rung 13.
	DefaultExpr Expr

	// FK fields — populated when the column has an inline REFERENCES clause.
	// M0096-0011.
	RefTable            ObjectName
	RefColumns          []string // empty = use parent PK
	OnDelete            FKAction
	OnUpdate            FKAction
	// OnDeleteSetCols restricts an `ON DELETE SET NULL|DEFAULT` action to a
	// subset of the FK's referencing columns (PG15 confdelsetcols). Empty = all
	// columns. DU-002 slice 311.
	OnDeleteSetCols     []string
	FKDeferrable        bool
	FKInitiallyDeferred bool
	// FKMatchFull is true for an inline `REFERENCES … MATCH FULL` clause. MATCH
	// SIMPLE (the default) and the unimplemented MATCH PARTIAL leave it false.
	// Threaded into catalog.ForeignKey so pg_constraint.confmatchtype='f' and
	// pg_get_constraintdef re-emit ` MATCH FULL`. DU-002 slice 309.
	FKMatchFull bool
	// FKNotValid/FKNotEnforced mirror AlterTableAction's NotValid/FKNotEnforced
	// for an inline `REFERENCES … NOT VALID` / `NOT ENFORCED` trailer at
	// CREATE TABLE time (PG18 for NOT ENFORCED). DU-002 slice 432.
	FKNotValid    bool
	FKNotEnforced bool

	// CheckExpr holds the raw SQL expression for an inline CHECK constraint.
	// M0097-0014.
	CheckExpr string
	// CheckConstraintName holds the user-given name when the inline CHECK is
	// written with an explicit `CONSTRAINT <name>` prefix
	// (`a int CONSTRAINT myname CHECK (a > 0)`). Empty for the anonymous form,
	// in which case the constraint is auto-named (<table>_<col>_check). Only
	// meaningful when CheckExpr is non-empty. M0134-0002 slice S02.
	CheckConstraintName string
	// NotNullNoInherit is true when the NOT NULL constraint carries NO INHERIT
	// (PG18: `c int NOT NULL NO INHERIT`). goopg v0 tracks the flag to emit
	// the partitioned-table error for LIKE INCLUDING ALL. M0097-0023.
	NotNullNoInherit bool
	// NotNullConstraintName holds the user-given name when the inline NOT NULL is
	// written with an explicit `CONSTRAINT <name>` prefix
	// (`c int CONSTRAINT myname NOT NULL [NO INHERIT]`). When this differs from
	// PG's auto-name (<table>_<col>_not_null), pg_dump re-emits the inline
	// `CONSTRAINT <name> NOT NULL` form rather than a bare `NOT NULL`. Empty for
	// the common unnamed case. DU-002 slice 273.
	NotNullConstraintName string
	// NotNullExplicit is true when the column carries at least one literal
	// column-level `NOT NULL` (or `CONSTRAINT name NOT NULL`) clause — as
	// opposed to NotNull being true only because of an implied source
	// (PRIMARY KEY, SERIAL, IDENTITY) with no literal NOT NULL keyword.
	// parseColumnConstraintList resolves stacked column-level NOT NULL
	// clauses (PG's parse_utilcmd.c:transformColumnDefinition algorithm) into
	// this single flag plus NotNullConstraintName/NotNullNoInherit; the
	// executor's table-level merge (heap.c:AddRelationNotNullConstraints)
	// needs to distinguish an explicit occurrence from a merely-implied one
	// when building its per-column entry list. M0134-0005k.
	NotNullExplicit bool
	// CheckNoInherit is true when the inline CHECK constraint carries NO INHERIT.
	// Stored so LIKE INCLUDING ALL can error on partitioned tables. M0097-0023.
	CheckNoInherit bool
	// CheckNotEnforced is true when the inline CHECK constraint carries a
	// `NOT ENFORCED` trailer (PG18 conenforced='f'). pg_get_constraintdef
	// appends a trailing ` NOT ENFORCED` for such a constraint (taking
	// precedence over NOT VALID in the rendered text — PG considers validated
	// status irrelevant once a constraint isn't enforced). DU-002 slice 430.
	CheckNotEnforced bool
	// Compression is the per-column TOAST compression method from an inline
	// `COMPRESSION <method>` clause (`col text COMPRESSION lz4`) — "pglz" or
	// "lz4". Empty when no method was written. Threaded onto catalog.Column.
	// Compression purely so the column round-trips through pg_dump (goopg does
	// not actually TOAST/compress). DU-002 slice 183.
	Compression string
	// Storage is the per-column storage mode from an inline `STORAGE <mode>`
	// clause (`col text STORAGE plain`) — "plain", "external", "extended", or
	// "main". Empty when no clause was written. Threaded onto
	// catalog.Column.Storage so the synthesized pg_attribute row reports
	// attstorage and pg_dump re-emits a SET STORAGE clause when it differs
	// from the type default (goopg does not actually TOAST). The requested
	// mode is validated against the type's intrinsic storage at CREATE TABLE
	// time (GetAttributeStorage, tablecmds.c:22082-22112). M0134-0002 C2
	// slice 9.
	Storage string
	// Collation is the collation name from an inline `COLLATE <name>` clause
	// (`col text COLLATE "C"`). Empty when none was written. Stored as the bare
	// (last-component, unquoted) collation name — e.g. "C", "POSIX", "ucs_basic".
	// Threaded onto catalog.Column.Collation so the synthesized pg_attribute
	// row reports the chosen attcollation and pg_dump re-emits the COLLATE
	// clause. DU-002 slice 188.
	Collation       string
	CollationSchema string `dump:"omitempty"`
	// FDWOptions holds the raw `name value` pairs from a per-column
	// `OPTIONS ( name 'value', … )` clause on a CREATE FOREIGN TABLE column
	// (`c1 int OPTIONS (column_name 'col1')`). Threaded onto
	// catalog.Column.FDWOptions so the
	// synthesized pg_attribute row reports attfdwoptions and pg_dump re-emits
	// `ALTER FOREIGN TABLE ONLY ... ALTER COLUMN ... OPTIONS (...)`. Empty for
	// every non-foreign-table column. DU-002 slice 418.
	FDWOptions []FDWOptionChange
	// Constraints holds the CHECK, key and FOREIGN KEY constraints of the
	// column as written. The fields above have the first one of each kind.
	Constraints []TableConstraint `dump:"omitempty"`
	// Conflict is the first contradiction in the constraints, such as two
	// defaults.
	Conflict *ColumnConflict `dump:"omitempty"`
}

// TableConstraint is a CHECK, PRIMARY KEY, UNIQUE, EXCLUDE or FOREIGN KEY
// constraint of a table or a column. One of the pointers is set.
type TableConstraint struct {
	Pos        int
	Check      *PartitionCheckConstraint
	Key        *TableConstraintDef
	ForeignKey *TableForeignKeyDef
}

// ColumnConflict is an error of transformColumnDefinition. The table that the
// message names is known where the statement runs.
type ColumnConflict struct {
	Pos  int
	What string // the message up to " for column"
}

func (c ColumnDef) Pos() int { return c.pos }

// TableConstraintDef describes a named UNIQUE or PRIMARY KEY table-level constraint
// that may carry INCLUDE covering columns. Used in CreateTableStmt.NamedConstraints.
type TableConstraintDef struct {
	Name           string   // constraint/index name
	Columns        []string // key columns
	IncludeColumns []string // non-key covering columns from INCLUDE (…)
	IsPrimary      bool     // true for PRIMARY KEY, false for UNIQUE
	IsExclusion    bool     // true for EXCLUDE USING constraints
	ExclusionOp    string   // per-column operator (e.g. "=") for single-column EXCLUDE
	Method         string   // index method for EXCLUDE (e.g. "btree")
	// NullsNotDistinct is true when a UNIQUE constraint was declared
	// `UNIQUE NULLS NOT DISTINCT (…)` (PostgreSQL 15+): NULL key values are
	// treated as equal for uniqueness. Threads to the backing index's
	// catalog.Index.NullsNotDistinct so pg_get_constraintdef re-emits it.
	// DU-002 slice 135.
	NullsNotDistinct bool
	// Deferrable / InitiallyDeferred capture a `[NOT] DEFERRABLE [INITIALLY
	// DEFERRED | INITIALLY IMMEDIATE]` trailer on a named table-level UNIQUE
	// constraint. They thread onto the backing catalog.Index so
	// pg_get_constraintdef / pg_dump re-emit the clause and pg_constraint emits
	// condeferrable/condeferred. INITIALLY DEFERRED implies DEFERRABLE; IMMEDIATE
	// is the default (both false). Dump-fidelity only — deferred CHECKING is not
	// implemented (constraints are enforced per-row). DU-002 slice 140.
	Deferrable        bool
	InitiallyDeferred bool
	// ExclusionWhere is the optional `WHERE (predicate)` of a partial EXCLUDE
	// constraint (`EXCLUDE USING method (col WITH op) WHERE (pred)`, PG partial
	// exclusion). nil when absent. Threads onto the backing index's
	// catalog.Index.Predicate/PredicateString so pg_get_constraintdef /
	// pg_dump re-emit ` WHERE (pred)` (pg_get_indexdef_worker, ruleutils.c:1564)
	// and the restored constraint stays partial. DU-002 slice 310.
	ExclusionWhere Expr
	// IndexTablespace is gram.y OptConsTableSpace on a PRIMARY KEY, UNIQUE or
	// EXCLUDE constraint of CREATE TABLE: `USING INDEX TABLESPACE name`, the
	// tablespace of the constraint's index ("" = the default). M0150-0101.
	IndexTablespace string `dump:"omitempty"`
	// WithoutOverlaps is gram.y's WITHOUT OVERLAPS on a PRIMARY KEY or UNIQUE
	// constraint: the last column is a range or multirange that must not
	// overlap among rows equal in the others (a temporal key). M0110-0001j.
	WithoutOverlaps bool `dump:"omitempty"`
}

// TableForeignKeyDef describes a table-level FOREIGN KEY constraint, e.g.
// `FOREIGN KEY (a, b) REFERENCES t (x, y) ON DELETE CASCADE`. This is the
// multi-column sibling of the inline-on-column REFERENCES clause (whose fields
// live on ColumnDef). Used in CreateTableStmt.TableForeignKeys. DU-002 slice 53.
type TableForeignKeyDef struct {
	Name              string     // explicit CONSTRAINT name; "" when anonymous
	Columns           []string   // referencing (local) columns
	RefTable          ObjectName // referenced table
	RefColumns        []string   // referenced columns; empty = referenced table's PK
	OnDelete          FKAction   // referential action for ON DELETE (default NO ACTION)
	OnUpdate          FKAction   // referential action for ON UPDATE (default NO ACTION)
	// OnDeleteSetCols restricts an `ON DELETE SET NULL|DEFAULT` action to a
	// subset of Columns (PG15 confdelsetcols); empty = all columns. DU-002 slice 311.
	OnDeleteSetCols   []string
	Deferrable        bool
	InitiallyDeferred bool
	// MatchFull is true for `… MATCH FULL`; MATCH SIMPLE (default) leaves it
	// false. Threaded into catalog.ForeignKey for confmatchtype round-trip. DU-002 slice 309.
	MatchFull bool
	// NotValid/NotEnforced mirror AlterTableAction's NotValid/FKNotEnforced for
	// a table-level `FOREIGN KEY (...) REFERENCES ... NOT VALID` / `NOT
	// ENFORCED` trailer at CREATE TABLE time (PG18 for NOT ENFORCED). DU-002
	// slice 432.
	NotValid    bool
	NotEnforced bool
}

// OnCommit* are the values of CreateTableStmt.OnCommit. The zero value ""
// (no clause, or an explicit ON COMMIT PRESERVE ROWS) is the default no-op.
// Mirrors PG's OnCommitAction enum (gram.y OnCommitOption; commands/tablecmds.c:118).
// M0134-0072.
const (
	OnCommitNone       = ""           // no clause, or ON COMMIT PRESERVE ROWS (default no-op)
	OnCommitDeleteRows = "delete rows" // ON COMMIT DELETE ROWS
	OnCommitDrop       = "drop"        // ON COMMIT DROP
)

// CreateTableStmt — `CREATE [UNLOGGED] TABLE [IF NOT EXISTS] name
//
//	(column_def [, …]) [WITH (option = value [, …])]`. Foreign keys,
//
// CHECK constraints, partitioning, and inheritance are deferred.
type CreateTableStmt struct {
	pos         int
	IfNotExists bool
	Unlogged    bool
	Temporary   bool // SET when CREATE TEMP TABLE is used. M0097-0003.
	Name        ObjectName
	Columns     []ColumnDef
	// PrimaryKey holds the column names from a table-level
	// `PRIMARY KEY (a, b)` clause. Inline-on-column primary keys live
	// on ColumnDef.Primary instead.
	PrimaryKey []string
	// With carries the option list from `WITH (k = v, …)`. We keep it
	// as a string→string map; the analyzer interprets known options
	// (fillfactor, autovacuum_*, …) and rejects the rest.
	With     map[string]string
	WithOIDS bool // true when WITH OIDS or WITH (oids[=true]) is present
	// PartitionBy is non-nil when `PARTITION BY {LIST|RANGE|HASH} (col, …)` is present.
	// M0096-0007.
	PartitionBy *PartitionByClause
	// PartitionOf is non-nil for `CREATE TABLE child PARTITION OF parent FOR VALUES …`.
	// M0096-0007.
	PartitionOf *PartitionOfClause
	// AccessMethod is the `USING am` table_access_method_clause ("" when
	// absent: the executor then applies the partitioned parent's relam or
	// default_table_access_method, as DefineRelation does). M0110-0001d.
	AccessMethod string
	// Inherits lists the parent table names from `INHERITS (parent, …)`.
	// M0096-0009 will use these; for now the field is populated so the
	// syntax is accepted and the executor can create the child table.
	Inherits []ObjectName
	// OfType is non-nil for a typed table `CREATE TABLE name OF type_name`.
	// The table's columns are derived from the named composite type and
	// pg_class.reloftype is set to the type's OID, so pg_dump re-emits the
	// `OF type_name` form (suppressing the column list). DU-002 slice 374.
	OfType *ObjectName
	// OfTypeColumnOptions holds per-column constraint overrides from the
	// optional `( column_name WITH OPTIONS column_constraint [ ... ] [, ...] )`
	// list that may follow `OF type_name`. Each entry's Name matches a field
	// of the composite type named by OfType; Type is left zero since the
	// column's type is derived from the composite field, not redeclared here.
	// Table-level constraints in that same list are in the fields of an
	// ordinary CREATE TABLE. DU-002 slice 374 follow-up.
	OfTypeColumnOptions []ColumnDef
	// ColumnAliases holds the optional column-name list from
	// `CREATE TABLE name (col1, col2, …) AS SELECT …`. When non-nil its
	// length must not exceed the number of columns the SELECT returns; alias
	// names replace the derived column names left-to-right; remaining columns
	// keep their SELECT-derived names. M0097-0020.
	ColumnAliases []string
	// SelectSource is non-nil for `CREATE TABLE name AS SELECT …` (CTAS).
	// The table is created with columns derived from the SELECT result. M0096-0008.
	SelectSource *SelectStmt
	// ExecuteSource is non-nil for `CREATE TABLE name AS EXECUTE name(params)`.
	ExecuteSource *ExecuteStmt
	// WithNoData is true for `CREATE TABLE … AS … WITH NO DATA`.
	WithNoData bool
	// TableChecks holds raw SQL expressions from table-level CHECK constraints.
	// M0097-0014.
	TableChecks []string
	// TableCheckNoInherit is parallel to TableChecks: entry i is true when the
	// anonymous table-level CHECK at TableChecks[i] carries NO INHERIT. Tracked
	// per-check (not just the aggregate TableHasNoInheritCheck) so an anonymous
	// `CHECK (...) NO INHERIT` re-emits its suffix through pg_get_constraintdef
	// on dump. DU-002 slice 128.
	TableCheckNoInherit []bool
	// TableCheckNotEnforced is parallel to TableChecks: entry i is true when
	// the anonymous table-level CHECK at TableChecks[i] carries a
	// `NOT ENFORCED` trailer (PG18 conenforced='f'). DU-002 slice 430.
	TableCheckNotEnforced []bool
	// TableNamedChecks holds explicitly named table-level CHECK constraints,
	// e.g. `CONSTRAINT check_a CHECK (a > 0)`. M0097-0023.
	TableNamedChecks []PartitionCheckConstraint
	// KeyConstraintPos is the position of the first table-level PRIMARY KEY,
	// UNIQUE, EXCLUDE or FOREIGN KEY constraint, for errors about it.
	KeyConstraintPos int
	// TableUniques holds column-name lists from table-level UNIQUE (col1, col2)
	// constraints. Each entry is the list of columns for one UNIQUE clause.
	// Anonymous constraints only; named ones are in NamedConstraints. M0097-0028.
	TableUniques [][]string
	// TableUniqueIncludes holds the INCLUDE covering columns parallel to
	// TableUniques: TableUniqueIncludes[i] is the include list for TableUniques[i].
	// May be shorter than TableUniques if trailing entries have no INCLUDE. M0097-0023.
	TableUniqueIncludes [][]string
	// TableUniqueNullsNotDistinct is parallel to TableUniques:
	// TableUniqueNullsNotDistinct[i] is true when TableUniques[i] was declared
	// `UNIQUE NULLS NOT DISTINCT (…)` (PostgreSQL 15+). May be shorter than
	// TableUniques if trailing entries use the default NULLS DISTINCT.
	// DU-002 slice 135.
	TableUniqueNullsNotDistinct []bool
	// TableUniqueDeferrable / TableUniqueInitiallyDeferred are parallel to
	// TableUniques: entry [i] is true when TableUniques[i] was declared
	// `DEFERRABLE` / `DEFERRABLE INITIALLY DEFERRED`. May be shorter than
	// TableUniques when trailing entries use the NOT DEFERRABLE default.
	// pg_get_constraintdef re-emits the clause so pg_dump round-trips it.
	// DU-002 slice 139.
	TableUniqueDeferrable        []bool
	TableUniqueInitiallyDeferred []bool
	// PrimaryKeyInclude holds the INCLUDE covering columns for an anonymous
	// table-level PRIMARY KEY constraint. M0097-0023.
	PrimaryKeyInclude []string
	// PrimaryKeyDeferrable / PrimaryKeyInitiallyDeferred capture a `[NOT]
	// DEFERRABLE [INITIALLY DEFERRED | INITIALLY IMMEDIATE]` trailer on an
	// anonymous table-level PRIMARY KEY constraint (`PRIMARY KEY (a) DEFERRABLE
	// INITIALLY DEFERRED`). They thread onto the backing catalog.Index so
	// pg_get_constraintdef / pg_dump re-emit the clause and pg_constraint emits
	// condeferrable/condeferred. INITIALLY DEFERRED implies DEFERRABLE; IMMEDIATE
	// is the default (both false). Dump-fidelity only. DU-002 slice 142.
	PrimaryKeyDeferrable        bool
	PrimaryKeyInitiallyDeferred bool
	// SecondPrimaryKeyPos is the position of a second PRIMARY KEY, which is an
	// error, or 0.
	SecondPrimaryKeyPos int `dump:"omitempty"`
	// Constraints holds the constraints of the table and of its columns, all but
	// NOT NULL, as written. The other fields have them by their kinds.
	Constraints []TableConstraint `dump:"omitempty"`
	// NamedConstraints holds explicitly named UNIQUE/PRIMARY KEY/EXCLUDE constraints,
	// which may carry INCLUDE covering columns. The parser places named constraints
	// here so the executor can use the constraint name as the index name. M0097-0023.
	NamedConstraints []TableConstraintDef
	// TableExclusions holds anonymous EXCLUDE USING constraints (no CONSTRAINT name).
	// Named ones are folded into NamedConstraints. M0097-0023.
	TableExclusions []TableConstraintDef
	// TableForeignKeys holds table-level FOREIGN KEY constraints (both anonymous
	// and CONSTRAINT-named), e.g. `FOREIGN KEY (a, b) REFERENCES t (x, y)`. The
	// inline-on-column REFERENCES sibling lives on ColumnDef instead. DU-002 slice 53.
	TableForeignKeys []TableForeignKeyDef
	// TableHasNoInheritCheck is true when any table-level CHECK constraint carries
	// NO INHERIT. Partitioned tables reject such constraints. M0097-0023.
	TableHasNoInheritCheck bool
	// TableNotNullNames/TableNotNullCols/TableNotNullNoInherit hold table-level
	// NOT NULL constraints — `[CONSTRAINT name] NOT NULL colname [NO INHERIT]`
	// written as a *table* constraint element (parse_utilcmd.c:1071-1078),
	// distinct from a column-level NOT NULL (which lives on ColumnDef's
	// NotNullNoInherit/NotNullConstraintName/NotNullExplicit). Parallel slices
	// mirroring TableChecks/TableCheckNoInherit; TableNotNullNames[i] is ""
	// for the anonymous `NOT NULL col [NO INHERIT]` form. The executor merges
	// these against each column's own NOT NULL entry (heap.c:
	// AddRelationNotNullConstraints) to detect conflicting names/NO INHERIT
	// declarations. M0134-0005k.
	TableNotNullNames     []string
	TableNotNullCols      []string
	TableNotNullNoInherit []bool
	// LikeTables holds the source table names from LIKE clauses.
	// `CREATE TABLE t (LIKE src INCLUDING DEFAULTS)` copies src's columns. M0097-0069.
	// Deprecated: use BodyOrder for positional interleaving.
	LikeTables []ObjectName
	// BodyOrder tracks the order of explicit columns and LIKE clauses in the
	// CREATE TABLE body so the executor can interleave columns correctly.
	// Each element is either a column name (for explicit columns) or
	// "@@LIKE:schema.table" (for LIKE source_table clauses). M0097-0069.
	BodyOrder []string
	// ForeignServer holds the SERVER name from
	// `CREATE FOREIGN TABLE name (cols) SERVER srv [OPTIONS (...)]`. Empty for
	// an ordinary (non-foreign) table. DU-002 slice 417.
	ForeignServer string
	// ForeignOptions holds the table-level OPTIONS.
	ForeignOptions []FDWOptionChange
	// Tablespace holds the name from an optional `TABLESPACE name` clause.
	// Empty means unspecified (the table lands in the database's default
	// tablespace). M0122-0007.
	Tablespace string
	// OnCommit holds the action from an `ON COMMIT {PRESERVE ROWS|DELETE ROWS|DROP}`
	// clause on a CREATE [TEMP] TABLE. The zero value ("" — no clause, or
	// PRESERVE ROWS) is the default no-op; DELETE ROWS and DROP are captured so
	// the executor can register the end-of-transaction action (M0134-0072). The
	// non-temp guard (42P16) and the commit-time pass live in the executor.
	OnCommit string
}

func (s *CreateTableStmt) Pos() int  { return s.pos }
func (s *CreateTableStmt) stmtNode() {}

// PartitionByClause describes a PARTITION BY … clause.  M0096-0007.
type PartitionByClause struct {
	pos        int
	Method     string   // "LIST", "RANGE", or "HASH"
	MethodPos  int      // byte offset of the method token (e.g. "MAGIC" in `PARTITION BY MAGIC (a)`); M0134-0016b errposition
	KeyCols    []string // partition key column names; empty string for expression keys
	KeyColPos  []int    // byte offset of each KeyCols[i] column-reference token (0 for expression keys); M0134-0016b errposition
	KeyExprs   []Expr   // expression-based partition keys; nil for plain column keys (M0097-0023)
	OpClasses  []string // operator class per key col (empty string = default); M0097-0027
	Collations []string // per-key collation name ("" = default, i.e. not shown); M0097-0023
	// CollationSchemas has the schemas of the names that were written with one.
	CollationSchemas []string `dump:"omitempty"`
}

// PartitionOfClause describes a PARTITION OF parent FOR VALUES … clause.
// Only one of InValues, FromValues+ToValues, or Modulus+Remainder is populated.
// M0096-0007; HASH bounds added M0097-0015.
type PartitionOfClause struct {
	pos    int // of IN, FROM or WITH
	Parent ObjectName
	// LIST partitioning: FOR VALUES IN (v1, v2, …)
	InValues []Expr
	// RANGE partitioning: FOR VALUES FROM (lo) TO (hi)
	FromValues []Expr
	ToValues   []Expr
	Default    bool // FOR VALUES DEFAULT
	// HASH partitioning: FOR VALUES WITH (MODULUS n, REMAINDER r)
	Modulus   int64
	Remainder int64
	IsHash    bool
	// ColumnOptions holds the entries `col [WITH OPTIONS] constraint ...` of the
	// element list, without a type. The table constraints of the list are on
	// the CreateTableStmt.
	ColumnOptions []ColumnDef
}

// Pos is the position of the bound after FOR VALUES.
func (c *PartitionOfClause) Pos() int { return c.pos }

// PartitionCheckConstraint is one CHECK constraint. M0097-0023.
type PartitionCheckConstraint struct {
	Name string // "" if it has none
	Expr string // raw SQL expression text
	// NoInherit is true for `CONSTRAINT c CHECK (...) NO INHERIT` (PG18
	// connoinherit='t'); the dumped constraintdef must re-emit the ` NO INHERIT`
	// suffix and pg_constraint must report connoinherit. DU-002 slice 129.
	NoInherit bool
	// NotEnforced is true for `CONSTRAINT c CHECK (...) NOT ENFORCED` (PG18
	// conenforced='f'); pg_get_constraintdef re-emits the trailing
	// ` NOT ENFORCED` and pg_constraint must report conenforced=false.
	// DU-002 slice 430.
	NotEnforced bool
}

// CreateIndexStmt — `CREATE [UNIQUE] INDEX [IF NOT EXISTS] [name]
//
//	ON table [USING method] (col [, …])`. Index-only-on-expression,
//
// WHERE predicates, INCLUDE columns, and storage parameters are
// deferred.
type CreateIndexStmt struct {
	pos         int
	IfNotExists bool
	Unique      bool
	Name        string // empty for "auto-named" indexes (CREATE INDEX ON t (c))
	Table       ObjectName
	Method      string // empty defaults to "btree" downstream
	Columns     []string
	// ColExprs holds the parsed expression for expression-based index columns
	// (e.g. lower(col)). Parallel to Columns: ColExprs[i] is non-nil when
	// Columns[i] == "" (expression column); nil for plain column names.
	ColExprs   []Expr
	Fillfactor int // 0 means unset; valid range 10–100
	// OpClassWithOptions holds the name of the first operator class that
	// specifies parameters (e.g. "int4_ops" from `id int4_ops(foo=1)`).
	// Empty string means no operator class options were given. In PostgreSQL
	// most built-in operator classes have no options, so a non-empty value
	// here causes an error at execution time. M0097-0023.
	OpClassWithOptions string
	HasPredicate       bool     // true when a WHERE clause (partial index predicate) is present
	Predicate          Expr     // WHERE predicate expression (nil if no WHERE clause)
	IncludeColumns     []string // non-key covering columns from INCLUDE (…)
	OnOnly             bool     // ON ONLY — create on parent table without propagating to children
	// Concurrently records the CONCURRENTLY keyword. goopg still builds the
	// index synchronously, but a concurrent build waits for transactions that
	// were already running when it started to drain before it completes — the
	// observable wait modelled by the isolation spec multiple-cic.
	Concurrently bool
	// ColOrders captures the per-key-column ASC/DESC + NULLS FIRST/LAST ordering,
	// parallel to Columns (ColOrders[i] applies to Columns[i]). Mirrors PG's
	// pg_index.indoption so pg_get_indexdef can reproduce a non-default ordering.
	ColOrders []IndexColOrder
	// NullsNotDistinct is true when the index was declared with the PostgreSQL 15+
	// `NULLS NOT DISTINCT` option (treat NULL key values as equal for uniqueness).
	// Mirrors pg_index.indnullsnotdistinct so pg_get_indexdef can reproduce it.
	// The default (omitted, or explicit `NULLS DISTINCT`) leaves this false.
	NullsNotDistinct bool
	// DeduplicateItems captures the btree `WITH (deduplicate_items=on|off)`
	// boolean storage parameter. nil means unset (PG default ON); a non-nil
	// pointer records the explicitly-declared value so pg_get_indexdef can
	// re-emit `WITH (deduplicate_items='on'|'off')`. DU-002 slice 219.
	DeduplicateItems *bool
	// FastUpdate captures the GIN `WITH (fastupdate=on|off)` boolean storage
	// parameter. nil means unset (PG default ON); a non-nil pointer records the
	// explicitly-declared value so pg_get_indexdef can re-emit
	// `WITH (fastupdate='on'|'off')`. DU-002 slice 220.
	FastUpdate *bool
	// GinPendingListLimit captures the GIN `WITH (gin_pending_list_limit=N)`
	// integer storage parameter (max pending-list size in kB). 0 means unset
	// (PG default -1 = use the GUC); a non-zero value records the explicitly-
	// declared limit so pg_get_indexdef can re-emit
	// `WITH (gin_pending_list_limit='N')`. Valid range 64–2097151. DU-002 slice 221.
	GinPendingListLimit int
	// PagesPerRange captures the BRIN `WITH (pages_per_range=N)` integer storage
	// parameter (number of heap pages per summarized range). 0 means unset (PG
	// default 128); a non-zero value records the explicitly-declared value so
	// pg_get_indexdef can re-emit `WITH (pages_per_range='N')`. Valid range
	// 1–131072. DU-002 slice 222.
	PagesPerRange int
	// Buffering captures the GiST `WITH (buffering=on|off|auto)` enum storage
	// parameter, lowercased, exactly as written. Empty means unset (PG default
	// "auto"). Validated at execution time (execCreateIndex) against the enum
	// {on, off, auto} — an unrecognized value raises PG's exact
	// "invalid value for enum option \"buffering\"" 22023 error. M0134-0127.
	Buffering string
	// AutoSummarize captures the BRIN `WITH (autosummarize=on|off)` boolean
	// storage parameter (summarize the previous range when a new page range is
	// created). nil means unset (PG default OFF); a non-nil pointer records the
	// explicitly-declared value so pg_get_indexdef can re-emit
	// `WITH (autosummarize='on'|'off')`. DU-002 slice 223.
	AutoSummarize *bool
	// Tablespace holds the name from an optional `TABLESPACE name` clause
	// (empty = database default). Mirrors CreateTableStmt.Tablespace.
	// M0122-0007.
	Tablespace string
	// WithOptionNames holds every `WITH (...)` storage-parameter NAME exactly as
	// written (including any `ns.` prefix), in source order — the names the
	// typed fields above deliberately discard as well as the ones they keep.
	// The typed fields alone cannot answer "was this name recognized?", so
	// execCreateIndex validates against this list to reproduce PG's
	// `unrecognized parameter "x"` / `unrecognized parameter namespace "x"`
	// (index_reloptions -> parseRelOptions, reloptions.c:1488 / :1275).
	// M0134-0160.
	WithOptionNames []string
}

// IndexColOrder captures the ASC/DESC + NULLS ordering of one CREATE INDEX key
// column. Descending mirrors PG's INDOPTION_DESC; NullsFirst mirrors
// INDOPTION_NULLS_FIRST. When the NULLS clause is omitted PG defaults NullsFirst
// to Descending (NULLS FIRST is the default for DESC, NULLS LAST for ASC), so the
// parser pre-resolves NullsFirst to that effective value.
type IndexColOrder struct {
	Descending bool
	NullsFirst bool
	// OpClass is the explicit per-column operator class name (e.g.
	// "text_pattern_ops"), empty when the column uses its type's default
	// operator class. Mirrors pg_index.indclass so pg_get_indexdef can re-emit a
	// non-default opclass after the column (ruleutils.c get_opclass_name).
	OpClass string
	// Collation is the explicit per-column collation name (e.g. "C"), empty when
	// the column uses its type's default collation. Mirrors pg_index.indcollation
	// so pg_get_indexdef can re-emit a non-default COLLATE clause after the
	// column and before the opclass (ruleutils.c, generate_collation_name).
	Collation       string
	CollationSchema string `dump:"omitempty"`
}

func (s *CreateIndexStmt) Pos() int  { return s.pos }
func (s *CreateIndexStmt) stmtNode() {}

// DropBehavior is the trailing CASCADE/RESTRICT on DROP statements.
type DropBehavior int

const (
	DropDefault DropBehavior = iota // RESTRICT (the default)
	DropCascade
)

// CreateSequenceStmt — `CREATE [TEMP] SEQUENCE [IF NOT EXISTS] name
//
//	[AS datatype] [INCREMENT [BY] n] [MINVALUE n | NO MINVALUE]
//	[MAXVALUE n | NO MAXVALUE] [START [WITH] n] [CACHE n]
//	[NO CYCLE | CYCLE] [OWNED BY column]`. M0097-0009.
type CreateSequenceStmt struct {
	pos         int
	typePos     int
	Name        ObjectName
	IfNotExists bool
	Temporary   bool
	DataType    string // "smallint", "integer", "bigint" (default)
	Increment   *int64
	MinValue    *int64
	MaxValue    *int64
	Start       *int64
	Cache       *int64
	Cycle       bool
	OwnedBy     string // "table.column" or empty
	Unlogged    bool   // CREATE UNLOGGED SEQUENCE — M0134-0069
}

// TypePos is the position of DataType.
func (s *CreateSequenceStmt) TypePos() int { return s.typePos }

func (s *CreateSequenceStmt) Pos() int  { return s.pos }
func (s *CreateSequenceStmt) stmtNode() {}

// CreateExtensionStmt — `CREATE EXTENSION [IF NOT EXISTS] name
//
//	[WITH] [SCHEMA schema_name] [VERSION version] [CASCADE]`.
//
// The executor inserts a pg_extension catalog row. goopg supports only the
// built-in extensions whose SQL surface it implements (e.g. amcheck); unknown
// names error like PG's missing control file. M0110-0003 (amcheck SQL surface).
type CreateExtensionStmt struct {
	pos         int
	Name        string
	IfNotExists bool
	Schema      string // optional SCHEMA clause; "" → default (public)
	Version     string // optional VERSION clause; "" → extension default
	Cascade     bool
	given       []string // the options written
	repeated    int      // 1 + the position of the first one written again
}

func (s *CreateExtensionStmt) once(option string, pos int) {
	if s.Has(option) && s.repeated == 0 {
		s.repeated = pos + 1
	}
	s.given = append(s.given, option)
}

// Has reports whether the option ("schema", "version", "cascade") was written.
func (s *CreateExtensionStmt) Has(option string) bool { return slices.Contains(s.given, option) }

// Repeated returns the position of the first option written twice.
func (s *CreateExtensionStmt) Repeated() (pos int, ok bool) { return s.repeated - 1, s.repeated > 0 }

// AlterExtensionStmt is ALTER EXTENSION name UPDATE [TO version].
type AlterExtensionStmt struct {
	pos     int
	Name    string
	Options CreateExtensionStmt // at most a version
}

func (s *AlterExtensionStmt) Pos() int  { return s.pos }
func (s *AlterExtensionStmt) stmtNode() {}

// AlterExtensionSchemaStmt is ALTER EXTENSION name SET SCHEMA schema.
type AlterExtensionSchemaStmt struct {
	pos          int
	Name, Schema string
}

func (s *AlterExtensionSchemaStmt) Pos() int  { return s.pos }
func (s *AlterExtensionSchemaStmt) stmtNode() {}

// AlterExtensionContentsStmt is ALTER EXTENSION name ADD | DROP member. Member
// is the DROP statement (DropCompatStmt or DropFunctionStmt) of the object.
type AlterExtensionContentsStmt struct {
	pos    int
	Name   string
	Add    bool
	Member Stmt
}

func (s *AlterExtensionContentsStmt) Pos() int  { return s.pos }
func (s *AlterExtensionContentsStmt) stmtNode() {}

// LoadStmt is LOAD 'file'.
type LoadStmt struct {
	pos  int
	File string
}

func (s *LoadStmt) Pos() int  { return s.pos }
func (s *LoadStmt) stmtNode() {}

func (s *CreateExtensionStmt) Pos() int  { return s.pos }
func (s *CreateExtensionStmt) stmtNode() {}

// CreateCollationStmt — `CREATE COLLATION [IF NOT EXISTS] name (option = value [, ...])`
// or `CREATE COLLATION name FROM existing_collation`. goopg records the user
// collation in the runtime pg_collation registry so pg_dump's getCollations /
// dumpCollation re-emit `CREATE COLLATION <schema>.<name> (provider = …, …)`.
// Only the schema-dump round-trip is modeled — the collation is not used for
// actual string ordering. Mirrors gram.y's DefineStmt for OBJECT_COLLATION.
// DU-002 (M0119-0004).
type CreateCollationStmt struct {
	pos         int
	Name        ObjectName
	IfNotExists bool
	// Option clauses (empty string = unset). LOCALE sets both LcCollate and
	// LcCtype when they are not given explicitly.
	Provider      string // "libc" | "icu" | "builtin"; "" → libc default
	Locale        string
	LcCollate     string
	LcCtype       string
	Deterministic string // "true" | "false" | "" (unset → deterministic)
	Rules         string // ICU tailoring rules (provider = icu only); "" → unset
	// FROM existing_collation form: copy attributes from an existing collation.
	FromName ObjectName
}

func (s *CreateCollationStmt) Pos() int  { return s.pos }
func (s *CreateCollationStmt) stmtNode() {}

// AlterCollationStmt — `ALTER COLLATION [IF EXISTS] name RENAME TO newname`,
// `... OWNER TO {newowner | CURRENT_USER | SESSION_USER | CURRENT_ROLE}`, or
// `... REFRESH VERSION`. Action is one of "rename"/"owner"/"refresh"; any
// other trailing form (e.g. SET SCHEMA) parses with Action == "" and is a
// no-op, mirroring AlterStatisticsStmt's unmodelled-form handling so the
// statement never fails to parse. goopg's collation registry has no real
// ICU/glibc binding to version, so REFRESH VERSION always reports "version
// has not changed" (the same NOTICE PG emits when get_collation_actual_version
// can't detect a version, e.g. non-glibc libc) and performs no catalog write.
// M0119-0004 (DU-002, loop #50 ledger follow-up).
type AlterCollationStmt struct {
	pos       int
	Name      ObjectName
	IfExists  bool
	Action    string // "rename" | "owner" | "setschema" | "refresh" | "" (unmodelled, no-op)
	NewName   string // for Action == "rename"
	NewOwner  string // for Action == "owner"; "current_user" sentinel like ALTER TABLE
	NewSchema string // for Action == "setschema"
}

func (s *AlterCollationStmt) Pos() int  { return s.pos }
func (s *AlterCollationStmt) stmtNode() {}

// AlterConversionStmt — `ALTER CONVERSION [IF EXISTS] name RENAME TO
// newname`, `... OWNER TO {newowner | CURRENT_USER | SESSION_USER |
// CURRENT_ROLE}`, or `... SET SCHEMA newschema`. Action is one of
// "rename"/"owner"/"setschema"; any other trailing form parses with
// Action == "" and is a no-op, mirroring AlterCollationStmt's unmodelled-form
// handling so the statement never fails to parse. pg_dump's dumpConversion
// only ever emits the OWNER TO form (via the generic archive-owner
// mechanism, not a dedicated ALTER statement in dumpConversion itself); RENAME
// TO / SET SCHEMA are modelled for full grammar fidelity even though pg_dump
// does not emit them for conversions today. M0122-0007 4e follow-up (DU-002
// round-trip probe unblock).
type AlterConversionStmt struct {
	pos       int
	Name      ObjectName
	IfExists  bool
	Action    string // "rename" | "owner" | "setschema" | "" (unmodelled, no-op)
	NewName   string // for Action == "rename"
	NewOwner  string // for Action == "owner"; "current_user" sentinel like ALTER TABLE
	NewSchema string // for Action == "setschema"
}

func (s *AlterConversionStmt) Pos() int  { return s.pos }
func (s *AlterConversionStmt) stmtNode() {}

// CreateTablespaceStmt — `CREATE TABLESPACE name [OWNER role] LOCATION 'dir' [WITH (opts)]`.
// goopg supports only the developer/regression-test in-place form (empty LOCATION
// with allow_in_place_tablespaces on), which creates pg_tblspc/<oid> as a real
// directory. Mirrors gram.y's CreateTableSpaceStmt. M0095-0003 (011 in-place tablespace).
type CreateTablespaceStmt struct {
	pos      int
	Name     string
	Owner    string // optional OWNER role; "" → current user
	Location string // LOCATION string literal; "" → in-place tablespace
	Options  []TablespaceOption
}

func (s *CreateTablespaceStmt) Pos() int  { return s.pos }
func (s *CreateTablespaceStmt) stmtNode() {}

// TablespaceOption is one `name [= value]` element of a tablespace storage-
// parameter list, as it appears in `CREATE TABLESPACE ... WITH (...)` and
// `ALTER TABLESPACE ... SET/RESET (...)`. Upstream carries these as a DefElem
// list (gram.y's reloptions), and the LIST — not a map — is what makes two of
// PG's checks expressible: RESET rejects an element that HAS a value
// ("RESET must not include values for parameters", reloptions.c:1242, which is
// exactly HasValue below), and an offending name is reported in source order.
// M0134-0176. Contrast CreateTableStmt.With, still a map (M0134-0160a).
type TablespaceOption struct {
	Name     string
	Value    string
	HasValue bool
}

// AlterTablespaceStmt — `ALTER TABLESPACE name {SET|RESET} (...)`,
// `... RENAME TO new` and `... OWNER TO role`. Mirrors gram.y's
// AlterTableSpaceOptionsStmt (:9358) plus the tablespace arms of RenameStmt and
// AlterOwnerStmt, which upstream keeps as three separate node types; goopg
// folds them into one node discriminated by Action because all three land in
// the same tiny executor path. M0134-0176.
type AlterTablespaceStmt struct {
	pos int
	// Name is the tablespace being altered.
	Name string
	// Action is one of "set", "reset", "rename", "owner".
	Action string
	// Options carries the SET/RESET parameter list in source order.
	Options []TablespaceOption
	// NewName is the target of RENAME TO.
	NewName string
	// NewOwner is the target of OWNER TO; the literal "current_user" /
	// "session_user" spellings reach here verbatim, as for ALTER TABLE.
	NewOwner string
}

func (s *AlterTablespaceStmt) Pos() int  { return s.pos }
func (s *AlterTablespaceStmt) stmtNode() {}

// DropTablespaceStmt — `DROP TABLESPACE [IF EXISTS] name`. Removes the runtime
// tablespace registry entry and its in-place pg_tblspc/<oid> directory.
// M0095-0003 (011 in-place tablespace).
type DropTablespaceStmt struct {
	pos      int
	IfExists bool
	Name     string
}

func (s *DropTablespaceStmt) Pos() int  { return s.pos }
func (s *DropTablespaceStmt) stmtNode() {}

// AlterSequenceStmt — `ALTER SEQUENCE [IF EXISTS] name [option …]`. M0097-0009.
type AlterSequenceStmt struct {
	pos          int
	Name         ObjectName
	IfExists     bool
	DataType     string // AS type: "smallint", "integer", "bigint"
	Increment    *int64 // INCREMENT [BY] n
	MinValue     *int64 // MINVALUE n (nil = unchanged)
	NoMinValue   bool   // NO MINVALUE (reset to type default)
	MaxValue     *int64 // MAXVALUE n
	NoMaxValue   bool   // NO MAXVALUE (reset to type default)
	StartWith    *int64 // START [WITH] n — updates stored start_value only
	Restart      bool   // RESTART (no value) — reset current to start_value
	RestartWith  *int64 // RESTART [WITH] n — reset current and update start_value
	Cache        *int64 // CACHE n (nil = unchanged)
	Cycle        bool   // CYCLE
	NoCycle      bool   // NO CYCLE
	OwnedBy      string // "table.column" or "" from OWNED BY clause
	ClearOwnedBy bool   // OWNED BY NONE
	SetLogged    string // "" unchanged / "logged" / "unlogged" — M0134-0069, mirrors AlterTableStmt.SetLogged
}

func (s *AlterSequenceStmt) Pos() int  { return s.pos }
func (s *AlterSequenceStmt) stmtNode() {}

// DropTableStmt — `DROP TABLE [IF EXISTS] name [, …] [CASCADE|RESTRICT]`.
type DropTableStmt struct {
	pos      int
	IfExists bool
	Names    []ObjectName
	Behavior DropBehavior
}

func (s *DropTableStmt) Pos() int  { return s.pos }
func (s *DropTableStmt) stmtNode() {}

// DropIndexStmt — `DROP INDEX [CONCURRENTLY] [IF EXISTS] name [, …] [CASCADE|RESTRICT]`.
type DropIndexStmt struct {
	pos        int
	Concurrent bool
	IfExists   bool
	Names      []ObjectName
	Behavior   DropBehavior
}

func (s *DropIndexStmt) Pos() int  { return s.pos }
func (s *DropIndexStmt) stmtNode() {}

// CreateViewStmt — `CREATE [OR REPLACE] VIEW name [(col_list)] AS
// <select>`. v0 stores the parsed inner SELECT in the catalog;
// LookupTable returns the view as a Table whose VirtualRows
// hook materialises the SELECT at query time. Required for
// HammerDB TPC-H Q15 (`create or replace view
// revenue$<position> (supplier_no, total_revenue) as select
// …`).
type CreateViewStmt struct {
	pos       int
	OrReplace bool
	Temporary bool // CREATE TEMP[ORARY] VIEW
	Name      ObjectName
	Columns   []string // optional explicit column-name list
	Query     *SelectStmt
	// RawDef is the raw SQL text of the view body (everything after `AS`,
	// trimmed of trailing whitespace/semicolons). Captured verbatim so
	// pg_get_viewdef can echo it for pg_dump. Empty if the source text was
	// unavailable to the parser.
	RawDef string
	// CheckOption captures the trailing `WITH [CASCADED|LOCAL] CHECK OPTION`
	// clause: "cascaded" (the default when the qualifier is omitted), "local",
	// or "" when no CHECK OPTION clause was given. PostgreSQL stores this as the
	// `check_option=<mode>` pg_class.reloption, which pg_dump re-emits as the
	// `WITH <MODE> CHECK OPTION` view-definition suffix. M0119-0004 DU-002 slice 365.
	CheckOption string
	// SecurityBarrier captures a pre-AS `WITH (security_barrier = <bool>)` view
	// storage option: non-nil when the option was specified, pointing at the
	// parsed boolean. PostgreSQL stores it as the `security_barrier=<bool>`
	// pg_class.reloption; unlike check_option, pg_dump's getTables keeps it in
	// the reloptions array and re-emits it as the `WITH (security_barrier='true')`
	// clause after the view name. M0119-0004 DU-002 slice 366.
	SecurityBarrier *bool
	// SecurityInvoker captures a pre-AS `WITH (security_invoker = <bool>)` view
	// storage option: non-nil when the option was specified, pointing at the
	// parsed boolean. PostgreSQL stores it as the `security_invoker=<bool>`
	// pg_class.reloption; like security_barrier, pg_dump's getTables keeps it in
	// the reloptions array and re-emits it as the `WITH (security_invoker='true')`
	// clause after the view name. M0119-0004 DU-002 slice 367.
	SecurityInvoker *bool
}

func (s *CreateViewStmt) Pos() int  { return s.pos }
func (s *CreateViewStmt) stmtNode() {}

// DropViewStmt — `DROP VIEW [IF EXISTS] name [, …] [CASCADE|RESTRICT]`.
type DropViewStmt struct {
	pos      int
	IfExists bool
	Names    []ObjectName
	Behavior DropBehavior
}

func (s *DropViewStmt) Pos() int  { return s.pos }
func (s *DropViewStmt) stmtNode() {}

// CreateMatViewStmt — `CREATE MATERIALIZED VIEW [IF NOT EXISTS] name AS
// query [WITH NO DATA]`. M0097-0013.
type CreateMatViewStmt struct {
	pos           int
	Name          ObjectName
	Query         *SelectStmt
	WithNoData    bool
	IfNotExists   bool
	ColumnAliases []string // optional (col1, col2, ...) after the name
	AccessMethod  string   // USING am; "" = default_table_access_method (M0110-0001w)
	// RawDef is the raw SQL text of the matview body (everything after `AS`,
	// before any `WITH [NO] DATA`), captured verbatim so pg_get_viewdef can
	// echo it for pg_dump (which dumps a matview's body via createViewAsClause,
	// exactly like a plain view). Empty when the source text was unavailable.
	RawDef string
}

func (s *CreateMatViewStmt) Pos() int  { return s.pos }
func (s *CreateMatViewStmt) stmtNode() {}

// RefreshMatViewStmt — `REFRESH MATERIALIZED VIEW [CONCURRENTLY] name
// [WITH [NO] DATA]`. M0097-0013.
type RefreshMatViewStmt struct {
	pos          int
	Name         ObjectName
	Concurrently bool
	WithNoData   bool
}

func (s *RefreshMatViewStmt) Pos() int  { return s.pos }
func (s *RefreshMatViewStmt) stmtNode() {}

// DropCompatStmt is a compatibility stub for DROP statements whose object
// types are not fully implemented in goopg v0 (SEQUENCE, SCHEMA, TYPE,
// DOMAIN, AGGREGATE, COLLATION, etc.). The executor handles IF EXISTS by
// emitting a NOTICE and silently succeeds for the rest. M0097-0008.
type DropCompatStmt struct {
	pos      int
	ObjType  string // "sequence", "schema", "type", "domain", etc.
	IfExists bool
	Names    []ObjectName
	Behavior DropBehavior
	// ArgTypes holds [leftType, rightType] of an OPERATOR ("" = missing/NONE).
	ArgTypes []string
	// UsingMethod holds the access method name for DROP OPERATOR CLASS/FAMILY.
	// E.g. "btree", "hash", "gist". M0097-0071.
	UsingMethod string
	// CastTypes holds [fromType, toType] for DROP CAST (fromType AS toType). M0097-0071.
	CastTypes []string
	// TransformType / TransformLang hold the `FOR <type> LANGUAGE <lang>` pair
	// for DROP TRANSFORM. DU-002 (M0119-0004).
	TransformType string
	TransformLang string
}

// CreateAggregateStmt is CREATE AGGREGATE. Args is nil if no input type is given,
// and empty for (*) and BASETYPE = ANY.
type CreateAggregateStmt struct {
	pos             int
	Replace         bool `dump:"omitempty"`
	Name            ObjectName
	Args            []FunctionArg
	OrderedSet      bool        // ORDER BY among the arguments
	NumDirect       int         // arguments before ORDER BY
	Hypothetical    bool
	Unknown         []string `dump:"omitempty"` // options to warn about
	SType           *ColumnType // state type
	SFunc           string // state transition function name
	FinalFunc       string // final function name
	CombineFunc     string // combine function name (for parallel aggregation)
	InitCond        *string // nil without INITCOND
	FinalFuncModify string // FINALFUNC_MODIFY: "read_only"/"shareable"/"read_write" (lower-cased, "" if unspecified)
	Parallel        string // PARALLEL: "safe"/"restricted"/"unsafe" (lower-cased, "" if unspecified = unsafe)
	SerialFunc      string // SERIALFUNC name ("" if unspecified)
	BaseType        *ColumnType `dump:"omitempty"` // BASETYPE
	NewStyle        bool        `dump:"omitempty"` // arguments before the options
	DeserialFunc    string `dump:"omitempty"`
	FinalFuncExtra  bool   `dump:"omitempty"`
	SortOp          *OperatorName `dump:"omitempty"`
	SSpace          int64  `dump:"omitempty"`
	// Moving is what the options of a moving aggregate say, SType nil without MSTYPE.
	Moving AggregateMoving `dump:"omitempty"`
}

// AggregateMoving has the options of CREATE AGGREGATE that start with M.
type AggregateMoving struct {
	SType                                     *ColumnType
	SFunc, InvFunc, FinalFunc, FinalFuncModify string
	FinalFuncExtra                            bool
	InitCond                                  *string
	SSpace                                    int64
}

func (s *CreateAggregateStmt) Pos() int  { return s.pos }
func (s *CreateAggregateStmt) stmtNode() {}

// CreateOpClassStmt models CREATE OPERATOR CLASS name [DEFAULT] FOR TYPE
// type USING method [FAMILY family_name] AS entry [, entry ...]. Originally
// captured only the FUNCTION 2 (hash extended) entry for hash partitioning
// (M0097-0027); DU-002 (M0119-0004) extended it to populate a real
// pg_opclass row for pg_dump round-tripping, and then (slice 411) to capture
// every OPERATOR/FUNCTION entry as an OpClassMember feeding the
// pg_amop/pg_amproc + pg_depend member store.
type CreateOpClassStmt struct {
	pos          int
	Schema       string // schema qualifier, "" = search_path default
	Name         string // operator class name
	IsDefault    bool   // DEFAULT keyword present
	ForType      string // e.g. "int4", "text"
	Method       string // access method name, e.g. "btree", "hash"
	FamilySchema string // explicit FAMILY clause schema, "" if unqualified or FAMILY omitted
	FamilyName   string // explicit FAMILY clause name, "" if the FAMILY clause was omitted (auto-create)
	StorageType  string // STORAGE entry type name, "" if not specified
	HashFuncName string // name of the FUNCTION 2 (hash extended) routine
	Members      []OpClassMember // every OPERATOR/FUNCTION entry, including FUNCTION 2
}

func (s *CreateOpClassStmt) Pos() int  { return s.pos }
func (s *CreateOpClassStmt) stmtNode() {}

// AlterOpClassStmt is ALTER OPERATOR, OPERATOR CLASS or OPERATOR FAMILY ... RENAME TO,
// OWNER TO or SET SCHEMA: one of the last three fields is set.
type AlterOpClassStmt struct {
	pos       int
	Kind      string // "operator", "operator class" or "operator family"
	Name      ObjectName
	ArgTypes  []string // the operands of an operator, "" for none
	Method    string
	NewName   string
	NewOwner  string // "current_user" for the current role
	NewSchema string
}

func (s *AlterOpClassStmt) Pos() int  { return s.pos }
func (s *AlterOpClassStmt) stmtNode() {}

// AlterOpFamilyAddStmt models the ADD form of ALTER OPERATOR FAMILY name
// USING method ADD entry [, entry ...] — the "loose member" statement that
// attaches OPERATOR/FUNCTION entries directly to an existing operator
// family without an owning opclass (opclasscmds.c AlterOpFamilyAdd).
// Members reuse OpClassMember; the grammar's opclass_item production allows
// a STORAGE entry but AlterOpFamilyAdd itself rejects one with a syntax
// error ("STORAGE cannot be specified in ALTER OPERATOR FAMILY") — not
// modeled here since no fixture needs it. DU-002 (M0119-0004).
type AlterOpFamilyAddStmt struct {
	pos     int
	Schema  string // family name's schema qualifier, "" if unqualified
	Name    string // family name
	Method  string // access method name, e.g. "btree"
	Members []OpClassMember
}

func (s *AlterOpFamilyAddStmt) Pos() int  { return s.pos }
func (s *AlterOpFamilyAddStmt) stmtNode() {}

// AlterOpFamilyDropStmt models the DROP form of ALTER OPERATOR FAMILY name
// USING method DROP entry [, entry ...] — removes a loose OPERATOR/FUNCTION
// entry from an existing operator family (opclasscmds.c AlterOpFamilyDrop).
// Unlike the ADD form's opclass_item grammar, opclass_drop requires a bare
// mandatory strategy/support NUMBER plus a mandatory parenthesized
// (lefttype[, righttype]) pair — no operator/function name at all, since the
// member is identified purely by its (family, strategy-or-procnum, lefttype,
// righttype) key (gram.y opclass_drop). Members reuse OpClassMember, leaving
// Name/Schema/HasExplicitArgTypes/SortFamily* at their zero values. DU-002
// (M0119-0004).
type AlterOpFamilyDropStmt struct {
	pos     int
	Schema  string // family name's schema qualifier, "" if unqualified
	Name    string // family name
	Method  string // access method name, e.g. "btree"
	Members []OpClassMember
}

func (s *AlterOpFamilyDropStmt) Pos() int  { return s.pos }
func (s *AlterOpFamilyDropStmt) stmtNode() {}

// OpClassMember models one OPERATOR or FUNCTION entry in a CREATE OPERATOR
// CLASS ... AS list (opclasscmds.c's OpFamilyMember, narrowed to what
// goopg's compat shim can resolve — see execCreateOpClass). LeftType/
// RightType are the explicit operand/arg types the grammar allows
// (operator_with_argtypes / FUNCTION num '(' type_list ')'); both empty
// means PG would default them from the resolved operator/function's own
// signature (assignOperTypes/assignProcTypes, opclasscmds.c) — resolved at
// exec time, not by the parser. DU-002 (M0119-0004) slice 411.
type OpClassMember struct {
	IsFunction       bool   // true = FUNCTION entry, false = OPERATOR entry
	Number           int    // strategy number (OPERATOR) or support number (FUNCTION)
	Schema           string // operator/function name's schema qualifier, "" if unqualified
	Name             string // operator symbol or function name
	LeftType         string // explicit lefttype, "" if unspecified
	ArgTypes         []string // argument types of a FUNCTION entry's function, nil without a list
	RightType        string // explicit righttype, "" if unspecified (or the operator is unary)
	SortFamilySchema string // OPERATOR ... FOR ORDER BY family's schema qualifier, "" if unqualified or absent
	SortFamilyName   string // OPERATOR ... FOR ORDER BY family name, "" if this is a FOR SEARCH (or bare) OPERATOR entry
	// HasExplicitArgTypes records whether a parenthesized (lefttype[,
	// righttype]) form followed the OPERATOR entry's name. CREATE OPERATOR
	// CLASS's own AS list treats an omitted pair as "default from the
	// resolved operator's own signature" (assignOperTypes); ALTER OPERATOR
	// FAMILY ... ADD instead requires it and raises a syntax error otherwise
	// (opclasscmds.c AlterOpFamilyAdd: "operator argument types must be
	// specified in ALTER OPERATOR FAMILY") — checked at exec time
	// (execAlterOpFamilyAdd), not by the parser, mirroring PG's own phase
	// (the check lives in the DDL command handler, not gram.y). DU-002
	// (M0119-0004).
	HasExplicitArgTypes bool
}

// DoStmt represents DO $$ body $$ — an anonymous PL/pgSQL block. M0097-0003.
type DoStmt struct {
	pos      int
	Language string // "plpgsql" (default)
	Body     string // the PL/pgSQL block body (dollar-quoted content)
}

func (s *DoStmt) Pos() int  { return s.pos }
func (s *DoStmt) stmtNode() {}

// RoleStmt is CREATE or ALTER ROLE / USER / GROUP.
type RoleStmt struct {
	pos   int
	Alter bool
	Text  string // the statement, from Pos on
}

func (s *RoleStmt) Pos() int  { return s.pos }
func (s *RoleStmt) stmtNode() {}

// CompatNoopStmt is a compatibility stub for SQL statements that goopg
// accepts syntactically but does not execute (GRANT, REVOKE, COMMENT ON,
// SECURITY LABEL, etc.). The executor silently succeeds. M0097-0016.
type CompatNoopStmt struct {
	pos       int
	Tag       string     // CommandComplete tag, e.g. "GRANT", "REVOKE", "COMMENT"
	ObjType   string     // optional: object type for compat registry (e.g. "conversion")
	ObjName   ObjectName // optional: primary object name for compat registry
	ArgTypes  []string   // optional: arg types for operator compat registry (e.g. ["bigint","bigint"])
	TableName ObjectName // optional: table name for rule compat registry
	// SecurityLabelProvider is set (possibly to "") for a `SECURITY LABEL ...`
	// statement (Tag == "SECURITY LABEL"); "" means no `FOR provider` clause was
	// given. goopg loads no security-label providers at all, so the executor
	// always raises PG's own ExecSecLabelStmt error (seclabel.c) for this Tag —
	// the object clause is parsed-and-discarded since real PG checks the
	// provider list before ever resolving the target object. DU-002 slice 438.
	SecurityLabelProvider string
	// DatabaseACL is set for a GRANT/REVOKE … ON DATABASE … statement. Such an
	// ACL change takes no heavyweight lock in PostgreSQL — its lock is the
	// pg_database tuple's xmax — so the executor records the writer XID
	// (Catalog.SetDatabaseACLChangeXID) and a concurrent database-wide VACUUM
	// waits on it before advancing datfrozenxid in place. Design 0118-0098.
	DatabaseACL bool
	// TypeACL is set for a GRANT/REVOKE … ON TYPE|DOMAIN … statement. Unlike the
	// table/schema/function object classes — whose catalogs goopg serves
	// *virtually*, so the server records the ACL change before the executor — the
	// pg_type catalog is heap-backed (PG18-standby basebackup parity, M0097-0022),
	// so a USAGE GRANT/REVOKE must re-sync the real pg_type heap row, which needs
	// an *executor.Context. The parser captures the parsed clause here so the
	// executor (execCompatNoop) can update the OID-keyed ACL store and re-sync the
	// heap row. Nil for every other object class. M0119-0004-ACLHEAP.
	TypeACL *TypeACLChange
	// AttrACL is set for a column-level GRANT/REVOKE — `GRANT <priv>(<cols>) ON
	// [TABLE] <name> …`. Column privileges live in pg_attribute.attacl, which is
	// heap-backed exactly like pg_type.typacl, so the change must update the
	// OID+attnum-keyed ACL store AND re-sync the real pg_attribute heap row — work
	// that needs an *executor.Context. The parser captures the parsed clause here
	// so the executor (execCompatNoop → execAttrACLChange) can apply it. Nil for a
	// table-level (whole-relation) GRANT. M0119-0004-ACLHEAP (attacl half).
	AttrACL *AttrACLChange
	// DatabaseACLChange is set for a GRANT/REVOKE … ON DATABASE … statement whose
	// clause was fully parsed (privileges/names/grantees). Unlike DatabaseACL
	// (bool, above — used purely for the intra-grant-inplace xmax lock-wait
	// mechanism), this carries enough detail for the executor
	// (execCompatNoop → execDatabaseACLChange) to update the OID-keyed ACL store
	// and re-sync the heap-backed pg_database.datacl row. Nil when the clause
	// could not be parsed (rare malformed input — falls back to the xmax-only
	// no-op). M0119-0004-ACLHEAP (datacl half).
	DatabaseACLChange *DatabaseACLChange
	// RoleMembership is set for a `GRANT <role> TO <role>`/`REVOKE ... FROM
	// <role>` role-membership statement (pg_auth_members). Unlike every other
	// GRANT/REVOKE variant above, role membership has no `ON <object>` clause
	// at all — that absence is the parser's discriminator for routing here
	// instead of building DatabaseACL/TypeACL/AttrACL/ObjectACL. Nil for every
	// object-privilege GRANT/REVOKE. M0119-0004-ACLHEAP.
	RoleMembership *RoleMembershipChange
	// ParameterACLChange is set for a GRANT/REVOKE … ON PARAMETER … statement
	// whose clause was fully parsed. pg_parameter_acl is goopg-virtual-only
	// (see ParameterACLChange's own doc) — unlike TypeACL/DatabaseACLChange the
	// executor (execCompatNoop → execParameterACLChange) applies this directly
	// to the in-memory ACL store, with no heap row to re-sync. Nil when the
	// clause could not be parsed. M0119-0004-ACLHEAP (parameter ACL half).
	ParameterACLChange *ParameterACLChange
	// LargeObjectACL is GRANT / REVOKE … ON LARGE OBJECT … (M0149-0001h1a).
	LargeObjectACL *LargeObjectACLChange `dump:"omitempty"`
	// ObjectACL is GRANT / REVOKE on every other object class whose ACL goopg
	// keeps (M0146-0161a). With a mixed list of table and column privileges
	// AttrACL is set as well.
	ObjectACL *ObjectACLChange `dump:"omitempty"`
	// SchemaAuthRole carries a CREATE SCHEMA statement's `AUTHORIZATION
	// <role_spec>` role token verbatim (lowercased keywords for
	// CURRENT_ROLE/CURRENT_USER/SESSION_USER/USER resolve at execCompatNoop
	// time against the live session, since the parser has no session
	// access). "" means no AUTHORIZATION clause. Tag == "CREATE SCHEMA" only.
	// M0134-0115.
	SchemaAuthRole string
	// SchemaSubElementSchema / SchemaHasSubElement carry the schema
	// qualification of the single embedded `CREATE <element>` sub-command a
	// CREATE SCHEMA statement may include (SEQUENCE/TABLE/VIEW/INDEX ON/
	// TRIGGER ON — parse_utilcmd.c's transformCreateSchemaStmtElements
	// checks every element in the list; goopg has no execution path for any
	// of them, so only the schema-qualification MISMATCH check is ported).
	// SchemaHasSubElement is true whenever a sub-command was present;
	// SchemaSubElementSchema is "" when that sub-command's target carried no
	// explicit schema qualification (never a mismatch — PG defaults an
	// unqualified name to the enclosing schema). Tag == "CREATE SCHEMA" only.
	// M0134-0115.
	SchemaSubElementSchema string
	SchemaHasSubElement    bool
	// IfNotExists is CREATE SCHEMA IF NOT EXISTS (Tag == "CREATE SCHEMA"
	// only): an existing schema is a NOTICE, not 42P06. M0119-0006.
	IfNotExists bool
	// CastContext / CastMethod carry a CREATE CAST statement's pg_cast.castcontext
	// and castmethod. Context is "e" explicit (default), "a" assignment, "i"
	// implicit. Method is "b" binary (WITHOUT FUNCTION), "i" INOUT (WITH INOUT),
	// "f" function (WITH FUNCTION). The executor records them in the catalog cast
	// registry so pg_dump's getCasts/dumpCast re-emit the CREATE CAST. Empty when
	// the statement is not a CREATE CAST. DU-002 slice 395.
	CastContext string
	CastMethod  string
	// CastFuncName / CastFuncArgs carry a `WITH FUNCTION fn[(argtypes)]` clause's
	// referenced function name and explicit argument-type list (empty when the
	// cast is WITHOUT FUNCTION / WITH INOUT, or when the function form omits the
	// parenthesised arg list). The executor resolves these to the function's
	// pg_proc OID and stores it as pg_cast.castfunc so dumpCast's
	// findFuncByOid succeeds and re-emits `WITH FUNCTION <ns>.<sig>`. DU-002 slice 397.
	CastFuncName ObjectName
	CastFuncArgs []string
	// ConvForEncoding / ConvToEncoding carry a CREATE [DEFAULT] CONVERSION
	// statement's source and destination encoding names (the `FOR 'x' TO 'y'`
	// string literals, e.g. "UTF8", "LATIN1"). ConvFuncName is the conversion
	// function named by the `FROM funcname` clause. ConvDefault is true for
	// CREATE DEFAULT CONVERSION. The executor resolves the encoding names to
	// pg_enc IDs and records them in the catalog conversion registry so pg_dump's
	// getConversions / dumpConversion re-emit the statement. Empty when the
	// statement is not a CREATE CONVERSION. DU-002 slice 399.
	ConvForEncoding string
	ConvToEncoding  string
	ConvFuncName    ObjectName
	ConvDefault     bool
	// TSDictTemplate / TSDictOptions carry a CREATE TEXT SEARCH DICTIONARY
	// statement's `( TEMPLATE = tmplname [, key = value, ...] )` clause.
	// TSDictTemplate is the (possibly schema-qualified) template name; every
	// other `key = value` pair lands in TSDictOptions, in the order written.
	// The executor resolves the template to one of the four real built-in
	// pg_ts_template rows (goopg implements no user-defined TS templates) and
	// records the dictionary in the catalog registry so pg_dump's
	// getTSDictionaries / dumpTSDictionary re-emit the statement. Both zero
	// value when the statement is not a CREATE TEXT SEARCH DICTIONARY (or is
	// CONFIGURATION/PARSER/TEMPLATE, which stay parsed-and-discarded compat
	// no-ops). DU-002 slice 437.
	TSDictTemplate ObjectName
	TSDictOptions  []TSDictOption
	// TSConfigParser carries a CREATE TEXT SEARCH CONFIGURATION statement's
	// `( PARSER = parsername )` clause. goopg resolves only the one real
	// built-in parser (catalog.DefaultTSParserOID — "default"); CREATE TEXT
	// SEARCH PARSER is unimplemented (a C-function-loading feature with no
	// analog here), so no user-defined parser can ever be named. Zero value
	// when the statement is not a CREATE TEXT SEARCH CONFIGURATION. DU-002
	// slice 446 (M0119-0004).
	TSConfigParser ObjectName
	// TSConfigCopySource carries a CREATE TEXT SEARCH CONFIGURATION
	// statement's `( COPY = source_config )` clause — mutually exclusive
	// with TSConfigParser (DefineTSConfiguration, tsearchcmds.c, raises
	// ERRCODE_SYNTAX_ERROR if both are given). The executor resolves the
	// named configuration, takes its parser, and copies its
	// pg_ts_config_map rows into the new configuration. Zero value when the
	// statement has no COPY clause. DU-002 slice 446 follow-up (M0119-0004).
	TSConfigCopySource ObjectName
	// TransformType / TransformLang carry a CREATE TRANSFORM statement's
	// `FOR <type>` and `LANGUAGE <lang>` clauses. TransformFromFunc /
	// TransformFromArgs and TransformToFunc / TransformToArgs carry the `FROM
	// SQL WITH FUNCTION fn[(argtypes)]` / `TO SQL WITH FUNCTION fn[(argtypes)]`
	// clauses (Name empty when that half is absent — PG allows either or both,
	// in either order). The executor resolves the function names to pg_proc
	// OIDs and records the transform in the catalog registry so pg_dump's
	// getTransforms / dumpTransform re-emit the statement. Empty when the
	// statement is not a CREATE TRANSFORM. DU-002 (M0119-0004).
	TransformType     string
	TransformLang     string
	TransformFromFunc ObjectName
	TransformFromArgs []string
	TransformToFunc   ObjectName
	TransformToArgs   []string
	// OpFuncName carries a CREATE OPERATOR statement's `FUNCTION = funcname` (or
	// `PROCEDURE = funcname`, an accepted synonym — operatorcmds.c treats them
	// identically) clause. Unlike CAST/TRANSFORM's WITH FUNCTION, PG's
	// operator_def_arg grammar allows only a bare (optionally schema-qualified)
	// name here — no parenthesised arg-type list — since the function's
	// signature is inferred from LEFTARG/RIGHTARG, not declared explicitly. The
	// executor resolves it to a pg_proc OID (catalog.LookupBuiltinProc /
	// Routines()) and records it as pg_operator.oprcode so pg_dump's
	// getOperators/dumpOpr re-emit `FUNCTION = <name>`. Zero value (empty Name)
	// when the statement is not a CREATE OPERATOR or the FUNCTION clause could
	// not be parsed. DU-002 (M0119-0004).
	OpFuncName ObjectName
	// OpCommutatorName / OpNegatorName carry a CREATE OPERATOR statement's
	// COMMUTATOR = / NEGATOR = clauses: a reference to another operator,
	// either a bare (optionally schema-qualified) operator symbol or
	// pg_dump's emitted `OPERATOR(schema.op)` form. OpRestrictFuncName /
	// OpJoinFuncName carry the RESTRICT = / JOIN = clauses — a bare
	// (optionally schema-qualified) function name, mirroring OpFuncName.
	// OpCanMerge / OpCanHash carry the bare MERGES / HASHES flags. Zero
	// value (empty Name / false) when the corresponding clause is absent.
	// The executor resolves the operator references via a two-pass
	// forward-reference scheme mirroring PG's OperatorShellMake/OperatorUpd
	// (pg_operator.c) since COMMUTATOR/NEGATOR may name an operator that
	// does not exist yet. DU-002 slice 407.
	OpCommutatorName   ObjectName
	OpNegatorName      ObjectName
	OpRestrictFuncName ObjectName
	OpJoinFuncName     ObjectName
	OpCanMerge         bool
	OpCanHash          bool
	// OpFamilyMethod carries a CREATE OPERATOR FAMILY statement's `USING
	// index_method` clause (e.g. "btree"). The executor resolves it to a
	// pg_am OID (catalog.AccessMethodOIDByName) and records the family in the
	// catalog operator-family registry so pg_dump's getOpfamilies/
	// dumpOpfamily re-emit `CREATE OPERATOR FAMILY name USING method;`. Empty
	// when the statement is not a CREATE OPERATOR FAMILY. DU-002 (M0119-0004).
	OpFamilyMethod string
}

// AlterOperatorSetStmt — `ALTER OPERATOR name (left_type, right_type) SET
// (option = value [, ...])`, PG's post-creation attribute-edit form
// (AlterOperator, operatorcmds.c). Only RESTRICT/JOIN may be changed freely,
// including removal via `= NONE`; COMMUTATOR/NEGATOR/MERGES/HASHES may only
// be set if not already set (a no-op re-statement of the same value is
// allowed). LEFTARG/RIGHTARG/FUNCTION/PROCEDURE are immutable after CREATE
// and raise a syntax error if named. M0119-0004 (DU-002), closes the
// slice-407 ledger follow-up (`0119-0004-create-operator-roundtrip.md`).
type AlterOperatorSetStmt struct {
	pos       int
	Name      ObjectName
	LeftType  string // "" for NONE/absent (unary operator lookup)
	RightType string
	// Restrict/Join carry the RESTRICT=/JOIN= selectivity estimator function
	// name; *Set distinguishes "clause given" from "not mentioned" — a bare
	// clause or explicit `= NONE` leaves the ObjectName zero-valued, which the
	// executor treats as clearing the estimator.
	Restrict    ObjectName
	RestrictSet bool
	Join        ObjectName
	JoinSet     bool
	// Commutator/Negator carry the COMMUTATOR=/NEGATOR= operator reference.
	Commutator    ObjectName
	CommutatorSet bool
	Negator       ObjectName
	NegatorSet    bool
	// Merges/Hashes carry the bare-or-`=bool` MERGES/HASHES flags; nil = not
	// mentioned in the SET list.
	Merges *bool
	Hashes *bool
}

func (s *AlterOperatorSetStmt) Pos() int  { return s.pos }
func (s *AlterOperatorSetStmt) stmtNode() {}

// TypeACLChange carries the parsed pieces of a GRANT/REVOKE … ON TYPE|DOMAIN …
// statement so the executor can update the OID-keyed ACL store and re-sync the
// heap-backed pg_type row. A type's acldefault('T', owner) grants USAGE to BOTH
// the owner and PUBLIC (structurally identical to the function EXECUTE default),
// so the executor seeds those implicit entries exactly as for proacl before applying the grantee change. M0119-0004-ACLHEAP.
type TypeACLChange struct {
	Revoke          bool     // true for REVOKE, false for GRANT
	IsDomain        bool     // ON DOMAIN (vs ON TYPE); both resolve to pg_type
	Privileges      []string // upper-cased privilege keywords; "ALL" left unexpanded
	TypeNames       []ObjectName
	Grantees        []string // role list after TO|FROM ("PUBLIC" preserved verbatim)
	WithGrantOption bool     // GRANT … WITH GRANT OPTION
	GrantOptionFor  bool     // REVOKE GRANT OPTION FOR …
	Cascade         bool     // REVOKE … CASCADE
	GrantedBy       string   // optional explicit grantor; "" = current session role
}

// DatabaseACLChange carries the parsed pieces of a GRANT/REVOKE … ON DATABASE …
// statement so the executor can update the OID-keyed ACL store and re-sync the
// heap-backed pg_database.datacl row. pg_database is a SHARED (cluster-wide)
// catalog — a single relfilenode, not duplicated per connected database like
// pg_type/pg_attribute — so the executor targets it directly with no
// mirror-to-postgres-DB step. A database's acldefault('d', owner) grants
// CREATE+TEMPORARY+CONNECT to the owner but only TEMPORARY+CONNECT to PUBLIC
// (PG withholds CREATE from the PUBLIC default — the one DATABASE-specific
// asymmetry vs TYPE/FUNCTION's uniform owner==PUBLIC default).
// M0119-0004-ACLHEAP (datacl half).
type DatabaseACLChange struct {
	Revoke          bool     // true for REVOKE, false for GRANT
	Privileges      []string // upper-cased privilege keywords; "ALL" left unexpanded
	DatabaseNames   []string
	Grantees        []string // role list after TO|FROM ("PUBLIC" preserved verbatim)
	WithGrantOption bool     // GRANT … WITH GRANT OPTION
	GrantOptionFor  bool     // REVOKE GRANT OPTION FOR …
	Cascade         bool     // REVOKE … CASCADE
	GrantedBy       string   // optional explicit grantor; "" = current session role
}

// RoleMembershipChange carries the parsed pieces of a `GRANT <role>[, ...]
// TO <role>[, ...] [WITH ADMIN OPTION] [GRANTED BY <role>]` or `REVOKE
// [{ADMIN|INHERIT|SET} OPTION FOR] <role>[, ...] FROM <role>[, ...] [GRANTED
// BY <role>] [CASCADE|RESTRICT]` statement, so the executor can update the
// (roleOID, memberOID)-keyed pg_auth_members registry. M0119-0004-ACLHEAP.
type RoleMembershipChange struct {
	Revoke bool // true for REVOKE, false for GRANT
	// RevokeOption is REVOKE's `{ADMIN|INHERIT|SET} OPTION FOR` prefix
	// (lower-cased "admin"/"inherit"/"set"), matching PG's ColId OPTION FOR
	// production (RevokeRoleStmt, gram.y) — only the named option flag is
	// cleared and the membership row itself survives (DelRoleMems's
	// RRG_REMOVE_{ADMIN,INHERIT,SET}_OPTION, user.c). "" (the common case)
	// means no prefix was given: the row is deleted entirely.
	RevokeOption string
	// WithAdminOption is GRANT's trailing `WITH ADMIN OPTION` (kept for
	// backward compatibility; equivalent to AdminOption != nil && *AdminOption).
	WithAdminOption bool
	// AdminOption/InheritOption/SetOption are the tri-state values captured
	// from GRANT's trailing `WITH { ADMIN | INHERIT | SET } { OPTION | TRUE
	// | FALSE } [, ...]` list (grant_role_opt_list, gram.y). nil means the
	// option was not named in this statement — PG's GRANT_ROLE_SPECIFIED_*
	// bitmask unset (user.c) — so an existing pg_auth_members row's value is
	// left untouched and a fresh row falls back to InitGrantRoleOptions'
	// defaults. A non-nil pointer is the explicit requested value.
	AdminOption   *bool
	InheritOption *bool
	SetOption     *bool
	Roles         []string // the role(s) being granted/revoked
	Grantees      []string // the member role(s) receiving/losing membership
	GrantedBy     string   // optional explicit grantor; "" = current session role
	// Cascade is REVOKE's trailing `CASCADE` keyword (RevokeRoleStmt's
	// opt_drop_behavior, gram.y). false covers both an explicit `RESTRICT`
	// and the unwritten default, which PG also treats as RESTRICT
	// (DROP_RESTRICT) — a REVOKE of a membership/ADMIN OPTION that has
	// dependent grants (grants the revoked member made, as grantor, using
	// that ADMIN OPTION) errors unless CASCADE is given. Meaningless for
	// GRANT (never set).
	Cascade bool
}

// TSDictOption is a single `key = value` pair from a CREATE TEXT SEARCH
// DICTIONARY statement's option list, excluding the TEMPLATE clause (captured
// separately on CompatNoopStmt.TSDictTemplate). Value is the literal text as
// written (unquoted for a string/identifier value, digits-only for a numeric
// one); IsNumeric distinguishes the two so the executor's serialization
// (mirroring PG's serialize_deflist) knows whether to re-quote it. DU-002
// slice 437.
// HasValue distinguishes a `key = value` entry from a bare `key` entry in an
// ALTER TEXT SEARCH DICTIONARY option list (gram.y's `definition` production
// allows a DefElem with no arg). CREATE TEXT SEARCH DICTIONARY's option
// parsing never produces a bare entry (see ddl.go's `text search dictionary`
// CREATE-tail parse, which only records an option once it has seen the `=`),
// so this field is unused/false there; ALTER's option-list parser
// (parseAlterTSDictOptionList) is the only producer of HasValue=false
// entries, meaning "remove this key without adding a new value" — mirroring
// AlterTSDictionary's `if (defel->arg)` check (tsearchcmds.c).
type TSDictOption struct {
	Key       string
	Value     string
	IsNumeric bool
	HasValue  bool
	// Func is the value read as a (possibly qualified) function name, set
	// for CREATE TEXT SEARCH PARSER and TEMPLATE, whose options name their
	// support functions (defGetQualifiedName). M0110-0001o.
	Func ObjectName `dump:"omitempty"`
}

// AlterTSDictStmt is `ALTER TEXT SEARCH DICTIONARY name <action>`
// (tsearchcmds.c's AlterTSDictionaryStmt/RenameStmt/AlterObjectSchemaStmt for
// OBJECT_TSDICTIONARY). Action is one of:
//   - "rename": RENAME TO newname
//   - "setschema": SET SCHEMA newschema
//   - "options": ( key [= value] [, ...] ) — merges the option list into the
//     dictionary's existing dictinitoption, per-key remove-then-maybe-add
//     (catalog.InMemory.AlterTSDictOptions).
//
//   - "owner": OWNER TO newowner
type AlterTSDictStmt struct {
	pos       int
	DictName  ObjectName
	Action    string
	NewOwner  string
	NewName   string
	NewSchema string
	Options   []TSDictOption // for Action == "options"
}

func (s *AlterTSDictStmt) Pos() int  { return s.pos }
func (s *AlterTSDictStmt) stmtNode() {}

// AlterTSConfigStmt is `ALTER TEXT SEARCH CONFIGURATION name <action>`
// (tsearchcmds.c's AlterTSConfigurationStmt). Action is one of:
//   - "addmapping": ADD MAPPING FOR tokentype [, ...] WITH dictionary [, ...]
//     (ALTER_TSCONFIG_ADD_MAPPING). Each named token type gets its own
//     ordered dictionary list; re-adding a token type already mapped is a
//     23505 unique-violation in real PG (MakeConfigurationMapping's mapseqno
//     restarts at 1 per call), enforced by the executor.
//   - "dropmapping": DROP MAPPING [IF EXISTS] FOR tokentype [, ...]
//     (ALTER_TSCONFIG_DROP_MAPPING); IfExists suppresses the "mapping...does
//     not exist" error PG raises via drop_tsconfig_mapping.
//   - "rename": RENAME TO newname.
//   - "setschema": SET SCHEMA newschema.
//   - "replacedict": ALTER MAPPING [FOR tokentype [, ...]] REPLACE olddict
//     WITH newdict (ALTER_TSCONFIG_REPLACE_DICT /
//     ALTER_TSCONFIG_REPLACE_DICT_FOR_TOKEN). An empty TokenTypes means the
//     bare form, which substitutes the dictionary across every token type
//     the configuration maps (tsearchcmds.c's MakeConfigurationMapping
//     replace path treats an empty token list as "match all").
//   - "altermapping": ALTER MAPPING FOR tokentype [, ...] WITH dictionary
//     [, ...] (ALTER_TSCONFIG_ALTER_MAPPING_FOR_TOKEN, override=true).
//     Replaces each named token type's entire dictionary list wholesale
//     (delete-then-insert in MakeConfigurationMapping's override path), as
//     opposed to ADD MAPPING's append (which 23505s on an existing token
//     type) or REPLACE's single-OID substitution. Reuses the Dictionaries
//     field, same shape as "addmapping".
//
//   - "owner": OWNER TO newowner.
//
// DU-002 slice 446 (M0119-0004); rename/setschema/dropmapping added as a
// slice 446 follow-up; replacedict added as a further follow-up; altermapping
// added as a further follow-up still.
type AlterTSConfigStmt struct {
	pos          int
	ConfigName   ObjectName
	Action       string // "addmapping" | "dropmapping" | "rename" | "setschema" | "replacedict"
	TokenTypes   []string
	Dictionaries []ObjectName // for Action == "addmapping" | "altermapping"
	IfExists     bool         // for Action == "dropmapping"
	NewOwner     string       // for Action == "owner"
	NewName      string       // for Action == "rename"
	NewSchema    string       // for Action == "setschema"
	OldDict      ObjectName   // for Action == "replacedict"
	NewDict      ObjectName   // for Action == "replacedict"
}

func (s *AlterTSConfigStmt) Pos() int  { return s.pos }
func (s *AlterTSConfigStmt) stmtNode() {}

// ParameterACLChange carries the parsed pieces of a GRANT/REVOKE … ON
// PARAMETER … statement (pg_parameter_acl, GUC-level ACLs) so the executor
// can update the synthetic-OID-keyed ACL store. Unlike TypeACLChange/
// DatabaseACLChange, pg_parameter_acl is a goopg-virtual-only catalog with no
// heap relfilenode to re-sync (a GUC name is not a real on-disk object the
// way a type or database row is), so the executor applies the change
// directly to the in-memory store. ParamNames are raw dotted strings rather
// than ObjectName — a dot in a GUC name such as "pgaudit.log" is not a schema
// separator (gram.y's parameter_name production, not qualified_name).
// M0119-0004-ACLHEAP (parameter ACL half).
type ParameterACLChange struct {
	Revoke          bool     // true for REVOKE, false for GRANT
	Privileges      []string // upper-cased; "SET" | "ALTER SYSTEM" | "ALL"/"ALL PRIVILEGES"
	ParamNames      []string // lower-cased dotted GUC names
	Grantees        []string // role list after TO|FROM ("PUBLIC" preserved verbatim)
	WithGrantOption bool     // GRANT … WITH GRANT OPTION
	GrantOptionFor  bool     // REVOKE GRANT OPTION FOR …
	Cascade         bool     // REVOKE … CASCADE
	GrantedBy       string   // optional explicit grantor; "" = current session role
}

// LargeObjectACLChange carries a GRANT / REVOKE … ON LARGE OBJECT <oid>[, …]
// statement (gram.y privilege_target LARGE_P OBJECT_P NumericOnly_list). The
// executor rewrites each object's pg_largeobject_metadata.lomacl.
// M0149-0001h1a.
type LargeObjectACLChange struct {
	Revoke          bool
	GrantOptionFor  bool     // REVOKE GRANT OPTION FOR …
	Privileges      []string // upper-cased; "ALL" / "ALL PRIVILEGES" unexpanded
	Objects         []string // the OIDs as written
	Grantees        []string // role list after TO|FROM ("PUBLIC" preserved)
	WithGrantOption bool
	GrantedBy       string
	Cascade         bool // REVOKE … CASCADE
}

// ObjectACLChange is GRANT / REVOKE … ON [TABLE] | SEQUENCE | SCHEMA |
// FUNCTION | PROCEDURE | ROUTINE | FOREIGN SERVER | FOREIGN DATA WRAPPER, and
// ON ALL … IN SCHEMA (GrantStmt with those object types). M0146-0161a.
type ObjectACLChange struct {
	Revoke          bool
	GrantOptionFor  bool               // REVOKE GRANT OPTION FOR …
	ObjClass        string             // "table", "sequence", …, "foreign-data wrapper"
	AllInSchema     bool               // Objects are schema names
	Privileges      []string           // upper-cased; "ALL" / "ALL PRIVILEGES" unexpanded
	Objects         []ObjectName       // nil for routines named one by one
	Routines        []DropFunctionItem // nil Args: no argument list was given
	Grantees        []string           // role list after TO|FROM ("PUBLIC" preserved)
	WithGrantOption bool
	GrantedBy       string
	Cascade         bool // REVOKE … CASCADE
}

// AlterDefaultPrivilegesStmt represents `ALTER DEFAULT PRIVILEGES [FOR ROLE|USER
// role_list] [IN SCHEMA schema_list] {GRANT ...} | {REVOKE ...}` — sets the
// privileges automatically granted on objects created later by the target
// role(s), materialized as pg_default_acl rows (executor →
// execAlterDefaultPrivileges). Mirrors gram.y's AlterDefaultPrivilegesStmt/
// DefACLAction. M0110-0001 (DU-002 slice 438 follow-up).
type AlterDefaultPrivilegesStmt struct {
	pos int
	// Roles is the FOR ROLE|USER role_list target; empty means the current
	// user (goopg: "postgres", matching current_user's hardcoded resolution
	// elsewhere in this codebase).
	Roles []string
	// Schemas is the IN SCHEMA schema_list target; empty means a global
	// default (defaclnamespace = 0). PostgreSQL rejects IN SCHEMA combined
	// with ObjType "schema"/"largeobject" (0LP01) — validated by the
	// executor, not here.
	Schemas []string
	// Revoke is true for the REVOKE form, false for GRANT.
	Revoke bool
	// GrantOptionFor is true for "REVOKE GRANT OPTION FOR ...".
	GrantOptionFor bool
	// ObjType is one of "table"|"sequence"|"function"|"type"|"schema"|
	// "largeobject" (ROUTINES/PROCEDURES fold into "function", matching real
	// PG's defacl_privilege_target production).
	ObjType string
	// Privileges is the raw (upper-cased) privilege keyword list, or
	// ["ALL"]/["ALL PRIVILEGES"] — left unexpanded for the executor.
	Privileges []string
	// Grantees is the TO|FROM role list ("PUBLIC" preserved verbatim).
	Grantees []string
	// WithGrantOption is GRANT ... WITH GRANT OPTION.
	WithGrantOption bool
	Cascade         bool // REVOKE ... CASCADE
}

func (s *AlterDefaultPrivilegesStmt) Pos() int { return s.pos }
func (s *AlterDefaultPrivilegesStmt) stmtNode() {}

// ColumnPrivilege pairs a single column-grantable privilege keyword with the
// parenthesised column list it applies to, e.g. `SELECT (a, b)`. PostgreSQL's
// column-grant grammar attaches an independent column list to each privilege
// (`GRANT SELECT (a), UPDATE (b) ON …`), so a column GRANT carries a slice of
// these. The privilege is upper-cased; "ALL"/"ALL PRIVILEGES" is left
// unexpanded for the executor to fan out to INSERT/SELECT/UPDATE/REFERENCES.
// M0119-0004-ACLHEAP (attacl half).
type ColumnPrivilege struct {
	Privilege string   // "SELECT" | "INSERT" | "UPDATE" | "REFERENCES" | "ALL" | "ALL PRIVILEGES"
	Columns   []string // unquoted column names the privilege applies to
}

// AttrACLChange carries the parsed pieces of a column-level GRANT/REVOKE —
// `GRANT <priv>(<cols>) ON [TABLE] <name> TO <roles>` — so the executor can
// update the (relOID, attnum)-keyed column ACL store and re-sync the heap-backed
// pg_attribute.attacl. Unlike a type, a column has NO acldefault('c', owner)
// entry, so attacl is NULL until the first column GRANT and returns to NULL once
// the last privilege is revoked (no implicit owner/PUBLIC seeding).
// M0119-0004-ACLHEAP (attacl half).
type AttrACLChange struct {
	Revoke          bool              // true for REVOKE, false for GRANT
	Privileges      []ColumnPrivilege // per-privilege column lists (≥1)
	TableNames      []ObjectName      // relation(s) after ON [TABLE]
	Grantees        []string          // role list after TO|FROM ("PUBLIC" preserved verbatim)
	WithGrantOption bool              // GRANT … WITH GRANT OPTION
	GrantedBy       string            // optional explicit grantor; "" = current session role
}

func (s *DropCompatStmt) Pos() int  { return s.pos }
func (s *DropCompatStmt) stmtNode() {}

func (s *CompatNoopStmt) Pos() int  { return s.pos }
func (s *CompatNoopStmt) stmtNode() {}

// CommentOnStmt represents a COMMENT ON statement for objects goopg tracks
// (TABLE, INDEX, COLUMN, CONSTRAINT, STATISTICS, VIEW, SEQUENCE, SCHEMA). The
// executor stores the description in pg_description via catalog.SetComment.
// M0097-0023; VIEW/SEQUENCE/SCHEMA added in DU-002 slice 145.
type CommentOnStmt struct {
	pos         int
	ObjKind     string        // "table", "index", "column", "constraint", "statistics", "view", "sequence", "schema", "function"
	ObjName     ObjectName    // table/index name, or table for constraint/column, or routine name for function
	SubName     string        // column name (ObjKind=column) or constraint name (ObjKind=constraint)
	Args        []FunctionArg // routine argument signature (ObjKind=function); nil for all other kinds
	CastSource  string        // cast source type (ObjKind=cast); resolved to castsource OID at exec time
	CastTarget  string        // cast target type (ObjKind=cast); resolved to casttarget OID at exec time
	ArgTypes    []string      `dump:"omitempty"` // operand types (ObjKind=operator), "none" for a missing one
	UsingMethod string        `dump:"omitempty"` // access method of an operator class or family; language of a transform
	Description string        // comment text; empty string = IS NULL (delete comment)
}

func (s *CommentOnStmt) Pos() int  { return s.pos }
func (s *CommentOnStmt) stmtNode() {}

// CreateStatisticsStmt represents CREATE STATISTICS name ON ... FROM table. M0097-0023.
type CreateStatisticsStmt struct {
	pos         int
	Name        ObjectName // statistics object name (possibly schema-qualified)
	FromTable   ObjectName // the table the statistics are defined on
	IfNotExists bool
	// Kinds holds the explicitly-requested statistics kinds from the optional
	// `(ndistinct, dependencies, mcv)` clause, lowercased. Empty means the
	// default (all kinds), matching PG which stores all three when unspecified.
	// pg_get_statisticsobjdef re-emits the clause only when not all kinds are
	// enabled. DU-002 slice 314.
	Kinds []string
	// Columns holds the simple column names from the `ON a, b` list. DU-002 slice 314.
	Columns []string
	// Exprs holds the parsed expression targets from the ON list (`ON (a + b)`),
	// in order. The executor deparses them for pg_get_statisticsobjdef so an
	// expression-statistics object round-trips through pg_dump. DU-002 slice 316.
	Exprs []Expr
	// HasExpr reports that the ON list contained a non-simple-column target (an
	// expression). When set but Exprs is empty the expression could not be parsed
	// (tolerant fallback), so the dump path declines to reconstruct the object.
	HasExpr bool
}

func (s *CreateStatisticsStmt) Pos() int  { return s.pos }
func (s *CreateStatisticsStmt) stmtNode() {}

// AlterStatisticsStmt represents `ALTER STATISTICS name SET STATISTICS n` and
// the RENAME TO / OWNER TO / SET SCHEMA forms. The statistics target governs
// the sample size used for the extended-statistics object; PG stores it in
// pg_statistic_ext.stxstattarget. The value round-trips through pg_dump
// (dumpStatisticsExt emits the ALTER whenever stxstattarget >= 0). DU-002
// slice 317; RENAME/OWNER/SET SCHEMA added DU-002 slice 441.
type AlterStatisticsStmt struct {
	pos      int
	Name     ObjectName // statistics object name (possibly schema-qualified)
	IfExists bool
	// Target is the new statistics target. A negative value (-1) resets the
	// object to the default (PG stores stxstattarget=NULL). Only meaningful when
	// HasTarget is set.
	Target int
	// HasTarget reports the statement carried a SET STATISTICS clause (vs
	// Action carrying a RENAME/OWNER/SET SCHEMA form instead).
	HasTarget bool
	// Action selects a RENAME/OWNER/SET SCHEMA form: "rename" | "owner" |
	// "setschema" | "" (SET STATISTICS, gated by HasTarget, or an unmodelled
	// form). DU-002 slice 441.
	Action    string
	NewName   string // for Action == "rename"
	NewOwner  string // for Action == "owner"; "current_user" sentinel like ALTER TABLE
	NewSchema string // for Action == "setschema"
}

func (s *AlterStatisticsStmt) Pos() int  { return s.pos }
func (s *AlterStatisticsStmt) stmtNode() {}

// AlterSchemaStmt represents `ALTER SCHEMA name RENAME TO newname` and
// `ALTER SCHEMA name OWNER TO {new_owner | CURRENT_ROLE | CURRENT_USER |
// SESSION_USER}` — the only two forms real PostgreSQL's grammar defines for
// ALTER SCHEMA (schemacmds.c's RenameSchema / AlterSchemaOwner). Previously
// goopg had no dedicated case at all: ALTER SCHEMA fell into the blanket
// "schema/view/collation/..." compat-stub loop in parseAlter, which silently
// consumed and discarded both forms — a functional no-op, not merely a
// mistagging bug, the same class of gap ALTER VIEW had before DU-002 slice
// 440. DU-002 slice 440 resume point (3) (M0110-0001).
type AlterSchemaStmt struct {
	pos  int
	Name string // schema name (never qualified — schemas aren't nested)
	// Action selects the form: "rename" | "owner".
	Action   string
	NewName  string // for Action == "rename"
	NewOwner string // for Action == "owner"; "current_user" sentinel like ALTER TABLE
}

func (s *AlterSchemaStmt) Pos() int  { return s.pos }
func (s *AlterSchemaStmt) stmtNode() {}

// AlterDomainStmt — ALTER DOMAIN name RENAME TO newname / OWNER TO role /
// RENAME CONSTRAINT old TO new / SET DEFAULT expr / DROP DEFAULT. Real
// PostgreSQL's AlterDomainStmt production also covers SET/DROP NOT NULL and
// SET SCHEMA — those still parse as a no-op (see parseAlter's "domain"
// branch). M0122-0005 domain follow-up (RENAME TO/OWNER TO); RENAME
// CONSTRAINT, ADD/DROP CONSTRAINT, and SET/DROP DEFAULT added in later
// follow-ups.
type AlterDomainStmt struct {
	pos  int
	Name string
	// Schema is the qualifying schema of Name ("" when bare). M0110-0001e2a.
	Schema string
	// Action selects the form: "rename" | "owner" | "renameconstraint" |
	// "addconstraint" | "dropconstraint" | "setdefault" | "dropdefault".
	Action            string
	NewName           string // for Action == "rename"; the schema for "schema"
	NewOwner          string // for Action == "owner"; "current_user" sentinel like ALTER SCHEMA
	ConstraintName    string // for Action == "renameconstraint": the existing constraint name; also the (optional) explicit name for "addconstraint", and the target name for "dropconstraint"
	NewConstraintName string // for Action == "renameconstraint": the new constraint name
	CheckExpr         string   // for Action == "addconstraint": raw CHECK predicate text (e.g. "VALUE > 0"), mirrors DomainCheckClause.Expr
	NotValid          bool     // for Action == "addconstraint": existing rows are not checked
	IfExists          bool     // for Action == "dropconstraint": IF EXISTS
	DefaultExpr       Expr     // for Action == "setdefault": the new DEFAULT expression AST, mirrors CreateDomainStmt.Default
}

func (s *AlterDomainStmt) Pos() int  { return s.pos }
func (s *AlterDomainStmt) stmtNode() {}

// LockTableRelation is one relation target inside a LOCK TABLE statement.
type LockTableRelation struct {
	Schema string
	Name   string
	Only   bool `dump:"omitempty"` // not the children
}

// LockTableStmt — `LOCK [TABLE] [ONLY] rel [, ...] [IN lock_mode MODE] [NOWAIT]`.
// Mode is the PostgreSQL lock mode name (e.g. "AccessExclusiveLock"). M0097.
type LockTableStmt struct {
	pos       int
	Relations []LockTableRelation
	Mode      string // PostgreSQL lock mode name
	NoWait    bool
}

func (s *LockTableStmt) Pos() int  { return s.pos }
func (s *LockTableStmt) stmtNode() {}

// CreatePublicationStmt — `CREATE PUBLICATION name [FOR ALL TABLES |
// FOR TABLE t1 [, t2 ...]] [WITH (k = v, ...)]`. v0 honours
// `publish = 'insert,update,delete'`; truncate / row filters /
// column lists are out of scope. See
// docs/design/0008-0003-publication-subscription-ddl.md.
type CreatePublicationStmt struct {
	pos       int
	Name      string
	AllTables bool
	Tables    []ObjectName
	// TableColumns is parallel to Tables: each table's publication column
	// list (`FOR TABLE t (a, b)`, gram.y opt_column_list), nil when none.
	TableColumns [][]string
	// TableWhere is parallel to Tables: each table's row filter
	// (`FOR TABLE t WHERE (expr)`, gram.y PublicationObjSpec's
	// OptWhereClause), nil when none. M0149-0059c.
	TableWhere []Expr
	// TableOnly is parallel to Tables: true for `TABLE ONLY t`, which
	// publishes t without its inheritance children (OpenTableList's
	// recurse = false). M0149-0059c.
	TableOnly []bool
	// Schemas are the `TABLES IN SCHEMA s` items (gram.y PublicationObjSpec
	// PUBLICATIONOBJ_TABLES_IN_SCHEMA), in order; CURRENT_SCHEMA is kept as
	// PubCurrentSchema for the executor to resolve.
	Schemas []string
	With    map[string]string
}

// PubCurrentSchema stands for `TABLES IN SCHEMA CURRENT_SCHEMA`
// (PUBLICATIONOBJ_TABLES_IN_CUR_SCHEMA) in a publication's Schemas.
const PubCurrentSchema = "\x00current_schema"

func (s *CreatePublicationStmt) Pos() int  { return s.pos }
func (s *CreatePublicationStmt) stmtNode() {}

// DropPublicationStmt — `DROP PUBLICATION [IF EXISTS] name`.
type DropPublicationStmt struct {
	pos      int
	IfExists bool
	Name     string // the first of Names
	// Names lists every publication `DROP PUBLICATION a, b` names, in
	// order.
	Names []string
}

func (s *DropPublicationStmt) Pos() int  { return s.pos }
func (s *DropPublicationStmt) stmtNode() {}

// CreateSubscriptionStmt — `CREATE SUBSCRIPTION name CONNECTION 'conninfo'
// PUBLICATION pub [, pub2 ...] [WITH (slot_name = ..., enabled = ...)]`.
type CreateSubscriptionStmt struct {
	pos          int
	Name         string
	Conninfo     string
	Publications []string
	With         map[string]string
}

func (s *CreateSubscriptionStmt) Pos() int  { return s.pos }
func (s *CreateSubscriptionStmt) stmtNode() {}

// DropSubscriptionStmt — `DROP SUBSCRIPTION [IF EXISTS] name`.
type DropSubscriptionStmt struct {
	pos      int
	IfExists bool
	Name     string
}

func (s *DropSubscriptionStmt) Pos() int  { return s.pos }
func (s *DropSubscriptionStmt) stmtNode() {}

// AlterPublicationTablesStmt — `ALTER PUBLICATION name { ADD | SET | DROP }
// TABLE [ONLY] t [*] [, ...]` (gram.y AlterPublicationStmt with a
// pub_obj_list of TABLE objects; publicationcmds.c AlterPublicationTables).
// Action is "add", "set" or "drop". pg_dump writes publication membership
// as `ALTER PUBLICATION p ADD TABLE ONLY s.t;`.
type AlterPublicationTablesStmt struct {
	pos    int
	Name   string
	Action string
	Tables []ObjectName
	// TableWhere is parallel to Tables: each table's row filter
	// (`ADD | SET TABLE t WHERE (expr)`), nil when none. M0149-0059c.
	TableWhere []Expr
	// TableOnly is parallel to Tables: true for `TABLE ONLY t`.
	TableOnly []bool
	// TableColumns is parallel to Tables: each table's column list
	// (`ADD | SET TABLE t (a, b)`), nil when none. M0149-0060.
	TableColumns [][]string
	// Schemas are the `TABLES IN SCHEMA s` items (PubCurrentSchema for
	// CURRENT_SCHEMA).
	Schemas []string
}

func (s *AlterPublicationTablesStmt) Pos() int  { return s.pos }
func (s *AlterPublicationTablesStmt) stmtNode() {}

// AlterPublicationOptionsStmt — `ALTER PUBLICATION name SET ( option = value
// [, ...] )` (publicationcmds.c AlterPublicationOptions).
type AlterPublicationOptionsStmt struct {
	pos  int
	Name string
	With map[string]string
}

func (s *AlterPublicationOptionsStmt) Pos() int  { return s.pos }
func (s *AlterPublicationOptionsStmt) stmtNode() {}

// AlterPublicationOwnerStmt — `ALTER PUBLICATION name OWNER TO { new_owner |
// CURRENT_ROLE | CURRENT_USER | SESSION_USER }`. The only ALTER PUBLICATION
// form goopg models (RENAME TO / SET / ADD|DROP|SET TABLE fall through to the
// generic compatibility no-op). M0119-0004 (DU-002, loop #65 ledger
// follow-up).
type AlterPublicationOwnerStmt struct {
	pos      int
	Name     string
	NewOwner string // "current_user" sentinel resolves to the invoking role, mirrors AlterCollationStmt
}

func (s *AlterPublicationOwnerStmt) Pos() int  { return s.pos }
func (s *AlterPublicationOwnerStmt) stmtNode() {}

// AlterPublicationRenameStmt — `ALTER PUBLICATION name RENAME TO newname`
// (RenameStmt with OBJECT_PUBLICATION). Before M0149-0043b it fell through
// to the compatibility no-op and left the publication's name unchanged.
type AlterPublicationRenameStmt struct {
	pos     int
	Name    string
	NewName string
}

func (s *AlterPublicationRenameStmt) Pos() int  { return s.pos }
func (s *AlterPublicationRenameStmt) stmtNode() {}

// AlterSubscriptionOwnerStmt — `ALTER SUBSCRIPTION name OWNER TO { new_owner |
// CURRENT_ROLE | CURRENT_USER | SESSION_USER }`. The only ALTER SUBSCRIPTION
// form goopg models (RENAME TO / SET / SKIP fall through to the generic
// compatibility no-op). M0119-0004 (DU-002, loop #65 ledger follow-up).
type AlterSubscriptionOwnerStmt struct {
	pos      int
	Name     string
	NewOwner string // "current_user" sentinel resolves to the invoking role, mirrors AlterCollationStmt
}

func (s *AlterSubscriptionOwnerStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionOwnerStmt) stmtNode() {}

// AlterSubscriptionEnableStmt — `ALTER SUBSCRIPTION name ENABLE | DISABLE`
// (AlterSubscription's ALTER_SUBSCRIPTION_ENABLED kind, subscriptioncmds.c).
// Enabled carries true for ENABLE, false for DISABLE.
type AlterSubscriptionEnableStmt struct {
	pos     int
	Name    string
	Enabled bool
}

func (s *AlterSubscriptionEnableStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionEnableStmt) stmtNode() {}

// AlterSubscriptionSkipStmt — `ALTER SUBSCRIPTION name SKIP ( lsn = 'X/Y' |
// NONE )` (AlterSubscription's ALTER_SUBSCRIPTION_SKIP; gram.y
// AlterSubscriptionStmt's SKIP definition arm). Options is the raw
// definition list; the executor accepts only lsn. M0149-0071b.
type AlterSubscriptionSkipStmt struct {
	pos     int
	Name    string
	Options map[string]string
}

func (s *AlterSubscriptionSkipStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionSkipStmt) stmtNode() {}

// AlterSubscriptionRenameStmt — `ALTER SUBSCRIPTION name RENAME TO newname`
// (gram.y RenameStmt, OBJECT_SUBSCRIPTION). M0149-0080e.
type AlterSubscriptionRenameStmt struct {
	pos     int
	Name    string
	NewName string
}

func (s *AlterSubscriptionRenameStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionRenameStmt) stmtNode() {}

// AlterSubscriptionConnectionStmt — `ALTER SUBSCRIPTION name CONNECTION
// 'conninfo'` (AlterSubscription's ALTER_SUBSCRIPTION_CONNECTION).
// M0149-0080d.
type AlterSubscriptionConnectionStmt struct {
	pos      int
	Name     string
	Conninfo string
}

func (s *AlterSubscriptionConnectionStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionConnectionStmt) stmtNode() {}

// AlterSubscriptionSetStmt — `ALTER SUBSCRIPTION name SET ( option = value
// [, ...] )` (ALTER_SUBSCRIPTION_OPTIONS). Options is the raw WITH-style
// key/value map; slot_name is modelled (NONE disassociates the slot), the
// remaining supported options are accepted-not-modelled like their CREATE
// twins, and an unsupported key is 42601 "unrecognized subscription
// parameter".
type AlterSubscriptionSetStmt struct {
	pos     int
	Name    string
	Options map[string]string
}

func (s *AlterSubscriptionSetStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionSetStmt) stmtNode() {}

// AlterSubscriptionPublicationsStmt is ALTER SUBSCRIPTION name
// { SET | ADD | DROP } PUBLICATION name_list [WITH (...)] —
// AlterSubscription's ALTER_SUBSCRIPTION_{SET,ADD,DROP}_PUBLICATION kinds
// (gram.y:10873-10901, bare name_list; subscriptioncmds.c:1374-1475).
// Action is "set", "add" or "drop"; the WITH options carry refresh and
// copy_data (the arms' supported_opts). Action "refresh" is
// ALTER_SUBSCRIPTION_REFRESH (REFRESH PUBLICATION [WITH (copy_data)]),
// with no publication list.
type AlterSubscriptionPublicationsStmt struct {
	pos          int
	Name         string
	Action       string
	Publications []string
	Options      map[string]string
}

func (s *AlterSubscriptionPublicationsStmt) Pos() int  { return s.pos }
func (s *AlterSubscriptionPublicationsStmt) stmtNode() {}

// CreateEventTriggerStmt — `CREATE EVENT TRIGGER name ON event
//
//	[WHEN filtervar IN (value [, ...]) [AND filtervar IN (value [, ...])]]
//	EXECUTE {FUNCTION|PROCEDURE} funcname()`.
//
// goopg never fires event triggers (no DDL hook invokes evtfoid) — this only
// round-trips the DDL through pg_dump (pg_event_trigger virtual view →
// getEventTriggers/dumpEventTrigger). DU-002 (M0119-0004). DROP EVENT TRIGGER
// reuses the generic DropCompatStmt (see execDropCompat's "event trigger" case).
type CreateEventTriggerStmt struct {
	pos   int
	Name  string
	Event string
	// FilterVar is the WHEN clause's filter-variable name ("tag" is the only
	// one PostgreSQL recognises today); "" if there is no WHEN clause.
	// Last-write-wins across multiple AND-joined clauses — kept only for
	// back-compat with existing single-clause callers; use FilterVars for the
	// full clause-order sequence (needed to detect a duplicate filter
	// variable the way event_trigger.c's CreateEventTrigger does).
	FilterVar  string
	FilterVars []string // one entry per WHEN <var> IN (...) clause, in source order
	Tags       []string // WHEN <FilterVar> IN (...) values, unquoted
	FuncName   ObjectName
}

func (s *CreateEventTriggerStmt) Pos() int  { return s.pos }
func (s *CreateEventTriggerStmt) stmtNode() {}

// CreateAccessMethodStmt — `CREATE ACCESS METHOD name TYPE {INDEX|TABLE}
// HANDLER handler_name`.
//
// goopg never invokes a user-defined access method (no pluggable table/index
// storage engine) — this only round-trips the DDL through pg_dump
// (pg_am virtual view → getAccessMethods/dumpAccessMethod). DU-002
// (M0119-0004). DROP ACCESS METHOD reuses the generic DropCompatStmt (see
// execDropCompat's "access method" case).
type CreateAccessMethodStmt struct {
	pos         int
	Name        string
	AMType      string // "i" (INDEX) or "t" (TABLE) — pg_am.amtype
	HandlerName ObjectName
}

// CreateLanguageStmt — CREATE [OR REPLACE] [TRUSTED] [PROCEDURAL] LANGUAGE
// name [HANDLER handler [INLINE inline] [VALIDATOR validator | NO
// VALIDATOR]] (gram.y CreatePLangStmt). A bare CREATE LANGUAGE name (no
// HANDLER) is PG's extension-backed form. M0110-0001c.
type CreateLanguageStmt struct {
	pos       int
	Replace   bool
	Trusted   bool
	Name      string
	Handler   *ObjectName // nil: no HANDLER clause
	Inline    *ObjectName
	Validator *ObjectName
}

func (s *CreateLanguageStmt) Pos() int  { return s.pos }
func (s *CreateLanguageStmt) stmtNode() {}

func (s *CreateAccessMethodStmt) Pos() int  { return s.pos }
func (s *CreateAccessMethodStmt) stmtNode() {}

// AlterEventTriggerStmt — one of:
//
//	ALTER EVENT TRIGGER name DISABLE
//	ALTER EVENT TRIGGER name ENABLE [REPLICA|ALWAYS]
//	ALTER EVENT TRIGGER name RENAME TO new_name
//	ALTER EVENT TRIGGER name OWNER TO { new_owner | CURRENT_ROLE | CURRENT_USER | SESSION_USER }
//
// mirroring AlterPublicationOwnerStmt/AlterSubscriptionOwnerStmt's scope: the
// only ALTER EVENT TRIGGER forms goopg models. DU-002 (M0119-0004, loop #69
// ledger follow-up).
type AlterEventTriggerStmt struct {
	pos  int
	Name string
	// Action selects which field below is populated: "enable", "enable_replica",
	// "enable_always", "disable", "rename", "owner".
	Action   string
	NewName  string // Action == "rename"
	NewOwner string // Action == "owner"; "current_user" sentinel mirrors AlterPublicationOwnerStmt
}

func (s *AlterEventTriggerStmt) Pos() int  { return s.pos }
func (s *AlterEventTriggerStmt) stmtNode() {}

// TruncateStmt — `TRUNCATE [TABLE] name [, …] [CASCADE|RESTRICT]`.
type TruncateStmt struct {
	pos             int
	Names           []ObjectName
	Only            []bool // parallel to Names: true = ONLY (skip inheritance children)
	Behavior        DropBehavior
	RestartIdentity bool // RESTART IDENTITY (false = CONTINUE IDENTITY default)
}

func (s *TruncateStmt) Pos() int  { return s.pos }
func (s *TruncateStmt) stmtNode() {}

// AlterTableActionKind discriminates the per-clause action of an
// ALTER TABLE statement.
type AlterTableActionKind int

const (
	AlterTableAddPrimaryKey AlterTableActionKind = iota
	AlterTableAddColumn
	AlterTableAddCheck // ADD [CONSTRAINT name] CHECK (expr)
	AlterTableNoOp     // Unknown constraint type accepted as no-op
	// AlterTableAddForeignKey is `ADD [CONSTRAINT name] FOREIGN
	// KEY (cols) REFERENCES table (cols) [NOT DEFERRABLE |
	// DEFERRABLE]`. v0 parses it for compatibility with HammerDB
	// TPC-H's post-load FK pass; enforcement is a no-op until
	// the constraint subsystem lands. See
	// docs/design/0003-0004-hammerdb-tpch-integration.md.
	AlterTableAddForeignKey
	// AlterTableAttachPartition — `ATTACH PARTITION child FOR VALUES …`.
	// Registers an existing table as a partition of the parent. M0096-0007.
	AlterTableAttachPartition
	// AlterTableDetachPartition — `DETACH PARTITION child`.
	// Removes a table from its partition parent. M0097-0028.
	AlterTableDetachPartition
	// AlterTableAddExclude — `ADD [CONSTRAINT name] EXCLUDE USING method
	// (col WITH op) [INCLUDE (cols)]`. Creates an exclusion constraint backed
	// by an index. DU-002.
	AlterTableAddExclude
	// AlterTableDropConstraint — `DROP CONSTRAINT name [RESTRICT|CASCADE]`.
	// For PK constraints, checks view→constraint dependencies before dropping.
	// M0097-0036 (functional_deps).
	AlterTableDropConstraint
	// AlterTableRenameTable — `RENAME TO new_name`.
	// Checks that the new name is not already taken. M0097-regress.
	AlterTableRenameTable
	// AlterTableRenameColumn — `RENAME COLUMN old TO new`.
	// Validates old column exists, new name not a system column, and no
	// inheritance child already has a column with the new name. M0097-regress.
	AlterTableRenameColumn
	// AlterTableInherit — `INHERIT parent_table`.
	// Registers an existing table as an inheritance child of the given parent.
	// Mirrors `CREATE TABLE child () INHERITS (parent)` at run time. M0097-0048.
	AlterTableInherit
	// AlterTableNoInherit — `NO INHERIT parent_table`.
	// Removes the inheritance relationship; no-op in goopg v0. M0097-0048.
	AlterTableNoInherit
	// AlterTableAlterColumnSet — `ALTER COLUMN name SET (options)`.
	// For heap tables this is a no-op in goopg v0; for indexes it raises
	// an appropriate error (M0097-0023 btree_index parity).
	AlterTableAlterColumnSet
	// AlterTableAlterColumnReset — `ALTER COLUMN name RESET (options)`.
	// Clears the named per-column attribute options (e.g. n_distinct) from
	// catalog.Column.Options; unnamed options are left untouched. Mirrors
	// AlterTableAlterColumnSet's dump-fidelity-only scope. SetOptions holds
	// the option names to clear.
	AlterTableAlterColumnReset
	// AlterTableAlterColumnType — `ALTER COLUMN name TYPE newtype`.
	// Changes the column type in the catalog and rewrites existing heap rows
	// to re-encode them with the new type. M0097-0022.
	AlterTableAlterColumnType
	// AlterTableDropColumn — `DROP [COLUMN] [IF EXISTS] name [RESTRICT|CASCADE]`.
	// Marks the named column as dropped (hidden from user queries) while
	// retaining its heap slot for backward heap-tuple compatibility. M0097-0028.
	AlterTableDropColumn
	// AlterTableAddUnique — `ADD [CONSTRAINT name] UNIQUE (cols) [INCLUDE (incl)]`.
	// Creates a btree unique index; the index name comes from ConstraintName or
	// is auto-generated. M0097-0023.
	AlterTableAddUnique
	// AlterTableSetStatistics — `ALTER INDEX name ALTER COLUMN N SET STATISTICS value`.
	// Raises appropriate errors based on the column position and kind (key/expression/include).
	// ColumnName holds the column number as a string; CheckExpr holds the statistics value. M0097-0023.
	AlterTableSetStatistics
	// AlterTableSetStorage — `ALTER COLUMN name SET STORAGE type`.
	// Records the storage type (plain/main/external/extended) on the catalog column.
	// StorageType holds the storage name; ColumnName holds the column. M0097-0023.
	AlterTableSetStorage
	// AlterTableSetCompression — `ALTER COLUMN name SET COMPRESSION method`.
	// Records the per-column TOAST compression method (pglz/lz4) on the catalog
	// column purely for pg_dump round-trip fidelity (goopg does not TOAST).
	// CompressionType holds the method; ColumnName holds the column. DU-002 slice 183.
	AlterTableSetCompression
	// AlterTableSetDefault — `ALTER COLUMN name SET DEFAULT expr`.
	// Records the parsed DEFAULT expression on the catalog column
	// (Column.DefaultExpr) so it surfaces in pg_attrdef and round-trips
	// through pg_dump — inline on a printed local column, or as a separate
	// `ALTER TABLE ONLY ... ALTER COLUMN ... SET DEFAULT` when the column is a
	// suppressed inherited column. DefaultExpr holds the expression;
	// ColumnName holds the column. DU-002 slice 269.
	AlterTableSetDefault
	// AlterTableDropDefault — `ALTER COLUMN name DROP DEFAULT`.
	// Clears the catalog column's DEFAULT expression. ColumnName holds the
	// column. DU-002 slice 269.
	AlterTableDropDefault
	// AlterTableSetNotNull — `ALTER COLUMN name SET NOT NULL`.
	// Marks the catalog column NOT NULL (Column.NotNull) and records a named
	// NOT NULL constraint (pg_constraint contype='n', conislocal='t') so it
	// surfaces in pg_attribute.attnotnull and round-trips through pg_dump —
	// inline on a printed local column, or as a standalone `NOT NULL <col>`
	// constraint item in the child CREATE TABLE body when the column is a
	// suppressed inherited column (pg_dump.c:17213). ColumnName holds the
	// column. DU-002 slice 270.
	AlterTableSetNotNull
	// AlterTableDropNotNull — `ALTER COLUMN name DROP NOT NULL`.
	// Clears the catalog column's NOT NULL and drops its contype='n'
	// constraint. ColumnName holds the column. DU-002 slice 270.
	AlterTableDropNotNull
	// AlterTableAddNotNull — `ADD [CONSTRAINT name] NOT NULL col [NO INHERIT]`.
	// The named (PG18) counterpart of AlterTableSetNotNull: marks the column
	// NOT NULL and records a contype='n' constraint carrying the EXPLICIT name
	// from ConstraintName (auto-named `<table>_<col>_not_null` when omitted).
	// When the name differs from that default, pg_dump prints the
	// `CONSTRAINT <name> NOT NULL <col>` form (pg_dump.c:17228). ColumnName
	// holds the column; ConstraintName holds the optional name; NoInherit is
	// set for the `NO INHERIT` trailer. DU-002 slice 271.
	AlterTableAddNotNull
	// AlterIndexAttachPartition — `ALTER INDEX parent ATTACH PARTITION child`.
	// Registers child as a partition of parent in the index partition tree.
	// ConstraintName holds the parent index name; ChildIndex holds the child. M0097-0023.
	AlterIndexAttachPartition
	// AlterIndexSetReloptions — `ALTER INDEX name SET (param = value, …)`.
	// Merges index-level storage parameters into the index's reloptions (e.g. GIN
	// fastupdate, fillfactor). With holds the parsed name→value pairs. Only options
	// goopg acts on take effect (GIN fastupdate drives predicate-gin SSI
	// granularity, design 0118-0140); others are accepted and ignored. Resolved
	// against catalog.Index (not catalog.Table) in the ALTER INDEX executor branch.
	AlterIndexSetReloptions
	// AlterTableSetReloptions — `ALTER TABLE name SET (param = value, …)`.
	// Merges table-level storage parameters into the relation's reloptions
	// (e.g. parallel_workers, fillfactor, autovacuum_enabled, toast_tuple_target).
	// With holds the parsed name→value pairs. Only options goopg models as
	// pg_class.reloptions take effect; others are accepted and ignored, matching
	// the CREATE TABLE WITH path. M0118-0001.
	AlterTableSetReloptions
	// AlterTableResetReloptions — `ALTER TABLE name RESET (param, …)`.
	// Clears the named table-level storage parameters back to their defaults.
	// With holds the option names as keys (values empty). M0118-0001.
	AlterTableResetReloptions
	// AlterTableValidateConstraint — `VALIDATE CONSTRAINT name`.
	// Validates a constraint previously added with NOT VALID, flipping
	// pg_constraint.convalidated from 'f' to 't'. Takes only a
	// ShareUpdateExclusiveLock (AlterTableGetLockLevel → AT_ValidateConstraint),
	// so it does not conflict with concurrent reads or writes. ConstraintName
	// holds the constraint name. M0118-0008 (alter-table-1 isolation spec).
	AlterTableValidateConstraint
	// AlterTableReplicaIdentity — `REPLICA IDENTITY { DEFAULT | FULL | NOTHING |
	// USING INDEX name }`. Records the table's replica-identity mode on
	// catalog.Table.ReplicaIdentity so pg_class.relreplident round-trips through
	// pg_dump (which emits `ALTER TABLE ONLY ... REPLICA IDENTITY {FULL|NOTHING}`
	// when relreplident != 'd', pg_dump.c dumpTableSchema). goopg has no logical
	// replication — this is dump-fidelity only, like SET STORAGE/COMPRESSION.
	// ReplicaIdentityMode holds the single-char code ('d'/'f'/'n'/'i');
	// ReplicaIdentityIndex holds the index name for the USING INDEX form.
	// DU-002 slice 305.
	AlterTableReplicaIdentity
	// AlterTableClusterOn — `CLUSTER ON index_name`. Marks the named index as
	// the table's clustering index (pg_index.indisclustered), clearing the flag
	// on every other index (mark_index_clustered, cluster.c). This is the exact
	// form pg_dump EMITS for a clustered table (`ALTER TABLE <t> CLUSTER ON
	// <idx>`, pg_dump.c dumpIndex/dumpConstraint), so goopg must accept it to
	// restore its own dumps. The plain `CLUSTER <t> USING <idx>` statement form
	// (ClusterStmt) records the same selection. ClusterIndexName holds the index
	// name. DU-002 slice 321.
	AlterTableClusterOn
	// AlterTableSetWithoutCluster — `SET WITHOUT CLUSTER`. Clears the table's
	// clustering selection: every index's pg_index.indisclustered is reset to
	// false (tablecmds.c ATExecSetWithoutCluster). DU-002 slice 321.
	AlterTableSetWithoutCluster
	// AlterTableEnableRowSecurity — `ENABLE ROW LEVEL SECURITY`. Sets
	// pg_class.relrowsecurity true (tablecmds.c ATExecEnableRowSecurity). pg_dump
	// emits `ALTER TABLE <t> ENABLE ROW LEVEL SECURITY;` for any table whose
	// relrowsecurity is set (pg_dump.c getPolicies represents an RLS-enabled table
	// by a PolicyInfo with a null polname). DU-002 slice 322.
	AlterTableEnableRowSecurity
	// AlterTableDisableRowSecurity — `DISABLE ROW LEVEL SECURITY`. Resets
	// pg_class.relrowsecurity to false. The inverse of ENABLE. DU-002 slice 322.
	AlterTableDisableRowSecurity
	// AlterTableForceRowSecurity — `FORCE ROW LEVEL SECURITY`. Sets
	// pg_class.relforcerowsecurity true, making RLS policies apply to the table
	// owner too. pg_dump emits `ALTER TABLE ONLY <t> FORCE ROW LEVEL SECURITY;`
	// whenever relforcerowsecurity is set (pg_dump.c dumpTableSchema). DU-002 slice 322.
	AlterTableForceRowSecurity
	// AlterTableNoForceRowSecurity — `NO FORCE ROW LEVEL SECURITY`. Resets
	// pg_class.relforcerowsecurity to false. The inverse of FORCE. DU-002 slice 322.
	AlterTableNoForceRowSecurity
	// AlterTableEnableDisableRule — `{ENABLE | DISABLE} [REPLICA | ALWAYS] RULE
	// name`. Sets pg_rewrite.ev_enabled for the named rule (ATExecEnableDisableRule,
	// tablecmds.c): ENABLE→'O' (origin), DISABLE→'D', ENABLE REPLICA→'R', ENABLE
	// ALWAYS→'A'. goopg implements no query rewrite, so this only records the flag
	// for schema fidelity: pg_dump's dumpRule re-emits `ALTER TABLE <t>
	// {ENABLE ALWAYS|ENABLE REPLICA|DISABLE} RULE <name>;` for any rule whose
	// ev_enabled is not 'O' (pg_dump.c). RuleName names the target rule and
	// RuleEnabledState carries the ev_enabled char. DU-002 slice 325.
	AlterTableEnableDisableRule
	// AlterTableAlterColumnOptions — `ALTER FOREIGN TABLE ... ALTER COLUMN
	// col OPTIONS ( [ADD|SET|DROP] name ['value'], … )`. Mirrors PG's
	// AT_AlterColumnGenericOptions (tablecmds.c ATExecAlterColumnGenericOptions),
	// which merges the verb-tagged option list onto pg_attribute.attfdwoptions
	// via transformGenericOptions (foreigncmds.c). FDWOptionChanges carries the
	// parsed verb list; ColumnName names the target column. Only meaningful on
	// a foreign table's columns — the executor rejects a plain table.
	// DU-002 slice 419.
	AlterTableAlterColumnOptions
	// AlterTableSetForeignOptions — `ALTER FOREIGN TABLE ... OPTIONS
	// ( [ADD|SET|DROP] name ['value'], … )` — the table-level counterpart of
	// AlterTableAlterColumnOptions (no ALTER COLUMN prefix). Mirrors PG's
	// AT_GenericOptions (tablecmds.c ATExecGenericOptions), which merges the
	// verb-tagged option list onto pg_foreign_table.ftoptions via
	// transformGenericOptions (foreigncmds.c). FDWOptionChanges carries the
	// parsed verb list. Only meaningful on a foreign table — the executor
	// rejects a plain table. DU-002 slice 420.
	AlterTableSetForeignOptions
	// AlterTableAlterConstraint — `ALTER CONSTRAINT name
	// ConstraintAttributeSpec` (`[NOT] DEFERRABLE [INITIALLY DEFERRED |
	// INITIALLY IMMEDIATE]` and/or `[NOT] ENFORCED`, in either order).
	// Mirrors PG's AT_AlterConstraint (tablecmds.c ATExecAlterConstraint,
	// PG18 added the ENFORCED half): flips an EXISTING constraint's
	// condeferrable/condeferred and/or conenforced, rather than declaring a
	// new one. Real PG restricts this to FOREIGN KEY constraints
	// (tablecmds.c ~12249/12254, ERRCODE_WRONG_OBJECT_TYPE 42809 for any
	// other constraint kind) — the executor enforces the same restriction.
	// ConstraintName holds the target constraint; AlterConstraint* fields
	// carry the parsed attributes. DU-002 slice 433.
	AlterTableAlterConstraint
	// AlterTableSetTablespace — `ALTER TABLE name SET TABLESPACE tablespace_name`
	// (also reused for `ALTER INDEX name SET TABLESPACE tablespace_name`, real
	// PG's alter_table_cmd grammar shares the AT_SetTableSpace subtype across
	// both relkinds — gram.y's `SET TABLESPACE name`). TablespaceName carries
	// the target tablespace. goopg records the catalog metadata only — no
	// physical relocation of the relation's files, matching the CREATE TABLE/
	// INDEX ... TABLESPACE precedent (M0122-0007).
	AlterTableSetTablespace
	// AlterTableSetAccessMethod — `ALTER TABLE name SET ACCESS METHOD name`.
	// Changes the table's access method (pg_class.relam). goopg only supports
	// `heap`; any other access method is rejected (ERRCODE_FEATURE_NOT_SUPPORTED).
	// AccessMethodName holds the target AM name. DU-002: pg_dump emits this for
	// partitioned tables whose relam differs from the default.
	AlterTableSetAccessMethod
	// AlterTableRenameConstraint — `ALTER TABLE name RENAME CONSTRAINT old TO new`.
	// Renames an existing table constraint in place, keeping its OID. For
	// UNIQUE/PK/EXCLUDE the constraint name IS the backing index name, so the
	// rename re-keys the index too (rename_constraint_internal →
	// RenameRelationInternal, tablecmds.c:4129-4134). OldConstraintName holds the
	// old name; NewName the new one. M0134-0002 C2.
	AlterTableRenameConstraint
	// AlterTableAddOf — `ALTER TABLE t OF type_name` (PG AT_AddOf). Re-tags an
	// existing table as a typed table of the named composite type after
	// validating the column layout order-strictly. OfType holds the composite
	// type name. Mirrors CREATE TABLE ... OF (gram.y's `OF any_name`);
	// M0134-0002 C2 slice 11.
	AlterTableAddOf
	// AlterTableDropOf — `ALTER TABLE t NOT OF` (PG AT_DropOf). Detaches a
	// typed table from its originating composite type by clearing
	// pg_class.reloftype. PG grammar gram.y's `NOT OF`; M0134-0002 C2 slice 11.
	AlterTableDropOf
	// AlterTableAddIdentity — `ALTER COLUMN name ADD GENERATED ... AS IDENTITY`.
	// Column has the kind and the options.
	AlterTableAddIdentity
	// AlterTableSetIdentity — `ALTER COLUMN name {SET GENERATED ... | SET
	// sequence_option | RESTART}...`. Identity has the options.
	AlterTableSetIdentity
	AlterTableDropIdentity
	// AlterTableSetExpression has the expression in Column.GeneratedExpr.
	AlterTableSetExpression
	AlterTableDropExpression
)

// FDWOptionVerb tags one entry of an `ALTER FOREIGN TABLE ... OPTIONS (...)`
// list with the action PostgreSQL's DefElemAction assigns it (gram.y's
// alter_generic_option_elem): a bare `name 'value'` defaults to Add.
type FDWOptionVerb byte

const (
	FDWOptionAdd  FDWOptionVerb = 'a'
	FDWOptionSet  FDWOptionVerb = 's'
	FDWOptionDrop FDWOptionVerb = 'd'
)

// FDWOptionChange is one element of an OPTIONS (...) clause of foreign data
// DDL. The verb is Add when none was written. FDWOptionDrop has no value; every
// other verb has one, which may be empty.
type FDWOptionChange struct {
	Verb  FDWOptionVerb
	Name  string
	Value string
}

// AlterTableAction is one clause inside ALTER TABLE. v0 covers the
// ADD [CONSTRAINT name] PRIMARY KEY (cols) shape pgbench emits, the
// simpler ADD [COLUMN] coldef form, and the ADD CONSTRAINT name
// FOREIGN KEY (cols) REFERENCES table (cols) shape HammerDB TPC-H
// uses for its post-load FK pass.
// IdentityChange is what AlterTableSetIdentity changes.
type IdentityChange struct {
	Generated string // "", "always" or "default"
	Conflict  bool   // SET GENERATED was given twice
	Sequence  *AlterSequenceStmt
}

type AlterTableAction struct {
	pos            int
	Kind           AlterTableActionKind
	Behavior       DropBehavior // DROP COLUMN
	ConstraintName string    // optional, ADD CONSTRAINT name PRIMARY KEY …
	Columns        []string  // populated for AddPrimaryKey + AddForeignKey (local cols)
	IncludeColumns []string  // non-key covering columns from INCLUDE (…) for PK/UNIQUE
	Column         ColumnDef // populated for AddColumn
	Identity       *IdentityChange `dump:"omitempty"`

	// Foreign-key extras (only populated for AddForeignKey).
	RefTable   ObjectName
	RefColumns []string
	Deferrable        bool     // true if `DEFERRABLE`; false (default) if NOT DEFERRABLE or omitted
	InitiallyDeferred bool     // true if `INITIALLY DEFERRED` (implies Deferrable); DU-002
	NullsNotDistinct  bool     // true if `NULLS NOT DISTINCT` for UNIQUE constraint; DU-002
	// WithoutOverlaps: a PRIMARY KEY / UNIQUE whose last column is WITHOUT
	// OVERLAPS (M0110-0001j).
	WithoutOverlaps bool `dump:"omitempty"`
	OnDelete          FKAction // referential action for ON DELETE (default NO ACTION)
	OnUpdate   FKAction // referential action for ON UPDATE (default NO ACTION)
	// OnDeleteSetCols restricts an `ON DELETE SET NULL|DEFAULT` action to a
	// subset of Columns (PG15 confdelsetcols); empty = all columns. DU-002 slice 311.
	OnDeleteSetCols []string
	NotValid        bool // true if `NOT VALID` (skip validation of existing rows)
	MatchFull       bool // true if `MATCH FULL`; MATCH SIMPLE (default) leaves it false. DU-002 slice 309.
	// FKNotEnforced is true for `ADD CONSTRAINT ... FOREIGN KEY (...)
	// REFERENCES ... NOT ENFORCED` (PG18 conenforced='f'); mirrors
	// CheckNotEnforced for the FK constraint form — pg_get_constraintdef gives
	// it precedence over NOT VALID in the rendered text. DU-002 slice 431.
	FKNotEnforced bool

	// AttachPartitionOf is populated for AlterTableAttachPartition.
	// It holds the child table name and partition bounds. M0096-0007.
	AttachPartitionOf *PartitionOfClause
	// Restrict is set for AlterTableDropConstraint: true means RESTRICT
	// (default — error if dependents exist), false means CASCADE.
	Restrict bool

	// NewName is populated for AlterTableRenameTable and AlterTableRenameColumn.
	// Holds the new relation or column name. M0097-regress.
	NewName string
	// OldColumnName is populated for AlterTableRenameColumn and holds the
	// existing column name to be renamed. M0097-regress.
	OldColumnName string
	// OldConstraintName is populated for AlterTableRenameConstraint and holds
	// the existing constraint name to be renamed (ConstraintName is reserved for
	// "ADD CONSTRAINT name"). M0134-0002 C2.
	OldConstraintName string

	// InheritParent is populated for AlterTableInherit and AlterTableNoInherit.
	// Holds the parent table name. M0097-0048.
	InheritParent ObjectName
	// OfType is populated for AlterTableAddOf (`ALTER TABLE t OF type_name`)
	// and holds the composite type name. Value type, mirrors InheritParent;
	// empty for AlterTableDropOf. M0134-0002 C2 slice 11.
	OfType ObjectName

	// CheckExpr is the raw SQL expression for AlterTableAddCheck.
	CheckExpr string
	// CheckNotEnforced is true for `ADD CONSTRAINT ... CHECK (...) NOT ENFORCED`
	// (PG18 conenforced='f'); pg_get_constraintdef re-emits the trailing
	// ` NOT ENFORCED` and takes precedence over NOT VALID in the rendered
	// text. DU-002 slice 430.
	CheckNotEnforced bool

	// NewType is the target column type for AlterTableAlterColumnType.
	// M0097-0022.
	NewType ColumnType
	// ColumnName is the column being modified for AlterTableAlterColumnType.
	// M0097-0022.
	ColumnName string
	// StorageType is the storage strategy for AlterTableSetStorage.
	// Values: "plain", "main", "external", "extended". M0097-0023.
	StorageType string
	// CompressionType is the TOAST compression method for AlterTableSetCompression.
	// Values: "pglz", "lz4". DU-002 slice 183.
	CompressionType string
	// ReplicaIdentityMode is the single-char relreplident code for
	// AlterTableReplicaIdentity: 'd' (DEFAULT), 'f' (FULL), 'n' (NOTHING),
	// 'i' (USING INDEX). ReplicaIdentityIndex names the index for the 'i' form.
	// DU-002 slice 305.
	ReplicaIdentityMode  string
	ReplicaIdentityIndex string
	// ClusterIndexName is the index named in `CLUSTER ON index_name` for
	// AlterTableClusterOn. DU-002 slice 321.
	ClusterIndexName string
	// TablespaceName is the target tablespace for AlterTableSetTablespace
	// (`SET TABLESPACE name`, table or index). M0122-0007.
	TablespaceName string
	// AccessMethodName is the target access method for AlterTableSetAccessMethod
	// (`SET ACCESS METHOD name`). DU-002: pg_dump emits this for partitioned
	// tables whose relam differs from the default.
	AccessMethodName string
	// DefaultExpr is the parsed DEFAULT expression for AlterTableSetDefault
	// (`ALTER COLUMN name SET DEFAULT expr`). Nil for AlterTableDropDefault.
	// DU-002 slice 269.
	DefaultExpr Expr
	// UsingExpr is the parsed USING expression for AlterTableAlterColumnType
	// (`ALTER COLUMN name TYPE t USING expr`); nil when no USING clause is
	// present. The executor evaluates it per-row against the OLD row and
	// coerces the result to the target type. M0134-0002 C2 slice 5.
	UsingExpr Expr
	// SetOptions holds the per-column attribute options captured from
	// `ALTER COLUMN name SET (opt=value, …)` for AlterTableAlterColumnSet, each
	// entry normalized to PG's stored `name=value` form (e.g. "n_distinct=0.5").
	// Recorded on catalog.Column.Options so pg_dump re-emits the clause via
	// pg_attribute.attoptions. DU-002 slice 185. Also holds the bare option
	// names to clear for AlterTableAlterColumnReset (`ALTER COLUMN name RESET
	// (opt, …)`).
	SetOptions []string
	// With holds the table-level storage parameters for AlterTableSetReloptions
	// (name→value) and the option names for AlterTableResetReloptions (names as
	// keys, empty values). Parsed by parseWithOptions. M0118-0001.
	With map[string]string
	// NoInherit is set for AlterTableAddNotNull when the constraint carries a
	// `NO INHERIT` trailer (contype='n', connoinherit='t'). DU-002 slice 271.
	NoInherit bool
	// IfExists is set for `ADD COLUMN IF NOT EXISTS ...` (gram.y opt_if_not_exists,
	// postgres/src/backend/parser/gram.y:6661). When the column already exists,
	// PG emits NOTICE `column "c" of relation "r" already exists, skipping` and
	// skips instead of raising 42701 (check_for_column_name_collision,
	// postgres/src/backend/commands/tablecmds.c:7677-7684). M0134-0002 C2.
	IfExists bool
	// ChildIndex is the index that AlterIndexAttachPartition attaches.
	ChildIndex ObjectName
	// DetachPartitionChild is populated for AlterTableDetachPartition and
	// holds the child table name. M0097-0028.
	DetachPartitionChild ObjectName
	// DetachConcurrently records the `CONCURRENTLY` trailer on
	// `DETACH PARTITION child CONCURRENTLY` (PG14+). The trailer follows the
	// child name; it is recorded here so the (deferred) two-phase concurrent
	// detach semantics can branch on it. The executor currently performs a
	// synchronous detach regardless. M0118-0008.
	DetachConcurrently bool
	DetachFinalize     bool // DETACH PARTITION child FINALIZE

	// RuleName is the target rule name for AlterTableEnableDisableRule
	// (`{ENABLE|DISABLE} [REPLICA|ALWAYS] RULE name`). DU-002 slice 325.
	RuleName string
	// RuleEnabledState is the pg_rewrite.ev_enabled char set by
	// AlterTableEnableDisableRule: 'O' (ENABLE / origin), 'D' (DISABLE),
	// 'R' (ENABLE REPLICA), 'A' (ENABLE ALWAYS). DU-002 slice 325.
	RuleEnabledState byte
	// FDWOptionChanges holds the verb-tagged OPTIONS (...) list for
	// AlterTableAlterColumnOptions (`ALTER FOREIGN TABLE ... ALTER COLUMN
	// col OPTIONS (...)`, ColumnName names the target column) and for
	// AlterTableSetForeignOptions (`ALTER FOREIGN TABLE ... OPTIONS (...)`,
	// table-level, ColumnName unused). DU-002 slice 419/420.
	FDWOptionChanges []FDWOptionChange

	// ExclusionOp is the per-column operator for AlterTableAddExclude
	// (e.g. "=", "&&", "~=~"). DU-002.
	ExclusionOp string
	// ExclusionMethod is the index access method for AlterTableAddExclude
	// (e.g. "btree", "gist", "spgist"). DU-002.
	ExclusionMethod string
	// ExclusionWhere is the optional WHERE predicate for a partial EXCLUDE
	// constraint. nil when absent. DU-002.
	ExclusionWhere Expr

	// AlterConstraint* fields are populated for AlterTableAlterConstraint
	// (`ALTER CONSTRAINT name ...`); ConstraintName holds the target
	// constraint. Each Has* flag records whether that attribute class was
	// actually named in the trailer (mirroring ATAlterConstraint's own
	// alterDeferrability/alterEnforceability bits) so the executor only
	// touches the attribute(s) the statement mentioned, leaving the rest of
	// the constraint's state untouched — `ALTER CONSTRAINT c NOT ENFORCED`
	// alone must not also reset deferrability. DU-002 slice 433.
	AlterConstraintDeferrable        bool
	AlterConstraintInitiallyDeferred bool
	AlterConstraintHasDeferrability  bool
	AlterConstraintEnforced          bool
	AlterConstraintHasEnforceability bool
	// AlterConstraintNoInherit/AlterConstraintHasInheritability carry the
	// `INHERIT` / `NO INHERIT` trailer of ALTER CONSTRAINT (PG18
	// CONSTRAINT_NOTNULL-only toggle, tablecmds.c
	// ATExecAlterConstrInheritability): AlterConstraintHasInheritability
	// records whether the statement named this attribute class at all
	// (bare INHERIT is its own grammar production, gram.y:2686-2699; NO
	// INHERIT is part of ConstraintAttributeSpec, gram.y:6249) —
	// AlterConstraintNoInherit is true for NO INHERIT, false for INHERIT.
	// M0134-0005 S05.
	AlterConstraintNoInherit         bool
	AlterConstraintHasInheritability bool

	// UsingIndexName is populated for `ADD [CONSTRAINT name] PRIMARY KEY|UNIQUE
	// USING INDEX idxname` (AlterTableAddPrimaryKey/AlterTableAddUnique with
	// Columns left empty): the existing unique index to adopt as the
	// constraint's backing index. tablecmds.c:ATExecAddIndexConstraint.
	// M0134-0005x.
	UsingIndexName string
	// IndexTablespace is gram.y OptConsTableSpace, `USING INDEX TABLESPACE
	// name` after an ADD PRIMARY KEY / UNIQUE column list: the tablespace of
	// the constraint's index ("" = the database default). M0095-0004i7.
	IndexTablespace string
}

func (a AlterTableAction) Pos() int { return a.pos }

// AlterTableStmt — `ALTER TABLE [IF EXISTS] name action [, action …]`.
// pgbench emits:
//
//	alter table pgbench_branches add primary key (bid)
//
// so v0 supports comma-separated ADD actions; DROP/ALTER COLUMN and
// other variants are deferred.
type AlterTableStmt struct {
	pos      int
	IfExists bool
	Name     ObjectName
	Actions  []AlterTableAction
	// Only is true for `ALTER TABLE [IF EXISTS] ONLY name` (inheritance
	// exclusion, gram.y opt_only). PG threads it as recurse=false into the
	// ATExec* routines, which refuse ONLY on a parent that has children
	// ("column/constraint must be added/renamed in child tables too").
	// M0134-0002 C9.
	Only bool
	// Foreign is set by ALTER FOREIGN TABLE (objtype OBJECT_FOREIGN_TABLE), which
	// accepts foreign tables only.
	Foreign bool `dump:"omitempty"`
	// SetSchema holds the target schema name for ALTER TABLE/VIEW/MATERIALIZED VIEW
	// ... SET SCHEMA <newschema>. Empty means no SET SCHEMA action. M0097-0025.
	SetSchema string
	// SetLogged is "logged" or "unlogged" when ALTER TABLE SET LOGGED/UNLOGGED is parsed.
	SetLogged string
	// EnableDisableTrigger is true for ALTER TABLE ... ENABLE/DISABLE TRIGGER.
	// The trigger enable/disable itself is a semantic no-op in v0, but the
	// statement takes a transaction-scoped ShareRowExclusiveLock in PostgreSQL,
	// which the executor must acquire (alter-table-3 isolation spec, M0118-0008).
	EnableDisableTrigger bool
	// TriggerFireMode is the new pg_trigger.tgenabled code: "O" for ENABLE,
	// "A" for ENABLE ALWAYS, "R" for ENABLE REPLICA, "D" for DISABLE.
	// TriggerTargetKind is "name" (TriggerName names one trigger), "all"
	// (every trigger, internal ones included) or "user" (every non-internal
	// trigger). M0146-0082.
	TriggerFireMode   string
	TriggerTargetKind string
	TriggerName       string
	// OwnerTo holds the target role name for ALTER TABLE ... OWNER TO role. Empty
	// means no OWNER TO action. The executor records it as the table's owning
	// role so the VACUUM/ANALYZE/CLUSTER maintenance-privilege check can tell
	// whether a SET ROLE session owns the relation. M0118-0008 (vacuum-conflict /
	// cluster-conflict).
	OwnerTo string
	// TagOverride overrides the default "ALTER TABLE" CommandComplete tag
	// (dispatch.go's ddlTag) when this AlterTableStmt was built by a
	// different relkind's grammar reusing the same generic executor path
	// (e.g. ALTER SEQUENCE ... RENAME TO/OWNER TO/SET SCHEMA — a sequence is
	// just a relation, so real PostgreSQL's RenameRelation/AlterTableOwner/
	// AlterTableNamespace back it identically, but CreateCommandTag still
	// tags by the statement's declared object type). Empty means "ALTER
	// TABLE". DU-002 slice 439.
	TagOverride string
}

func (s *AlterTableStmt) Pos() int  { return s.pos }
func (s *AlterTableStmt) stmtNode() {}

// CopyDirection records whether a COPY moves data into the table
// (FROM) or out of it (TO).
type CopyDirection int

const (
	CopyFrom CopyDirection = iota
	CopyTo
)

// CopyEndpoint discriminates the file/program/standard-stream sink or
// source for a COPY. v0 implements stdin/stdout end-to-end and parses
// the others so the analyzer can reject them with a stable SQLSTATE.
type CopyEndpoint int

const (
	CopyEndpointStdin CopyEndpoint = iota
	CopyEndpointStdout
	CopyEndpointFile    // 'path/to/file'
	CopyEndpointProgram // PROGRAM 'cmd'
)

// CopyOption is one entry in the WITH (...) option list. Name is
// lower-cased; Value carries the textual value (string literal stripped
// of surrounding quotes, numeric/identifier values verbatim). Bool
// records HEADER's optional explicit value; when the option appears
// without arguments (e.g. `HEADER`, `FREEZE`), Bool is true and Value
// is empty. Star/Cols carry FORCE_QUOTE/FORCE_NOT_NULL/FORCE_NULL
// payloads.
type CopyOption struct {
	pos   int
	Name  string
	Value string
	Bool  bool
	Star  bool
	Cols  []string
}

func (o CopyOption) Pos() int { return o.pos }

// CopyStmt — `COPY (table [(cols)] | (query)) {FROM|TO}
//
//	{ 'file' | PROGRAM 'cmd' | STDIN | STDOUT } [WITH] [(option, …)]`.
//
// Exactly one of Table/Query is set; Columns is empty for query-form
// COPY TO. Filename is populated when Endpoint == CopyEndpointFile or
// CopyEndpointProgram. Options carries the WITH list verbatim — the
// analyzer interprets known names and rejects the rest.
type CopyStmt struct {
	pos       int
	Direction CopyDirection
	Table     ObjectName  // empty when Query is set
	Columns   []string    // empty when no column list
	Query     *SelectStmt // populated for COPY (SELECT …) TO …
	QueryDML  Stmt        // populated for COPY (INSERT/UPDATE/DELETE … RETURNING) TO …
	// SelectInto is set when the inner query is the deprecated
	// `SELECT … INTO …` form. PostgreSQL's grammar accepts it inside
	// COPY (...) but DoCopy rejects it; planCopy emits the matching
	// "COPY (SELECT INTO) is not supported" (0A000). M0097-0024.
	SelectInto bool
	Endpoint   CopyEndpoint
	Filename   string // filename or program command, when applicable
	Options    []CopyOption
	Where      Expr // of COPY FROM
}

func (s *CopyStmt) Pos() int  { return s.pos }
func (s *CopyStmt) stmtNode() {}

// FuncArgMode classifies a routine parameter direction. Stage A only
// recognises IN (the default); OUT / INOUT / VARIADIC arrive in Stage
// B. Surface them at the parser level only when ready so unsupported
// modes return clean syntax errors instead of being silently lost.
type FuncArgMode int

const (
	// FuncArgIn is the default — input parameter. The Stage A
	// surface accepts the explicit `IN` keyword too (no behavioural
	// difference) so handwritten functions migrated from upstream
	// don't trip on it.
	FuncArgIn FuncArgMode = iota
	// FuncArgOut is an output parameter — set by the procedure body,
	// returned to the caller. Stage B (procedure follow-up).
	FuncArgOut
	// FuncArgInout is a bidirectional parameter — caller passes a
	// value that the procedure can modify and return. Stage B.
	FuncArgInout
	// FuncArgVariadic marks the last parameter as variadic. Stage B.
	FuncArgVariadic
)

// FunctionArg is one entry in a function's argument list. Name is
// optional (PostgreSQL allows positional-only args); Type is the
// declared SQL type; Default carries the parsed default expression
// when one was given (`arg INT DEFAULT 0`).
//
// Stage A pins `Mode` to `FuncArgIn` for every accepted argument —
// OUT / INOUT / VARIADIC remain Stage B. The field exists on the
// struct now so step 2's analyzer/runtime work doesn't have to
// retrofit the AST shape.
type FunctionArg struct {
	pos          int
	Name         string // empty for positional-only args
	Mode         FuncArgMode
	ModeExplicit bool // true when a mode keyword (IN/OUT/INOUT/VARIADIC) was explicitly specified
	Type         ColumnType
	Default      Expr // nil when no DEFAULT was given
}

func (a FunctionArg) Pos() int { return a.pos }

// CreateFunctionStmt — `CREATE [OR REPLACE] FUNCTION name([args])
// RETURNS rettype [LANGUAGE lang] AS $$body$$`. Stage A scope
// (M0015): function-first delivery — parser surface only, body
// stored as the raw source string captured between the dollar-quote
// delimiters. Analyzer / planner / executor wiring lands in
// subsequent loops; the analyzer rejects this statement now with a
// clean SQLSTATE 0A000.
//
// Language defaults to "sql" upstream; goopg requires it explicit
// for now so future PL/* additions are unambiguous. Stage A accepts
// `plpgsql` (case-insensitive) and `sql`; the analyzer is the gate
// that decides which languages run.
//
// See docs/design/0015-0001-create-function-parser-and-ast.md.
type CreateFunctionStmt struct {
	pos             int
	OrReplace       bool
	Name            ObjectName
	Args            []FunctionArg
	ReturnType      ColumnType
	ReturnsSet      bool   // RETURNS SETOF ... M0097-0020
	ReturnsTable    bool   // RETURNS TABLE (...) — table columns stored as trailing OUT args
	Language        string // lower-cased, e.g. "plpgsql"
	Body            string // raw source between the dollar-quote delimiters
	LinkSymbol      string // the second string of AS 'obj_file', 'link_symbol'
	Strict          bool   // STRICT / RETURNS NULL ON NULL INPUT M0097-0035
	Volatile        string // "v"=volatile (default), "s"=stable, "i"=immutable
	SecurityDefiner bool   // SECURITY DEFINER
	Leakproof       bool   // LEAKPROOF
	BeginAtomic     bool   // PG14 BEGIN ATOMIC ... END body (no AS keyword)
	IsReturnForm    bool   // PG14 RETURN expr body (no AS keyword, body stored as "SELECT expr")
	Window          bool   // WINDOW attribute — marks function as a window function
	Parallel        string // proparallel: "u"=unsafe (default), "s"=safe, "r"=restricted
	Cost            string // procost: planner per-row cost override (COST n); "" = language default
	Rows            string // prorows: SRF result-row estimate override (ROWS n); "" = default
	Support         *ObjectName // prosupport: SUPPORT function name; nil = none
	// ConfigOps records CREATE FUNCTION's `SET name {TO|=} value` / `RESET
	// name` / `RESET ALL` clauses (real PG's FunctionSetResetClause, part of
	// common_func_opt_item — shared with ALTER FUNCTION's identical clause
	// below) in statement order, for pg_proc.proconfig (DU-002 follow-up).
	ConfigOps []FunctionConfigOp
}

// FunctionConfigOp is one `SET name {TO|=} value[, ...]` / `RESET name` /
// `RESET ALL` clause of a CREATE/ALTER FUNCTION/PROCEDURE/ROUTINE statement,
// applied in the order recorded (mirrors pg_proc.proconfig's "name=value"
// array-element shape, same storage convention as InMemory's
// role/database-level SetRoleConfig/SetDatabaseConfig). `SET name FROM
// CURRENT` and `SET name TO DEFAULT` never produce an op (see the parser's
// doc comment) — goopg has no per-session GUC snapshot to capture at
// CREATE/ALTER time, so both collapse to "leave unset", not a distinguishable
// value.
type FunctionConfigOp struct {
	Reset    bool   // RESET name
	ResetAll bool   // RESET ALL
	Name     string // GUC name (empty when ResetAll)
	Value    string // comma-joined flattened value(s), SET only
	// Args is the typed SET value list; the executor flattens it with the
	// variable's flags (ExtractSetVariableArgs) before storing proconfig.
	Args        []misc.SetArg
	FromCurrent bool // SET name FROM CURRENT: the executor puts in the value
}

// AlterFunctionStmt — `ALTER FUNCTION name([argtypes]) attribute ...`
// Updates mutable function/procedure attributes (volatile, security, leakproof, strict).
type AlterFunctionStmt struct {
	pos         int
	Name        ObjectName
	Args        []FunctionArg // nil means no arg list given (applies to all overloads)
	IsProcedure bool
	IsRoutine   bool   // ALTER ROUTINE: applies to both functions and procedures (M0097-0022)
	IsAggregate bool   `dump:"omitempty"` // ALTER AGGREGATE
	RenameTo    string // RENAME TO new_name (M0097-0022)
	NewOwner    string // OWNER TO new_owner; "current_user" sentinel for CURRENT_USER/SESSION_USER/CURRENT_ROLE (M0097-0150)
	NewSchema   string // SET SCHEMA new_schema (M0097-0150)
	// Updated attributes (nil = not changed)
	Volatile        *string // "v", "s", "i"
	SecurityDefiner *bool
	Leakproof       *bool
	Strict          *bool
	// ConfigOps records the generic `SET name {TO|=} value` / `RESET name` /
	// `RESET ALL` clauses (distinct from the dedicated `SET SCHEMA` rule
	// above — real PG grammar treats them as separate productions) in
	// statement order. DU-002 proconfig follow-up to M0097-0150.
	ConfigOps []FunctionConfigOp
}

func (s *AlterFunctionStmt) Pos() int  { return s.pos }
func (s *AlterFunctionStmt) stmtNode() {}

func (s *CreateFunctionStmt) Pos() int  { return s.pos }
func (s *CreateFunctionStmt) stmtNode() {}

// DropFunctionStmt — `DROP FUNCTION [IF EXISTS] name [(arg_decl,
// …)] [CASCADE|RESTRICT]`. Multi-target DROP (comma-separated
// names) is upstream syntax but rare in practice and out of Stage A
// scope; supporting one name keeps the slice small. The optional
// argument list is stored verbatim so a later loop can implement
// overload-resolution drop semantics without re-parsing.
// DropFunctionItem is one function in a multi-name DROP FUNCTION.
type DropFunctionItem struct {
	Name ObjectName
	Args []FunctionArg
}

type DropFunctionStmt struct {
	pos      int
	IfExists bool
	Name     ObjectName
	Args     []FunctionArg // nil when no parenthesised arg list was given
	Behavior DropBehavior
	// Extras for multi-target DROP FUNCTION f1(args), f2(args).
	Extras []DropFunctionItem
}

func (s *DropFunctionStmt) Pos() int  { return s.pos }
func (s *DropFunctionStmt) stmtNode() {}

// CreateProcedureStmt is the AST for `CREATE [OR REPLACE] PROCEDURE ...`.
// Stage B (procedure follow-up) of M0015.
type CreateProcedureStmt struct {
	pos             int
	OrReplace       bool
	Name            ObjectName
	Args            []FunctionArg
	Language        string // lower-cased, e.g. "plpgsql"
	Body            string // raw source between the dollar-quote delimiters
	SecurityDefiner bool   // SECURITY DEFINER
	BeginAtomic     bool   // PG14 BEGIN ATOMIC ... END body (no AS keyword)
	Strict          bool   // STRICT / RETURNS NULL ON NULL INPUT
	Window          bool   // WINDOW attribute (invalid for procedures)
	Volatile        string // "v"=volatile (default), "s"=stable, "i"=immutable
	// ConfigOps are the procedure's SET / RESET clauses, recorded as
	// CreateFunctionStmt's are, for pg_proc.proconfig (M0146-0155).
	ConfigOps []FunctionConfigOp
}

func (s *CreateProcedureStmt) Pos() int  { return s.pos }
func (s *CreateProcedureStmt) stmtNode() {}

// CallStmt is the AST for `CALL procedure_name([arg [, ...]])`.
// Stage B (procedure follow-up) of M0015.
type CallStmt struct {
	pos      int
	NamePos  int
	Name     ObjectName
	Args     []Expr   // expressions for IN arguments
	ArgNames []string // parallel to Args; non-empty when caller used name=>val syntax
	Variadic bool     `dump:"omitempty"` // the last argument is marked VARIADIC
	// OUT/INOUT parameter result handling deferred
}

func (s *CallStmt) Pos() int  { return s.pos }
func (s *CallStmt) stmtNode() {}

// DropProcedureStmt is the AST for `DROP PROCEDURE/ROUTINE [IF EXISTS] name [(arg, ...)]`.
// Stage B (procedure follow-up) of M0015.
type DropProcedureStmt struct {
	pos      int
	IfExists bool
	Name     ObjectName
	Extras   []DropFunctionItem // the others of DROP PROCEDURE a, b
	Args     []FunctionArg // nil when no parenthesised arg list was given
	Behavior DropBehavior
	ObjKind  string // "procedure", "routine" or "aggregate" (default "procedure")
}

func (s *DropProcedureStmt) Pos() int  { return s.pos }
func (s *DropProcedureStmt) stmtNode() {}

// TypeField describes one field in a composite type definition.
// M0097-composite.
type TypeField struct {
	Name            string // lower-case field name
	ColType         string // column type string (e.g. "bigint", "text")
	Collation       string // per-field COLLATE name (e.g. "C"); empty = type default
	CollationSchema string `dump:"omitempty"`
}

// CreateTypeStmt — CREATE TYPE name AS ENUM (val1, val2, …) or
// CREATE TYPE name AS (field type, …). M0097-0017, M0097-composite.
type CreateTypeStmt struct {
	pos             int
	Name            string
	Schema          string
	IsEnum          bool
	EnumValues      []string
	IsComposite     bool
	CompositeFields []TypeField
	// IsRange marks `CREATE TYPE name AS RANGE (subtype = ..., ...)`. `subtype`,
	// `multirange_type_name`, `subtype_opclass`, `subtype_diff` and `collation`
	// are captured and applied; `canonical` is refused. DU-002
	// (M0110-0001, slice 429 follow-up sub-item (a)).
	IsRange bool
	// RangeSubtype is the space-joined subtype type-name tokens as written
	// (e.g. "int4", "timestamp with time zone").
	RangeSubtype string
	// RangeMultirangeSchema and RangeMultirangeName are the explicit
	// `multirange_type_name`. Empty means auto-derive from Name, mirroring
	// PostgreSQL's makeMultirangeTypeName ("range"->"multirange", else append
	// "_multirange").
	RangeMultirangeSchema, RangeMultirangeName string
	// RangeMultirangeQuoted: multirange_type_name was a quoted identifier, a
	// name as written rather than a keyword type of pg_catalog. M0150-0122.
	RangeMultirangeQuoted bool `dump:"omitempty"`
	// RangeOpclassName is the explicit `subtype_opclass` value's bare name
	// (schema qualification dropped).
	// Empty means "resolve the subtype's default btree opclass".
	RangeOpclassName string
	// RangeCollationName is the explicit `collation` value's bare name (schema
	// qualification dropped). Empty means "use the subtype's own default
	// collation" (or InvalidOid for a non-collatable subtype).
	RangeCollationName   string
	RangeCollationSchema string `dump:"omitempty"`
	RangeSubtypeDiff   ObjectName
	RangeCanonical     ObjectName
	RangeUnknownOption string // the first that CREATE TYPE does not have
	// HasOptions marks the "base type" stub form `CREATE TYPE name (opt =
	// val, ...)` — as opposed to the bare shell form `CREATE TYPE name;`
	// with no parenthesized option list. PG's DefineType (typecmds.c
	// ~236-278) treats these two spellings differently for duplicate/
	// missing-shell detection: a bare `CREATE TYPE name;` always errors
	// 42710 "already exists" if any type (shell or fully defined) of that
	// name is present, while `CREATE TYPE name (...)` errors 42710 "does
	// not exist" (with a shell-first hint) if no shell is present yet, or
	// silently fills in an existing shell. M0134-0116.
	HasOptions bool
	Options    []TypeOption
}

// TypeOption is one element of CREATE TYPE name (...), a DefElem.
type TypeOption struct {
	Pos  int
	Name string
	// Kind is what the value was written as: 'n' a name, 's' a string, 'i' an
	// integer, 'f' another number, 0 no value.
	Kind          byte
	Schema, Value string
}

func (s *CreateTypeStmt) Pos() int  { return s.pos }
func (s *CreateTypeStmt) stmtNode() {}

// AlterTypeStmt — ALTER TYPE name ADD VALUE [IF NOT EXISTS] val [BEFORE|AFTER ref]. M0097-0017.
// Also handles RENAME VALUE 'old' TO 'new' (M0097-0022).
type AlterTypeStmt struct {
	pos            int
	Name           string
	Schema         string
	AddsValue      bool   // ADD VALUE; the label can be empty
	AddValue       string
	IfNotExists    bool
	Before         string // reference value for BEFORE positioning
	After          string // reference value for AFTER positioning
	RenamesValue   bool
	RenameOldValue string // RENAME VALUE: existing label
	RenameNewValue string // RENAME VALUE: replacement label
	RenameTo       string // RENAME TO: new type name (M0097-enum-rename)
	// NewOwner holds the target role name for ALTER TYPE ... OWNER TO role
	// (empty when not an OWNER TO statement). "current_user" is the sentinel
	// for CURRENT_USER/SESSION_USER/CURRENT_ROLE, mirroring
	// AlterCollationStmt.NewOwner. M0122-0005 (m0097-0017 follow-up).
	NewOwner string
	// ADD ATTRIBUTE col_name type — appends a field to a composite type.
	// DU-002 slice 253.
	AddAttrName string // new composite-type attribute name (empty when not ADD ATTRIBUTE)
	AddAttrType string // its type string (space-joined, e.g. "numeric ( 10 , 2 )")
	// Optional per-attribute COLLATE on ADD ATTRIBUTE (empty when none). DU-002 slice 258.
	AddAttrCollation string
	// RENAME ATTRIBUTE old TO new — renames a composite type field. DU-002 slice 254.
	RenameAttrOld string // existing attribute name (empty when not RENAME ATTRIBUTE)
	RenameAttrNew string // replacement attribute name
	RenameAttrCascade bool `dump:"omitempty"` // rename the columns of typed tables, too
	// DROP ATTRIBUTE [IF EXISTS] attname — removes a composite type field. DU-002 slice 255.
	DropAttrName     string // attribute to drop (empty when not DROP ATTRIBUTE)
	DropAttrIfExists bool   // DROP ATTRIBUTE IF EXISTS — missing attr → NOTICE, not error
	// ALTER ATTRIBUTE attname [SET DATA] TYPE newtype — re-types a composite
	// type field in place. DU-002 slice 256.
	AlterAttrName string // attribute whose type changes (empty when not ALTER ATTRIBUTE)
	AlterAttrType string // its new type string (space-joined, e.g. "numeric ( 12 , 3 )")
	// Optional per-attribute COLLATE on ALTER ATTRIBUTE … TYPE (empty when none). DU-002 slice 259.
	AlterAttrCollation string
	// AttrCmds is the comma-combined attribute-subcommand list for
	// ALTER TYPE … (ADD|DROP|ALTER ATTRIBUTE …, …). PG only allows these three
	// actions to be combined in one statement (ADD VALUE / RENAME / OWNER are
	// singular). The parser populates one element per subcommand and mirrors
	// AttrCmds[0] into the legacy scalar fields above so the single-subcommand
	// executor branches + parser tests are unchanged; the executor routes the
	// multi-subcommand case (len > 1) through execAlterTypeAttrCmds. DU-002
	// slice 260.
	AttrCmds []AlterTypeAttrCmd
	// SetOptions is `ALTER TYPE name SET ( property = value [, ...] )`
	// (gram.y AlterTypeStmt / operator_def_list): the base-type properties
	// AlterType changes — receive, send, typmod_in, typmod_out, analyze,
	// subscript, storage. nil when not a SET statement.
	SetOptions map[string]string

	NewSchema string `dump:"omitempty"` // SET SCHEMA
}

// AlterTypeAttrCmd is one attribute subcommand of an ALTER TYPE statement.
// DU-002 slice 260 (multi-subcommand ALTER TYPE).
type AlterTypeAttrCmd struct {
	typePos         int
	Kind            string // "add" | "drop" | "alter"
	Name            string // target attribute name (lowercased)
	Type            string // ADD/ALTER: the (space-joined) new type string
	Collation       string // ADD/ALTER: optional COLLATE name (empty when none)
	CollationSchema string `dump:"omitempty"`
	collatePos      int
	IfExists        bool // DROP: IF EXISTS → a missing attribute is a NOTICE, not an error
	Cascade         bool `dump:"omitempty"` // to the typed tables
}

// TypePos is the position of the type.
func (c AlterTypeAttrCmd) TypePos() int { return c.typePos }

// CollationRef is the name after COLLATE as it was written, at the position of COLLATE.
func (c AlterTypeAttrCmd) CollationRef() ObjectName {
	return ObjectName{pos: c.collatePos, Schema: c.CollationSchema, Name: c.Collation}
}

func (s *AlterTypeStmt) Pos() int  { return s.pos }
func (s *AlterTypeStmt) stmtNode() {}

// DropTypeStmt — DROP TYPE [IF EXISTS] name [CASCADE|RESTRICT]. M0097-0017.
type DropTypeStmt struct {
	pos      int
	Names    []ObjectName
	IfExists bool
	Cascade  bool
}

func (s *DropTypeStmt) Pos() int  { return s.pos }
func (s *DropTypeStmt) stmtNode() {}

// CreateDomainStmt — CREATE DOMAIN name [AS] base_type [constraints]. M0097-0017.
type CreateDomainStmt struct {
	pos           int
	Name          string
	Schema        string
	BaseType      string  // base type name
	BaseTypeArgs  []int64 // base-type modifier args: varchar(20)→[20], numeric(10,2)→[10,2]. DU-002 slice 95.
	NotNull      bool
	Default      Expr // DEFAULT expression AST, nil when no DEFAULT clause. DU-002 slice 92.
	// Checks holds every CHECK constraint clause in declaration order. PG records
	// each as a separate pg_constraint row (contype='c') and pg_dump re-emits them
	// `ORDER BY conname`. A domain may carry several CHECKs, so this replaced the
	// former single CheckExpr/CheckName fields. DU-002 slice 385
	// (multi-CHECK; single-CHECK was slices 96/97).
	Checks []DomainCheckClause

	// NotNullName is the explicit `CONSTRAINT name NOT NULL` name ("" for a
	// bare NOT NULL: the executor generates `<domain>_not_null`). M0110-0001e.
	NotNullName string
	// ClauseErr is DefineDomain's second DEFAULT or conflicting / redundant NULL-ness
	// clause error, raised by the executor (nil when the clauses agree).
	ClauseErr *DomainClauseError
	// Collation is the COLLATE clause (nil when absent: the domain takes the
	// base type's collation). M0110-0001e1.
	Collation *ObjectName

	typePos   int // byte offset of the base type name (DefineDomain's errposition)
	notNullAt int
}

// NotNullAt is the number of Checks written before NOT NULL.
func (s *CreateDomainStmt) NotNullAt() int { return s.notNullAt }

// TypePos is the base type name's byte offset. M0110-0001e1.
func (s *CreateDomainStmt) TypePos() int { return s.typePos }

// DomainClauseError is a CREATE DOMAIN DEFAULT / NULL / NOT NULL clause conflict:
// SQLSTATE, message and the offending clause's byte offset. M0110-0001e.
type DomainClauseError struct {
	Code    string
	Message string
	Pos     int
}

func (s *CreateDomainStmt) Pos() int  { return s.pos }
func (s *CreateDomainStmt) stmtNode() {}

// DomainCheckClause is one CHECK constraint parsed from a CREATE DOMAIN. Each
// becomes a separate pg_constraint row. Name is the explicit CONSTRAINT name
// ("" → auto-generated `<domain>_check`[N]). Expr is the
// raw predicate text (e.g. `VALUE > 0`). DU-002 slice 385.
type DomainCheckClause struct {
	Name string
	Expr string
}

// DropDomainStmt — DROP DOMAIN [IF EXISTS] name [CASCADE|RESTRICT]. M0097-0017.
type DropDomainStmt struct {
	pos      int
	Names    []ObjectName
	IfExists bool
	Cascade  bool
}

func (s *DropDomainStmt) Pos() int  { return s.pos }
func (s *DropDomainStmt) stmtNode() {}

// AlterLargeObjectOwnerStmt is `ALTER LARGE OBJECT <oid> OWNER TO role`
// (gram.y AlterOwnerStmt, OBJECT_LARGEOBJECT). M0149-0001h1a.
type AlterLargeObjectOwnerStmt struct {
	pos      int
	OID      int64
	NewOwner string // "current_user" for CURRENT_USER / SESSION_USER / CURRENT_ROLE
}

func (s *AlterLargeObjectOwnerStmt) Pos() int { return s.pos }
func (*AlterLargeObjectOwnerStmt) stmtNode()  {}
