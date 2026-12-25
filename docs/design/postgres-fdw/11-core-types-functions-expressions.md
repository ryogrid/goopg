# 11 — Types, functions and expressions in the core

- Status: in progress
- Date: 2026-12-23

Oracle: PostgreSQL 18.3 under `postgres/`; C paths are relative to `src/backend` unless they say otherwise. goopg paths are relative
to `internal/`, lines as of 79d9d5008. Every finding was run against goopg and PostgreSQL side by side, on local tables.
Everything here is core work without mention of foreign tables, except §13 (value of a whole row) and the constants in §7.

## 1. Findings

| # | Finding | Kind | Section |
|---|---|---|---|
| 0 | `INSERT ... ON CONFLICT` whose wait for another transaction is interrupted (lock_timeout, statement_timeout, cancel) succeeds and stores a **duplicate primary key** | corrupt data | 1a |
| 1 | Named arguments are dropped: `fd(1, c => 5)` gives 153, PostgreSQL 125; `fd(b => 4, a => 1)` 413, not 143 | wrong result | 2 |
| 2 | Overloads are chosen by value at each call: `f(int)`/`f(bigint)` "not unique"; `pp(2::int8)` calls `pp(int)`, not `pp(anyelement)` | false error, wrong result | 2 |
| 3 | An evaluation error counts as NULL, "no match" or "check passed": generated columns, MERGE, UPDATE ... FROM, FILTER, index predicates, domain checks | wrong result, data | 3 |
| 4 | Domains: only `VALUE IN (...)` is checked by a cast; the base domain's checks are not applied by INSERT | wrong data | 4 |
| 5 | `t = t` with a NULL field is NULL, `row(t.*) = t` is false; both true in PostgreSQL | wrong result | 13 |
| 6 | reg* values in arrays print OIDs; `oid = any(array['pg_class']::regclass[])` finds nothing | wrong result | 8 |
| 7 | IntervalStyle has no effect, extra_float_digits none on stored columns, arrays, rows, COPY, RAISE | wrong output | 8 |
| 8 | SQL functions are never inlined, scalar or set-returning | plan | 6 |
| 9 | Core plans keep `$1` in custom plans, and there is no switch to a generic plan; assignment constants are converted at run time | plan, late error | 5, 7 |
| 10 | Text search: catalog rows on disk, no type, function or operator; `'nosuch'::regconfig` accepted | missing | 12 |
| 11 | `ORDER BY x USING` an operator of a user's operator class: 0A000 | missing | 10 |
| 12 | 140 ordinary built-in functions are missing, 649 operator functions are not callable by name | missing | 9 |
| 13 | No error context from PL/pgSQL, lock waits, COPY of float8 and uuid; missing DETAIL and HINT | message | 11 |

**Did not reproduce:** an error in the *final function* of a user-defined aggregate is reported (`sfuncRaised`,
`executor/operators_join_agg.go:6476`). Still NULL there: a final function that is not found (5700, 5724).
`trim(t)` without FROM is done on `after-embd-pfdw` (M0149-0001h1a42); only merge it.

## 1a. Interrupted lock waits

**Symptom.** Session 1: `BEGIN; UPDATE u SET v = 'b' WHERE k = 1;` and it stays open. Session 2:

    SET lock_timeout = '300ms';
    INSERT INTO u VALUES (1, 'new') ON CONFLICT (k) DO NOTHING;   -- PostgreSQL: 55P03; goopg: INSERT 0 1
    -- after COMMIT or ROLLBACK of session 1 the primary key 1 is there twice

(Fixed for ON CONFLICT with P15-0a.) 75 of 75 runs, PostgreSQL 0 of 75: DO NOTHING and DO UPDATE; `lock_timeout`, `statement_timeout` and `pg_cancel_backend`; session 1 updating, deleting, changing the key or having
inserted it; commit or rollback; READ COMMITTED and REPEATABLE READ; partitioned table; second unique index. Without an interruption it does not occur (0 of 15).

**Cause.** `probeArbiterWaiting` (`executor/operators_upsert.go:1021-1024`) answers a failed `WaitForXID` with "no conflict, no error". `applyInsert` leaves the arbiter index out of its
unique check (`except`, 1213), because it was just probed, so nothing else finds the duplicate.

**Fix.** `return …, false, statementCanceled(werr)`: PostgreSQL's `XactLockTableWait` in `check_exclusion_or_unique_constraint` (execIndexing.c) never returns after a cancel. Tried in a build overlay: all 85 runs of the
script then equal PostgreSQL, with its messages.

**Same pattern, plain cancel only** (timeouts are reported). A cancelled wait counts as "the other transaction has ended":

| Waiting statement, then `pg_cancel_backend` | goopg | PostgreSQL |
|---|---|---|
| UPDATE, DELETE, MERGE (`epqWait`, `operators_storage.go:373`) | goes on waiting, then mostly changes the row and reports success; 40001 in 2 of 10 UPDATE and DELETE runs | 57014 at once |
| SELECT ... FOR UPDATE (`operators_lockrows.go:1670`) | returns the old row at once, without a lock on it | 57014 |
| INSERT of the key (`operators_storage.go:10530`) | 23505 instead of 57014 | 57014 |

(Fixed with P15-0b, together with the sites that were only read as the same mistake: the wait for a catalog row, both waits of `operators_lockrows.go`, the foreign key waits, the speculative
token, `VACUUM`'s ACL wait and `CREATE`/`DROP INDEX CONCURRENTLY`.) Every site returns `statementCanceled`, whatever ended the wait. A closed connection gets the same error; there is nobody to read it.

**Found while testing it, fixed with it** (all compared with PostgreSQL):

- A plain INSERT of a key whose row an open transaction has deleted or updated answered 23505 at once; `_bt_check_unique` waits for that transaction and decides then.
- In REPEATABLE READ and SERIALIZABLE the duplicate found after the wait was 40001; PostgreSQL reports 23505.
- `SELECT ... FOR SHARE` did not wait for an uncommitted UPDATE that leaves the keys alone.
- `WaitForXID` and the speculative token broadcast without the mutex, so a cancel between test and sleep was lost and the wait ended only with the next broadcast.

## 2. Static function resolution

**Symptom.** Rows 1 and 2. Also: `h(int)` beside `h(int, int DEFAULT)` answers where PostgreSQL says "not unique"; `fd(x => 1)` and
`fv()` (VARIADIC without argument) are accepted; `k('1', 2)` with VARIADIC fails; "does not exist" lacks argument types and HINT.

**Cause.** `evalStoredRoutineFuncCall` (`executor/plpgsql_runtime.go:419`) evaluates the arguments and then calls
`resolveRoutineOverload` (1428), which looks at `Datum` kinds; `KindInt` stands for int2, int4 and int8. The planner knows a return
type only if all candidates agree (`optimizer/planner.go` ~20560). `func_arg_expr` in `grammar/pg_grammar.y:1988` drops names.
`Routines.LookupByName` (`catalog/routines.go:704`) searches all schemas and returns them in map order, ignoring `search_path`.

**PostgreSQL.** `ParseFuncOrColumn` → `func_get_detail` → `FuncnameGetCandidates` (`MatchNamedCall`, defaults, VARIADIC, `search_path`)
→ `func_match_argtypes` → `func_select_candidate`; then `enforce_generic_type_consistency` and `make_fn_arguments`.
Defaults are added later, by `expand_function_arguments` (clauses.c).

**Change.** Most of it is already ported, in the wrong place: `contrib/postgresfdw/rexpr` holds `selectCandidate` and `functions`
(`lookup.go:106, 257`), parse_coerce.c (`coerce.go`), `funcCandidate` (`resolve.go:1028`) and the catalog (`syscat.go`, `syscat.tsv`). That is an **existing violation of the coupling rule**: core
operators resolve only because `rexpr/operator.go:11` sets `optimizer.ResolveOperator` in its `init`, and `postmaster/param_deduce.go` uses the whole resolver (`rexpr.Scope`), not only the catalog.

1. **Move**, in two commits, no change of behaviour:
   - a) All of `rexpr` to the core as `internal/rexpr`. It is a typed expression tree and knows nothing of postgres_fdw; it may go on importing `optimizer` and `executor`. This alone removes both violations.
   - b) Split off what the optimizer itself must import, `internal/parser/parsefunc`: `syscat.go` and `.tsv`, `lookup.go`, `format.go`, the type-level part of `coerce.go` (its first 452 of 689 lines), the OID constants of `node.go`,
     `fail`. Tried in a build overlay: these 1700 lines compile and import only `catalog` and `parser`. `syscat.go:301` needs `columnTypmod`, so `executor.AttTypmodForOID` moves to `catalog`; `ColumnTypeIdentity` can stay, only `rexpr` calls it.
     The rest cannot simply move, since `operator.go` and `resolve.go` take `optimizer.Expr` and return `optimizer.PlanError`: an import cycle. The selection in them becomes functions over
     `parsefunc.Arg{Type uint32, UnknownLiteral bool}` with their own result and error types. Thin adapters in `optimizer` turn expressions into `Arg` and errors into `PlanError`; they replace the `ResolveOperator` hook.
     The node-level half of `coerce.go`, `collate.go`, `consts.go` and `simplify.go` stay in `rexpr`, whose `Catalog` embeds that of `parsefunc`.
     The types of the arguments come from `optimizer/arg_type.go`, not from `exprType`: that one serves the wire and the executor, has no domains, says `text` for an untyped literal
     and guesses the result of operators. Functions and operators use the strict `search_path` (`SearchPathCatalog.OperatorSchemas`).
2. **Grammar**: `FuncCall`, `TableFuncRef`, `RowsFromEntry` and `CallStmt` get `ArgNames`, parallel to `Args` and nil without a name (`CallStmt` had it already).
   A `NamedArg` node inside `Args` would have to be known to each of the ~120 places that walk or match arguments, among them all that take built-ins by name.
   Accept `VARIADIC` with names, in FROM and in CALL. `VARIADIC ARRAY[...]` is still expanded for the built-ins, `VariadicArray` keeps the array for user functions. Errors 42601 "positional argument
   cannot follow named argument" and "argument name \"%s\" used more than once" from `ParseFuncOrColumn`. Deparsers print the names.
3. **`parsefunc.ResolveFunction(cat, name, args []Arg, argNames, variadic) (FuncResolution, error)`**: OID of the routine, declared types after
   polymorphic resolution, result type, `retset`, `nvargs`, order of the arguments, defaults to add. It returns `FUNCDETAIL_NOTFOUND`
   and `_MULTIPLE` with PostgreSQL's texts ("Could not choose a best candidate function. You might need to add explicit type casts.").
4. **Planner**: at `*parser.FuncCall`, call it for names of user routines. Reorder, add defaults, wrap arguments in `CastExpr`, store
   `FuncCall.RoutineOID` and `ReturnType`. Replace `withDefaultArgs` and the other callers of `LookupByName` (operators_call, havingtowhere,
   jointreepullup, derivedpullup, considerparallel, fieldselect, subplan, bulk_insert) by lookup by OID. Same for the FROM paths
   (`planner.go` ~7958, ~8127), select-list functions (~7323) and `analyzer.go:2705`.
5. **Executor**: lookup by OID; `resolveRoutineOverload`, `routineArgsCompatible` and `routineArgsExactMatch` are deleted.
   PL/pgSQL replaces variables by text before parsing, so a bare value has lost its type: emit `'…'::type` there.
6. **`BEGIN ATOMIC`**: PostgreSQL binds the names at CREATE (`prosqlbody`). goopg keeps the text (`; SELECT k2 ( ) ;`) and resolves it at each call, which works only because the lookup ignores `search_path`. Once
   it honours the path, `atom2()` calling `s2.k2()` fails for a caller without `s2`. So the routine stores the `search_path` of its CREATE, and an atomic body is resolved under that. Dependencies of the body (DROP of `k2` is refused) are not included.

What the code does beyond or other than the list above:

- goopg keeps defaults, constraints, views and index expressions as text and resolves them under the caller's path. So a name that is nowhere on the
  path, and is no built-in's, is looked for in all schemas.
- Expressions of indexes and of partial indexes are resolved without a catalog, because the type found there selects the on-disk format of the key and
  existing indexes must stay readable. A user function in them is bound when it first runs (`optimizer.BindFuncCall`).
- The body path is `Routine.BodyPath`, in the JSON metadata. A routine of an older version has none; its body runs under the caller's path, as before.
- Functions in FROM whose arguments refer to an outer query of unknown type are chosen by the number of arguments. A cast written as a function in FROM is 0A000.
- `EXECUTE` of a prepared statement plans the text again, so it sees overloads made since; PostgreSQL keeps the resolution of `PREPARE`.
- IMMUTABLE user functions are not folded for remote conditions: `f(1) = c1` stays local.
- A whole-row reference to a view in UPDATE or DELETE has the row type of the view.

Built-ins keep their dispatch by name in this step. A user function that shares a name with a built-in must compete with it:
the candidate list has both (`syscat.tsv` has all of pg_proc), a built-in winner goes the old way.

**Fit with `after-embd-pfdw`.** That branch changes `exprType` in `planner.go` (name-returning functions, abs/gcd/lcm/div, subscripts,
array types, `WireTypeOID`, `ColumnRef.DomainTypeOID`). `FuncCall.ReturnType` stays the string its `exprType` reads, so the
two fit. Merge that branch **before** P15-2; its fixes change which overload an argument selects.

**Risks.** Highest of this document: every wrong `exprType` becomes a wrong or failed resolution, where the value used to
decide. Before the switch, run both resolutions in the regress and testport cases and log each disagreement; switch when all are explained.
`search_path` is already in the key of the plan cache (`postmaster/dispatch.go:1786`). The resolved OID is in the plan, and CREATE, ALTER and DROP FUNCTION clear the cache like other DDL; a test pins that for each of them.

**Tests.** The cases above against PostgreSQL; regress `polymorphism`, `create_function_sql`, `plpgsql`, `rangefuncs`; `f_ext(1) = c1`.

## 3. Swallowed errors

A scan of the executor for discarded evaluation errors, each confirmed by a statement that PostgreSQL refuses:

| Place (`executor/`) | Effect of `1/0` or a raise |
|---|---|
| `operators_generated.go:34`, and `copy.go:~932` ignores its error | generated column stored as NULL |
| `operators_merge.go` 141, 369, 405, 474, 572, 781, 868, 954 | MERGE condition false: **another branch changes the data** |
| `operators_storage.go` 6678, 7822, 8309, 8620, 8946, 9139 | UPDATE/DELETE over children, UPDATE ... FROM, DELETE ... USING: no match |
| `operators_join_agg.go` 4294; ~4717 and its bytea branch; 5054 | FILTER skips the row; string_agg delimiter; aggregate ORDER BY key is NULL |
| `operators_join_agg.go` 2862, 3580, 4094 | passed-through columns NULL |
| `partial_index_maintain.go:31`, `pgindex_exprkey.go:112` | row enters the index; CREATE UNIQUE INDEX succeeds |
| `operators_fk.go:2227` `evalDomainCheckExpr` | every parse, plan or run error is a pass |
| `operators.go:1028` | WITH TIES |

Also expression statistics in ANALYZE, `percentile_cont`, `mode`, `count(DISTINCT expr)`.

**Change.** Return the error everywhere. Generated columns: replace the private `evalGenExpr` by the normal compiled expression of the
column (`ExecComputeStoredGenerated`, nodeModifyTable.c); a construct that only `evalGenExpr` knew must not be lost. Aggregates: `aggEvalList` errors go up through `advance`.
CHECK errors lose the wrapper "internal error: could not evaluate check constraint" when the cause is a user error (`ExecRelCheck`
adds nothing). The four sites 8309, 8620, 8946, 9139 are also in document 13 §2 — **do them there**, with its left-to-right rule.

**Opposite defect**: `coalesce(1, 1/0)` and `EXISTS (SELECT 1/0)` raise here and not in PostgreSQL. COALESCE must evaluate lazily, and
folding must not raise for an argument never reached; EXISTS drops its target list (`simplify_EXISTS_query`, subselect.c).

**Guard.** A unit test that parses `internal/executor` with `go/ast` and fails when the error of `evalExpr*` or `aggEvalList*` is assigned
to `_`, or when an `err != nil` branch of such a call neither uses nor returns it; exceptions in a list with a reason. Runs in seconds.

**Risk.** Conditions evaluated in another order than in PostgreSQL now raise where they were silent. Some gaps in the evaluator were hidden this way; they become visible as errors, which is the purpose.

**Assignments to parts (P15-26).** The target of SET and of the column list of INSERT is a column with a path (`parser.Indirection`: field or subscript). `optimizer/assign_path.go` turns it into one expression for the whole column: nested calls of `array_assign_subscript`, `array_assign_slice` and `field_store`, in which a `CaseTestExpr` is the old value of the part, as in transformAssignmentIndirection. Several parts of one column are joined, and only the result is checked by the column's domain. PL/pgSQL uses the same for `x[1].f := v` (`NewPart`). Not done: subscripts of jsonb as target (0A000).

**Generated columns (P15-18).** An expression is compiled once per statement and evaluated as in SELECT, so a stored value is as good as the evaluator: functions it lacks raise an error and store nothing. Two representations matter for whoever adds a path that writes rows:

- A column over a domain on an array type has the type of the array (`IsArray`) plus the domain's name. Rows of older versions hold the array's text in the same place; `array.RenderTextStyled` accepts both.
- An enum value read by a scan node carries its sort order, a decoded row only the label, which compares as text. Code that reads a tuple itself passes the row through `ctx.enumColumns` and `applyEnumColumns` before it evaluates a condition.

## 4. Domains

**Symptom.** `(-5)::pos` is accepted for `CREATE DOMAIN pos AS int CHECK (VALUE > 0)`; so are casts inside arrays and composites,
text literals, function arguments and results, PL/pgSQL variables, prepared parameters, `ADD COLUMN x pos DEFAULT -1`. `VALUE IN ('a','b')`
accepts `'A'`. INSERT ignores the checks of a base domain.

**Cause.** The `CastExpr` arm (`executor/expr.go:~621, 1105`) calls `checkDomainInValues` (21312), a text match with `strings.EqualFold`.
Only DML runs `checkDomainConstraintsForRow` (`operators_fk.go:2121`), for the outermost domain, with a SQL statement per value.

**PostgreSQL.** `coerce_to_domain` (parse_coerce.c) puts a `CoerceToDomain` node above the coercion to the base type;
`load_domaintype_info` (typcache.c) collects the constraints, those of base domains first, each level sorted by name;
`ExecEvalConstraintNotNull` and `ExecEvalConstraintCheck` (execExprInterp.c) raise 23502 "domain %s does not allow null values" and
23514 "value for domain %s violates check constraint \"%s\"" with `errdatatype`/`errdomainconstraint`. Text input goes through `domain_in`.

**Change.**
- `executor.domainChecker` (`domain_check.go`): the flattened constraints, NOT NULL first, base domains before those over them. It is compiled once
  per statement, kept in `Context` and dropped by the next DDL command. No statement per value.
- No node of its own: a `CastExpr` whose target is a domain is `CoerceToDomain`. The type name decides it at execution, a built-in name costs no
  lookup. The planner makes it for casts and for arguments (`coerceArgument`); it is never folded. An operand of a built-in operator is taken
  as the base type (`overBaseType`).
- `coerceDomains` is the one entry for values that already exist: results of SQL functions, everything PL/pgSQL stores (declaration, assignment to a
  variable, an element or a field, INTO, RETURN, RETURN NEXT, RETURN QUERY), prepared parameters. It walks arrays and records whose type uses a
  domain; `recordIn` and `arrayInElems` do so for text.
- `checkDomainInValues` is gone. Since P15-5 the row check of INSERT, UPDATE, MERGE and ON CONFLICT covers only the columns that no assignment coerced: omitted ones (the check on NULL of `rewriteTargetListIU`), generated ones, and those whose type the planner could not find (`Uncertain`). COPY and referential actions check as before.
- ALTER DOMAIN SET NOT NULL, ADD CHECK and VALIDATE CONSTRAINT read the columns of the domain; ALTER COLUMN TYPE checks the new values. The catalog has no
  `convalidated` for domains, so pg_constraint shows a NOT VALID constraint as valid.
- Not done: ADD COLUMN with values for the rows that exist (P14-20c), assignment to a field of a column (`SET c.p = …`), `value[1].field` in a CHECK
  (the grammar has no field after a subscript; using such a domain is an error).
- `ExecError` gets `Schema, Table, Column, DataType, Constraint`, sent as fields s, t, c, d, n; also filled for 23502, 23503, 23505, 23514 of tables. `aboutTable`, `aboutColumn`, `aboutConstraint`, `aboutDomain`
  (`error_object.go`) are errtable() and its relatives. RAISE … USING and GET STACKED DIAGNOSTICS know the fields; a NOTICE does not carry them.

**Risks.** Double checks (cost only) and a missed path (wrong data): keep the row check until a test covers each path. Domain columns
keep `Type` = base type (rule of `after-embd-pfdw`); take the domain from `DeclaredTypeName`. Existing clusters may hold values that violate a check; reading does not check, as in PostgreSQL.

**Tests.** Regress `domain`; `testport/testdata/types/domains.sql`: the paths above with CHECK, NOT NULL and base domain.

## 5. Assignment and constants at parse analysis

**Symptom.** `INSERT INTO t (a) VALUES (99999999999)` and `UPDATE types SET ch = 'abcdef'` fail when the row is stored: after the remote
connection is open, and not at all with `WHERE false`. `UPDATE t SET a = v` (text into integer) and `INSERT INTO t (a, a)` are accepted.
Other words for a wrong type.

**PostgreSQL.** `transformAssignedExpr` (parse_target.c): `coerce_to_target_type(…, COERCION_ASSIGNMENT)`, else 42804 "column \"%s\" is of type
%s but expression is of type %s", HINT "You will need to rewrite or cast the expression."; an unknown literal is converted by the input
function at once (`coerce_type`). The length coercion of `char(n)`/`varchar(n)` is a function call that `eval_const_expressions` folds.

**Change.** `optimizer.assigner` (`assign.go`), built on `parsefunc` (§2), is used by INSERT (VALUES, SELECT), UPDATE, MERGE and ON CONFLICT. It yields a `CastExpr` with `Assigned` = the column,
or the expression itself if type and length are right already. A cast of a literal is evaluated while planning (`EvalAssignedConst`) to raise its error there; the plan keeps the cast until the simplifier of §7 replaces it.
Where the type of the value cannot be found, the column goes into `Uncertain` and is converted when the row is stored, as before. `coerceRowForConstraintChecks` stays for those columns and for COPY.
The analyzer's own check (`isAssignable`, `castAssignmentError`) is gone.
What a literal means depends on settings, so §7 "What a shared plan may hold" is due here, not only with parameters.
`checkInsertTargets` gives 42701 for repeated columns. FROM names: 42712 "table name \"x\" specified more than once"; 42P01
"invalid reference to FROM-clause entry for table \"t2\"" with its HINT (`errorMissingRTE`, parse_relation.c).

**Risk.** Statements that goopg accepted too freely will fail, as they should; ORMs that were tested only on goopg may notice.

## 6. Inlining of SQL functions

**Symptom.** `WHERE odd(id)` with `LANGUAGE sql` stays a call: no index use, no pushdown. `SELECT * FROM ff(1)` is a Function Scan.

**PostgreSQL.** `inline_function` (clauses.c:4554) refuses unless all of this holds:
- LANGUAGE sql, prokind f, not SECURITY DEFINER, not set-returning, result not RECORD, no SET clause, not already being inlined, current user has EXECUTE;
- the body is one `SELECT expr` without FROM, WHERE, aggregates, window or set-returning functions, sublinks, WITH, GROUP, HAVING, DISTINCT, ORDER, LIMIT or set operation; not a whole-tuple result; its type is the declared one;
- the body is not more volatile than declared; if STRICT, it has only strict constructs and uses every parameter; no argument has a context-dependent node (`CaseTestExpr`);
- a parameter used more than once has an argument **without a subplan**, not volatile, and not dearer than 10 × cpu_operator_cost. (`a6((select 1))` with body `$1+$1` stays a call.)

`inline_set_returning_function` (5067) replaces the range table entry before subqueries are pulled up. It refuses unless:
- the item is one function (not `ROWS FROM` with several) without ORDINALITY, declared to return a set, arguments without volatile functions and subselects, current user has EXECUTE;
- LANGUAGE sql, prokind f, not STRICT, not VOLATILE, not SETOF void, **not SECURITY DEFINER, no SET clause**: a body inlined in spite of these would run with the caller's rights and settings;
- the body is one plain SELECT (it may have FROM and the rest); a composite or RECORD result is the whole tuple, not one composite column (`select t from t` stays a Function Scan, `select * from t` does not).

Checked on PostgreSQL 18.3 for SECURITY DEFINER, SET, `ROWS FROM`, the composite column and the subplan.

**Change.** New file `optimizer/inline_function.go`; the executor supplies the parsed body and its catalog (`InlineBody`), because it checks EXECUTE and knows the session.
- A call is inlined at two places. When it is resolved (`inlineResolved`), unless all of its arguments are constants, so that sort and group keys, partition keys, indexes, `ON CONFLICT` and foreign tables see the same expression as the rest of the statement. And in the
  simplifier of §7 after `evaluate_function` (`inlineOrKeep`). Only whole statements inline: the executor keeps single expressions (defaults, checks) for every user.
- The body is resolved with the parameters as `ParamRef` of the *actual* argument types, then coerced to the result type (`check_sql_fn_retval`), substituted and simplified again. Output columns keep the name and the lack of a length that the call has.
- **Resolved bodies are not cached.** A string body depends on the caller's `search_path`, on the actual types of polymorphic parameters and on the settings that read literals. Only the raw parse tree is kept. `BEGIN ATOMIC` bodies are resolved under the `search_path` stored at CREATE
  (§2, step 6), never the caller's.
- `inline_set_returning_function` (`inline_srf.go`) comes before pull-up. FROM is still a parse tree there, so the arguments are put into the tree of the body, with a cast where the type differs, and the body becomes a subquery with the names and types of the function's columns. PostgreSQL inlines more:
  a function stays a Function Scan here if an argument reads a column (LATERAL), if the arguments have names or VARIADIC, if it is polymorphic, `BEGIN ATOMIC` or in a view (whose owner would have to read the tables of the body), if the result needs a cast, if the body has locking clauses or names a WITH query of the
  statement, and if the statement uses the row of a function as a value. The rows are the same, the plan is slower.
- Errors in the body get CONTEXT `SQL function "%s" during inlining` and the inner query and position (`sql_inline_error_callback`). An error of the body's own constants (`x + 1/0`) has no CONTEXT.
- `CREATE OR REPLACE`, `ALTER` and `DROP FUNCTION` clear the plans of all sessions.
- An unused argument that is a literal of a domain or of an array of one is not read during analysis here, so such a call is not inlined: its error would be lost.
- PostgreSQL does not run a statement in parallel that calls a PARALLEL UNSAFE function, which is the default (`max_parallel_hazard` on the statement before inlining). goopg planned such statements in parallel; now they are planned again without workers. A user function has its `procost`.

**EXECUTE and the shared cache.** A plan is found by text, database and settings, not by role (`planCacheKey`), and an inlined call leaves no node that checks. Therefore a plan with an inlined body, and one that kept a call because EXECUTE is missing, is private to the session (`PlanIsPrivate`), as
one with the result of a user function already was. No list of functions and no check at each use is needed.
- A plan that Parse makes without a session inlines nothing and is made again at execution.
- A generic plan of the session survives `SET ROLE`, as in PostgreSQL, where nothing invalidates it either. PL/pgSQL plans its statements at each call, so there the role of that moment counts; PostgreSQL keeps the plan of the function's first calls and may still run the body after `SET ROLE`.
  goopg is on the stricter side.
- Without EXECUTE the call stays and fails when it is evaluated. PostgreSQL fails in `ExecInitFunc`, so also for EXPLAIN and for a scan without rows.
- A **view does not carry its owner here**: `SELECT FROM v` of a superuser's view that calls `sec` is refused for a reader without EXECUTE, in PostgreSQL and in goopg. Document 15 §7 "views carry their owner" is for relations only.

`rexpr/simplify.go` has its own `inline` for 13 built-ins and refuses user functions ("SQL function …"). It then sees expressions already
inlined, and that refusal stays only for functions that PostgreSQL does not inline either.

**Risks.** Rights first: a two-role test runs one text as the owner until it is cached (three times), then as a role without EXECUTE: in the simple protocol, as unnamed and named statement, through a view, in a PL/pgSQL function, with REVOKE in between, and then again as the owner.
A volatile argument evaluated twice, and NULL with STRICT: both have negative tests, as has each refusal above. Plans of local queries change, so the TPC gates must run.
**Removes** the 4 + 18 entries "goopg does not inline SQL functions"; two of them become "another plan of about the same cost".

## 7. One constant folder, with parameters

**Symptom.** Core plans always keep `$1` (`Filter: (t1.c8 = $1)` where PostgreSQL prints `'foo'::user_enum`), postgres_fdw always inserts the
value. PostgreSQL does the second for five executions, then switches to a generic plan with `("C 1" = $1::integer)`. `$1::int | 4` is not a constant, so no equivalence carries it to the other side of a join. `= NULL` parameters still scan.
`pi() > f8`, `f_over_ext('a') = c1` and `r && int4range(1, 5)` are checked locally.

**Cause.** Two folders: `optimizer/foldconst.go` (no casts, no parameters, functions of int/numeric/bool/text only through
`executor/fold_func.go`) and `rexpr/simplify.go`, a full port of `eval_const_expressions` that only postgres_fdw sees.
`postgresfdw/plan.go:165` binds parameters by itself — also a coupling problem: whether a plan is custom is the plan cache's decision.

**Change.**
- `optimizer.Simplify(ps, e)` = `eval_const_expressions_mutator`: casts, operators and functions whose procedure is immutable (stable when estimating), strict calls with a NULL argument, AND/OR/NOT, CASE, COALESCE, NullTest, BooleanTest, `= ANY`.
  Volatility and strictness come from `parsefunc`'s pg_proc, so no list like `foldable.tsv` is needed. Port the rules from `rexpr/simplify.go`; evaluate with the executor through the existing `EvalConstFunc` hook, widened to all types.
- `planState.BoundParams`: set for custom plans, nil for generic ones; `ParamRef` becomes a constant there. Who decides is the next paragraph.
- The FDW receives simplified expressions. `boundParams` in `postgresfdw/plan.go` and folding in `rexpr` are deleted after comparison.
- A qual that is constant FALSE or NULL becomes a `Result` with `One-Time Filter: false`, which exists for literals.

**State after P15-6a.** `optimizer/simplify.go` and `foldconst.go` fold as above, without parameters; the value comes from the hook `EvalConst` and is accepted only if its literal reads back as the same value under other settings.
A literal that its input function rejects is an error of the statement (class 22, with position), also under `WHERE false`. Not folded in the core: money, reg*, records, polymorphic results, domains, and the length coercion
of a cast (`'abc'::varchar(2)` is computed for each row and EXPLAIN shows `'abc'`). An immutable user function is run while planning only in a session with foreign servers, and such a plan stays out of the shared cache
(`PlanIsPrivate`); without foreign servers it is called at execution, so a NOTICE of it appears once per row and not once per plan. A plan made only for its row type (Parse, CREATE VIEW) reads its literals and folds nothing.
`rexpr` still folds for postgres_fdw; its reg* constants have their OID in `Const.Object`, which decides whether they are sent.

**Custom or generic** (document 15 §6). PostgreSQL makes a new plan source at each Parse, so an unnamed statement always gets a custom plan; a named one after `choose_custom_plan` (plancache.c:1158). goopg serves both from the shared cache by text.
Server CPU per transaction in goopg, one client:

| Statement | extended, plan shared | prepared, plan shared | simple, text never repeated = planned each time |
|---|---|---|---|
| `SELECT … WHERE id = $1` (primary key) | 305 µs | 270 µs | 328 µs |
| join of two tables by a non-unique column | 448 µs | 380 µs | 776 µs |

So planning anew costs up to 20 % for a key lookup and about 330 µs for a small join (PostgreSQL's latency for the same join goes from 0.14 to 0.21 ms). Decision, as in document 15 §6 but with a closed list:
1. **Exempt**, keeps the shared generic plan: one plain table, not partitioned and not foreign; every parameter is either (a) the bare operand of `column = $n` with the column's own type, and these columns contain all key columns of a
   unique, immediate, non-partial index without expressions, or (b) in the target list of SELECT or RETURNING, in VALUES or in SET, outside any subquery. These are pgbench's statements and an ORM's access by key.
   "In no clause that a statistic looks at" is not enough: `$1 = 1 AND c = 'x'` becomes a Result with a false One-Time Filter, `LIMIT $1` changes the estimate from 2000 rows to 1, `$1 IS NULL OR b = $1` an index scan instead of a Seq Scan. The first two have no statistic.
2. **The exemption is for the extended protocol only.** SQL `EXECUTE` already bypasses the cache (`disablePlanCache`, `dispatch.go`) and shows its plan: PostgreSQL prints `Index Cond: (id = 1)` for the first five `EXPLAIN EXECUTE` and `(id = $1)` from the sixth, also for a primary key. An `EXPLAIN` sent through the extended protocol is not exempt either.
3. **All others** follow PostgreSQL: unnamed → custom at each execution; named and SQL-prepared → forced modes, no parameters → generic, five custom plans, then the generic plan if it is cheaper than their average with planning cost (`cached_plan_cost`).
   The counters belong to the session's prepared statement. The generic plan is in the shared cache, a custom plan never.
4. `pg_prepared_statements.generic_plans/custom_plans` (constant "0", `postmaster/conn_tx.go:875`) show what `choose_custom_plan` would have decided, also for exempt statements: 5 custom, then generic.
5. Parse and Describe need types, not a plan. For statements that are not exempt they use `planForSchemaOnly` and the cache of parameter types, extended by the result columns; else each statement would be planned twice.

**State after P15-6b.** `postmaster/plan_choice.go` holds the choice (`planChoice`, one per prepared statement of a session) and the exempt class (`valuesDoNotMatter`, kept with the cached plan).
The values travel with the planning catalog (`SearchPathCatalog.ParamValues`, as `ParamTypes` does), so `$n` is a constant for every consumer from the start; postgres_fdw and `rexpr` have no parameters of their own any more. Deviations:
- UPDATE, DELETE and MERGE have no cost in goopg. If the values matter to such a statement it keeps custom plans; PostgreSQL may change to the generic one.
- Parse still makes and caches a generic plan where it needs a row type (step 5 only for the parameter types): the plan is used again when the choice falls on the generic one.
- EXPLAIN through the extended protocol always has the values, as in PostgreSQL. A statement of an SQL function is planned at each call, with the values unless `force_generic_plan` is set.
- An UPDATE or DELETE with a constant false condition still scans its table: the `Result` exists for SELECT only.
- `pg_prepared_statements` lists the statements of PREPARE, not those of the protocol.

The class is found once per text and kept with the parameter types. Gate: `pgbench -M simple`, `extended` and `prepared` within 2 % (document 15 §6), and the join above, whose loss in `extended` is expected and reported, not hidden.

**Literals in stored text (P15-26 c).** goopg stores the text of views, defaults, checks, generated columns, index predicates, WHEN, domains and parsed function bodies, where PostgreSQL stores constants. `optimizer.StoredLiterals` finds the date/time literals in the resolved expression, also in domains, arrays and ranges and next to an operand that gives them their type; `rewriteDateTimeLiterals` writes their values in ISO form into the text when the object is made. Not done: multiranges, which have no input function yet, and literals with `E''` or `U&''`.

**Variables of PL/pgSQL in queries (P15-28).** The variables were put into the text of a query, wherever the word appeared: also as
the target of an INSERT, in an alias, or for a column. Now the names in the parsed query are resolved as for SQL functions: the
analyzer says which references are columns, and the rest is replaced by typed literals in a copy (`bindStatement`). A name that is
both is the error of PostgreSQL (42702), or what `#variable_conflict` or `plpgsql.variable_conflict` say. Utility commands get no
variables. PostgreSQL reads the setting when it compiles the function, goopg when it calls it. A loop parses its queries once.

**What a shared plan may hold.** Today a literal is converted when the statement runs. With §5 and folding its *value* is in the plan, and the key must contain everything that conversion reads:
- DateStyle, TimeZone and the abbreviations are in the key already (`dispatch.go:1852`). IntervalStyle came with P15-5, as `interval '-1 2:03:04'` is −93784 s under `sql_standard` and −79016 otherwise. money is not folded, as it depends on `lc_monetary`;
  `to_tsvector(text)` is stable and not folded, so `default_text_search_config` need not be in the key. `PreparedLiteralSettings` keeps the settings and the time of PREPARE.
- `'now'`, `'today'`, `'tomorrow'`, `'yesterday'` in date and time types stay unconverted in a shared plan and are read at execution, so every statement gets its own time. PREPARE and CREATE VIEW freeze them, as in PostgreSQL: there
  the planner has a clock (`PlannerSettings.LiteralClock`) and writes the time into the literal.
- Stable functions are folded only for estimates, never into the plan.

**Risk.** An error while folding must not surface if the expression would never be evaluated: PostgreSQL does raise in `evaluate_expr`,
but not in branches cut by CASE or COALESCE. Follow the mutator's order exactly. Plans that hold bound values must never enter the shared cache.

**Removes** 1193, 1201 (`custom`); 2 entries "NULL parameter" (scan), 1 (modify); 3 "constant is not carried over" (join); 8 of
`fdwQualsDiffer`; the constants among `declined` in `quals_test.go` (money and interval literals need their input functions in the folder); 1196–1200 (reason `names`, `'foo'::user_enum`).
Not included: the scan entry `EXECUTE re(6)` (a generic plan is made again for each execution); it needs a cached generic plan for foreign scans.

## 8. One output function

**Symptom and cause.** Values become text in at least six places with different rules: `postmaster/dispatch.go:~4030`
(`appendTypedCellText`), `executor/expr.go:6147, 6184` (`formatDatumDateStyle`), `datum.go:1097` (`formatInterval`, postgres style only),
`catalog/codec.go:2175` (`PGFloatOut`, shortest only; nobody reads extra_float_digits), `copy_text.go`, `codec_array.go`. Arrays and records
are *stored in a Datum as output text*, made under the session's settings at decode time. `array_construct` (`expr.go:13432`) uses the
untyped formatter and so writes OIDs for reg* types.

**Change.**
- `executor.OutputText(ctx, t catalog.Type, d Datum) string` = `OidOutputFunctionCall` (`output_text.go`). `RowOutput` is the same for the rows of a result or of COPY: it chooses the function of each column once, and per
  row it reads only the settings these functions depend on, as `set_config` in a row changes the output of the next. `OutputStyle` holds DateStyle, order, zone, IntervalStyle, extra_float_digits, bytea_output,
  lc_monetary. Names of reg* values are resolved under the session's `search_path`.
- Used at **all** boundaries: wire, COPY, cast to text, `||`, `concat`, `format`, `array_to_string`, `string_agg`, record and array output, RAISE, error DETAIL. Types come from `exprType`, not from the Datum.
- **Canonical inner text**: inside a Datum, arrays and records hold elements in a fixed form: ISO dates, postgres intervals, shortest floats,
  hex bytea, OIDs for reg* (`output_nested.go`). `OutputText` parses and writes again only if there is a reg* in the type or a setting that the type depends on deviates, so the usual case
  costs one test of a flag. Parts that are not canonical, such as text an older version stored, are left alone. Decode no longer reads settings, which also makes cached rows independent of `SET`.
  Two exceptions: an **anonymous** record (`ROW(...)`, a record variable) has no type that names its fields, so it is written in the session's style at once and record_in reads it when it becomes a
  value of a named type; and an `aclitem` is text in a Datum, so `array.OutputStyle` stays for one thing, the names of its roles.
- A literal stored in an array column, assigned to a PL/pgSQL variable or read by COPY goes through array_in or record_in, as an index key is made of the canonical text.
- Input under `IntervalStyle` sql_standard: one leading sign holds for all fields (`DecodeInterval`). Not yet for COPY FROM and an untyped literal next to an operator.
- `EncodeInterval` (utils/adt/datetime.c) for sql_standard, postgres_verbose, iso_8601; `float8out_internal`/`float4out`: `extra_float_digits > 0` → shortest, else `%.*g` with 15 (6) + digits.
- A reg* value, scalar or element, is the OID (`regIdentifierInput`, `regCast`); a cast from an integer no longer makes the name. The error position of a literal is that of the literal, also
  where INSERT or UPDATE assigns it (`coerceAssigned`: looked up when the input fails); what fails for a value of a row has no position.
- `regconfig`, `regdictionary`, `regcollation` input looks the name up: 42704 "text search configuration \"%s\" does not exist" (`regconfigin`). The objects of initdb have the OIDs that
  initdb of 18.3 gives them (`reg_textsearch.go`), although pg_ts_config does not show them before §12.
- On disk, `regnamespace`, `regoper`, `regoperator`, `regconfig` and `regdictionary` stay variable-length text: the digits of the OID. Older versions stored what the statement said; a name of initdb is
  read as its OID, any other name stays text until the row is written again.

- **postgres_fdw, in the same commit**: `constShippable` (`foreignexpr.go`) is the switch on `consttype` of `foreign_expr_walker` (contrib/postgres_fdw/deparse.c:393–458): `is_shippable` of the
  object, NULL allowed. `rexpr` still refuses reg* literals, so the condition is evaluated locally; who folds the first one (§7) sets `rexpr.Const.Object` to the OID, without it the constant is not sent.

`SET extra_float_digits = 3` and `intervalstyle = postgres` on the remote session (`set_transmission_modes`) stay in postgres_fdw as upstream.

**Risks.** Performance of wide scans: `appendTypedCellText` is hot, keep its typed fast paths and select them once per column. Text stored by
older versions in array columns is binary on disk, so no migration; statistics that keep text of arrays need ANALYZE only for reg* arrays.

**Tests.** Matrix types × settings × boundaries against PostgreSQL, scalar, array and record; regress `interval`, `float4`, `float8`, `arrays`, `regproc`.
**Removes** the scan entry IntervalStyle and the modify entry extra_float_digits.

## 9. Built-in functions and operators

**State.** Of the names in pg_proc, 921 cannot be called: 649 implement operators, 25 casts, 120 are support or aggregate functions, 140 are ordinary.

- **Operator and cast functions**: generic. The planner resolves every built-in call to its pg_proc row. If a cast has that `castfunc` or an operator that `oprcode`, the call runs as the cast or the operator: `int4eq(1, 2)`, `date(ts)`, `int4(x)`. New functions are registered by their OID in `executor/builtin_procs.go` and called with arguments of the declared types; an operator whose function is registered runs it (inet, geometry, jsonb).
- **Needed for the lists**: `make_interval` (named arguments and defaults from §2; defaults of built-ins are in `system_functions.sql`), OVERLAPS (all `overlaps` forms as in system_functions.sql and date.c; grammar `row OVERLAPS row` → function call, "wrong number of parameters on left side of OVERLAPS expression"),
  `jsonb_typeof`/`json_typeof`, inet functions (`host, text, abbrev, family, masklen, netmask, network, broadcast, hostmask, set_masklen, inet_same_family, inet_merge`),
  `int[] = ARRAY[...]` (types `int4[]`, solved by operator resolution on both sides), point operators `~=`, `<->`, `<@`; `pt = pt` → 42883.
- **Errors of formatting.c**: `to_number('foo', '999')` must fail with 22P02 `invalid input syntax for type numeric: " "`. `to_date`/`to_timestamp` print Go's `time.Parse` error;
  port `from_char_parse_int_len` and the parser (`DCH_from_char`): 22007 `invalid value "foo" for "YYYY"`, DETAIL "Value must be an integer.". Port, don't patch the messages.
- **The other ~110** (trigonometric functions, json and jsonb functions, `width_bucket`, `quote_nullable`, geometry): outside this list, about 4000 lines; one task per family, after P15-9, in the order json, math, geometry.

**Removes** the 8 "not accept" (with §2 for `f_ext`, and trim by merge) and the 3 "another error" entries of `fdwQualsDiffer`.

## 10. Sorting by an operator of a user's operator class

**Cause.** `ORDER BY ... USING` knew only the type's default order and refused other operators with 0A000.

**PostgreSQL.** `addTargetToSortList` with `get_ordering_op_properties` (lsyscache.c:265): the operator is strategy 1 or 5 of a btree family; 5 means reverse and NULLS FIRST by default.
Else 42809 "operator %s is not a valid ordering operator" with its HINT. The comparison is support function 1 of the family (`PrepareSortSupportFromOrderingOp`).

**Solution** (P15-10, P16-48). The expression of such a sort key is an `optimizer.SortUsing`: the operand, the operator, its family, whether it is the ">" of the family, the call of support function 1 and the equality operator (`resolveSortUsing`).
So path keys, which compare expressions, keep the order apart from the default one: neither an index nor a merge join counts as sorted by it. The executor compares through `sort_using.go` in sorts, incremental sorts, Gather Merge, windows,
aggregates with ORDER BY, WITHIN GROUP and WITH TIES, and an error of the function ends the statement. EXPLAIN writes `USING <^` (`show_sortorder_options`), views `USING OPERATOR(s.<^)`, postgres_fdw `USING OPERATOR(...)`
(`appendOrderBySuffix`) if the class is shippable. The btree comparison functions (`btint4cmp` ...) can be called from SQL, as support functions written in SQL need them.

**Open.** DISTINCT and GROUP BY that would take an "=" of such a family that is no built-in one are refused (0A000). RANGE with an offset is refused as in PostgreSQL for a family without in_range; a family that has one cannot be made in goopg.
A qualified operator class in `CREATE INDEX ... (a s.opc)` is a syntax error, and an unknown one is accepted.

**Removes** 1014, 1018, 1035, 1037, 1041, 1054. **Not included**: using an index of a user's operator class for scans (M, planner area).

## 11. Messages and context

goopg has no `error_context_stack`; `ExecError.Context` is written at single places, and `wrapSQLFunctionContext` (`plpgsql_runtime.go:22`) puts the outer line first, where PostgreSQL puts the inner first.

**Change** (`executor/error_context.go`). `Context.errContexts` is the stack, an immutable list, so that a
context made for a query inherits it. An entry has `errContext(ctx, err) string`, which works as a callback of PostgreSQL: it gives the line, or turns the
position of the error into one in its query and gives none. The whole stack is rendered where the error is first met, by
`ctx.withErrContext(err)`, before the state which the entries report changes; for an error that has its context this does nothing, so `RAISE;` and
`PG_EXCEPTION_CONTEXT` are right. (Adding a line at each level on the way out would not give a notice its context, nor a handler the outer lines.)
`ctx.inErrContext(entry, run)` pushes an entry for run; `ctx.noticeContext()` is the text for a notice and for `PG_CONTEXT`.
Compile errors of a body point into the statement that has the body as a literal, as `function_parse_error_transpose` does. The entries:

| Level | Lines | Oracle |
|---|---|---|
| PL/pgSQL | `PL/pgSQL function %s line %d at %s`; `… during statement block local variable initialization`; `… while storing call arguments into local variables`; signature by `format_procedure` | pl_exec.c:1243 |
| SPI | `SQL statement "%s"`; `PL/pgSQL assignment "%s"`; `PL/pgSQL expression "%s"` | spi.c `_SPI_error_callback` |
| SQL function | `SQL function "%s" statement %d`, `… during startup`, `… during inlining` | functions.c:1929 |
| Tuple lock waits | `while updating/deleting/locking tuple (%u,%u) in relation "%s"`; `while inserting index tuple …` | lmgr.c:846 |
| COPY | `COPY %s, line %d, column %s: "%s"`; for a trigger's notice `COPY %s, line %d: "%s"`, or without data when it is buffered | copyfromparse.c, `CopyFromErrorCallback` |

- Lock waits: `epqWait` and `waitUnique` take the operation and tuple, as `lockRowsOp.rowWaitTimeoutError` does; `lockWaitTimeoutError` (`context.go:2183`) adds the line. The deadlock error passes the same level.
- COPY converts float8, uuid and domains when it reads the field, not at insert.
- "no partition of relation \"%s\" found for row" (`operators_upsert.go:344`, `copy.go:1038`, `operators_storage.go:3511`): DETAIL `Partition key of the failing row contains (a) = (50).`
  (`ExecBuildSlotPartitionKeyDescription`), omitted without SELECT on the key columns. One helper; document 13 §3 rewrites the routing around it.
- DROP ROLE: walk all owned objects and ACLs (schemas, functions, types, sequences, views, default privileges), as `checkSharedDependencies` does. `DROP ROLE postgres`: 55006 "current user cannot be dropped".
- Types in messages by `format_type_be`, with the schema if not visible: `operator does not exist: public.user_enum ~~ unknown`. In 1310 and 1311 the remote session has `search_path = pg_catalog`. `op_signature_string` belongs in `parsefunc`.
- `GET DIAGNOSTICS … = PG_CONTEXT` and `GET STACKED DIAGNOSTICS` inside nested blocks read the stack.

**Risk.** Many expected files contain texts without context; the diff grows closer to PostgreSQL, but golden files must be regenerated, never edited by hand.
**Removes** 1310, 1311, and the 2 \copy entries.

## 12. Text search

**State.** Done: stages A, B and C: the parser, both types with input, output, send and receive, tsvector with its functions (`to_tsvector` of text, `strip`, `setweight`,
`ts_delete`, `ts_filter`, `||`, `length`, conversions with arrays), tsquery with its functions and operators (`to_tsquery` and the like, `@@`, `&&`, `!!`, `<->`, `@>`, `numnode`, `querytree`).
These operators run as calls of their functions (`parsefunc.TextSearchOperator`), like the one of a user. Open: the dictionary templates synonym, ispell and thesaurus
(using one is an error, 0A000), `to_tsvector` of json, ORDER BY and min/max on both types (they compare the text), btree indexes on it.

- `internal/tsearch` holds the built-in rows (`catalog_*_generated.go`, from the .dat files and snowball_create.pl), which both initdb and the live views read.
- A tsvector or a tsquery is stored as its canonical text, like jsonb, not in PostgreSQL's disk layout. Two equal vectors have the same text.
- `ctx.textSearchConfig` builds a configuration once per statement.
- initdb writes `default_text_search_config` from lc_ctype (`find_matching_ts_config`); C and POSIX give english.
- The configurations of the 29 languages cannot be dropped (0A000): their rows belong to no database. PostgreSQL drops them.

**Size.** The C code is 19.7k lines (tsearch/, utils/adt/ts*.c) without the generated Snowball stemmers (35.3k lines); stop word files 18.7 KB for 15 languages; 147 pg_proc rows, 24 operators.
The upstream entries (465, 468, 474, 477) need stages A–C, about 6k lines of Go by hand.

**The stemmers need no hand port. Tried:** a 150-line translator turns the 30 `stem_UTF_8_*.c` into Go (43k lines, 1.1 MB) on a small runtime that replaces utilities.c. Over 628,894 pairs of language and word, `ts_lexize` of PostgreSQL 18.3 gave the same stem for
all 29 languages, except 25 Nepali words with an *empty* stem, where `dsnowball_lexize` keeps the word (`d->z->l` test, dict_snowball.c:328) — that belongs in the dictionary, not the stemmer.
The words were the stop words of all languages, words from pg_description and these with foreign suffixes: enough to trust the translation, but the fixture of stage C should have real words of each language.

| Stage | Content | Size |
|---|---|---|
| A | Built-in configurations, dictionaries, templates, parser and maps in the live catalog, from the bootstrap data; name lookup by `search_path`; `regconfig`/`regdictionary` input and output; default configuration `english`, also in the written postgresql.conf | M |
| B | `internal/tsearch`: types tsvector and tsquery, input and output (tsvector_parser.c, tsquery.c); default parser (wparser_def.c, a state table, 1:1); `parsetext`; dictionaries simple and synonym; `to_tsvector`, `to_tsquery`, `plainto_`, `phraseto_`, `websearch_to_tsquery`, `length`, `strip`, `setweight`, `@@`, `||`, comparison | L |
| C | Generated stemmers (`scripts/gen-snowball.py`, output in `internal/tsearch/snowball`), snowball dictionary with embedded stop words | M |
| D | `ts_rank*`, `ts_headline`, `ts_debug`, `ts_lexize`, `ts_parse`, `ts_stat`, `tsvector_update_trigger`, json variants, `ts_rewrite`, `ts_delete/filter` | L |
| E | GIN and GiST operator classes, `ts_typanalyze`, `ts_selfuncs`, thesaurus and ispell | L |

Order A, B, C. D and E are not needed by any list; they are ordinary compatibility work, to be scheduled by the owner. The first use of a language builds its tables, not program start.

**Decisions.** `to_tsvector(regconfig, text)` is immutable, the one-argument form stable. In postgres_fdw a
`regconfig` or `regdictionary` constant is shippable if its OID is below FirstNormalObjectId or its object is shippable(`constShippable`); a literal in that argument is a regconfig, not a text. Character classes in the parser use the database's locale (`t_isalpha`); test with C and UTF-8.
**Tests.** regress `tstypes`, `tsearch` (parts), `tsdicts`; the word list above, reduced to 200 words per language, as a fixture.

## 13. Whole rows: the value side

The plan side (when to fetch `ROW(...)`, attribute 0 in `retrieved_attrs`) is document 14. This is what a value needs:

- **Conversion.** The remote sends one text `(…)`. Convert it by the input function of the relation's row type (`record_in`), with the CONTEXT line of `conversion_error_callback`:
  `whole-row reference to foreign table "ftx"` when the attribute is 0, `column "x8" of foreign table "ftx"` otherwise. This part is in `contrib/postgresfdw`; `record_in` is core.
- **Missing row.** `CASE WHEN (r.*)::text IS NOT NULL THEN ROW(...) END` gives NULL, unlike a row of NULLs: `y IS NULL` is true for both, `count(y)` and `y::text` differ. The Datum must keep the difference; NULL is `KindNull`, a row of NULLs the text `(,)`.
- **Equality.** `t = t` of whole rows is `record_eq` (rowtypes.c:1067): two NULL fields are equal, result never NULL. `ROW(a, b) = ROW(c, d)` in the grammar is field by field with NULL (`make_row_comparison_op`).
  goopg uses the second for both. Decide by the syntax: both sides `RowExpr` → by fields, otherwise `record_eq`/`record_cmp`, typed per field. `row(t.*) = t` is false today because texts are compared.
  Done as `RowExpr.Constructor` (planner) and `record_cmp.go` (executor):
  - A record is a text here and does not carry its type. The types of its columns come from the two expressions, through a cast to `record` too. Where they cannot be known (a column of type `record` of a subquery) the old comparison by the look of the text stays.
  - Sort, Gather Merge, Merge Append, IN, ANY and ALL use the same comparison. GROUP BY, DISTINCT, UNION, min and max still use the texts, which is wrong for equal values with different texts (`1.0` and `1.00`) and for the order of text columns that look like numbers.
  - A join on records is a hash or merge join only if all columns have types with one text per value; otherwise a nested loop, where PostgreSQL would hash.
- **Input.** `record_in` applies the length of each column, refuses text after the parenthesis and works for the row type of a table. `ROW(...)::t` coerces column by column (`coerce_record_to_complex`). A literal without a type compared with a record is refused, as `record` has no input.
- `x IS NULL` of a composite value looks at its columns; the columns of a nested record are not looked at.
- `(fc(1)).b` of a composite result fails with "malformed record literal"; it is solved with the types of §2.

**Removes** 1290; with document 14 also the 3 join entries and the modify entry "the columns of a row are fetched".

## 14. pg_stat_get_activity()

`backendActivityRows` (`executor/pgstat_activity.go`) gives the rows of `pg_stat_get_activity` for a pid or all (NULL), and the views pg_stat_activity, pg_stat_ssl and pg_stat_gssapi select from it, as in system_views.sql. As in pgstatfuncs.c, one row for
a pid, none if unknown; for sessions of others `query` is `<insufficient privilege>` and most columns are NULL without pg_read_all_stats. **Removes** 4276 (the statement ends at line 4282).

## 15. Casts made with CREATE CAST

The executor converts values by the names of their types and knows no `pg_cast` rows of
users. The planner therefore decides (`optimizer/usercast.go`):

- `ApplyCast` is `coerce_to_target_type`. It asks `parsefunc.UserCastPathway`, which is
  `find_coercion_pathway` limited to casts of users, and puts the call of the function in
  the place of the `CastExpr`, with the length and the explicit flag if the function
  takes them. The call is inlined like any other. `WITH INOUT` becomes a cast to text and
  one from text. The elements of an array are converted by `CastExpr.Elem`, in which a
  `CaseTestExpr` stands for the element; the fields of a row constructor one by one.
- `WITHOUT FUNCTION` is accepted where the executor has the same value for both types
  (strings, integers, two composite types, two ranges), else 0A000.
- The contexts: `x::t` explicit; columns, variables and results of functions,
  arguments of `EXECUTE` and conditions assignment; arguments of functions and
  operators, `IN`, `CASE`, `COALESCE`, `UNION`, `VALUES` and arrays implicit.
- Statements in a database without such casts pay one check of an empty map per
  expression node. The analyzer leaves operators and conditions to the planner if a cast
  starts at the type of an operand.
- PL/pgSQL evaluates simple expressions without the planner and calls
  `optimizer.ApplyUserCasts` for each node. A whole row is assigned field by field and
  not cast, as `exec_move_row` does.

A view is kept as text. `DROP FUNCTION` plans the views to find those that call the
function, also through a cast or an operator, and refuses or cascades. PostgreSQL's view
goes on to work after `DROP CAST`; goopg's could not be read any more, so `DROP CAST` is
refused with 0A000 while a view uses the cast. Indexes, defaults, generated columns and
CHECK constraints are not searched for functions, and give an error after such a drop.

## 16. Order and dependencies

The waves are those of document 15 §5. Within a wave the tasks are done in the order given.

| Wave | Tasks | Why there |
|---|---|---|
| before | merge `after-embd-pfdw` (P14-0) | changes the types that select an overload |
| 1 | P15-0, P15-3, P15-4a | wrong data; none needs the resolver |
| 2 | P15-1a, P15-1b, P15-2, P15-4b, P15-4c, P15-8 | P15-8d (reg* input with the shippability rule) must land before P15-6a folds the first reg* constant |
| 3 | P15-5, P15-6a, P15-6b, P15-7a, P15-7b, P15-12 | P15-12 needs the record text of P15-8c; P18-9 in wave 4 needs P15-12 |
| 4 | P15-9, P15-10, P15-11, P15-13 | |
| 5 | P15-14, P15-15, P15-16 | |

P15-17 is not part of this work (document 15 §1).
Total about 13–16k lines by hand, of these 6k text search, plus 43k generated.

## Tasks

| Id | Task | Depends on | Size | Files | Verified by | Removes |
|---|---|---|---|---|---|---|
| P15-0 | **First.** Interrupted lock waits: a) ON CONFLICT (one line), b) the other sites | — | S + S | `executor/operators_upsert.go`; b: `operators_storage.go`, `operators_lockrows.go` | new two-session test: action × interruption × commit/rollback, `count(*)` per key; b: isolation tests | — (corrupt data) |
| P15-1a | Move `rexpr` to `internal/rexpr` | merge | S | `contrib/postgresfdw/rexpr/*`, `contrib/postgresfdw/*.go` (imports), `postmaster/param_deduce.go` | package tests; an import test: no core package imports `contrib/postgresfdw` | coupling violation |
| P15-1b | Split off `internal/parser/parsefunc`; selection over types; adapters instead of the `ResolveOperator` hook | P15-1a | L | `rexpr/{syscat,lookup,format,coerce,operator,resolve,node}.go`, `optimizer/operator_call.go`, `postmaster/operator_params.go`, `catalog` (`AttTypmodForOID`) | package tests; `quals.out`, `params.out` unchanged; import test: `parsefunc` imports only `catalog`, `parser` | – |
| P15-2 | Static function resolution: a) names in the grammar, b) resolver, comparison run, c) switch, OID in the executor, `search_path` of atomic bodies | P15-1b | L | `grammar/pg_grammar.y`, `parsefunc`, `optimizer/planner.go`, `routine_call.go`, `analyzer.go`, `executor/plpgsql_runtime.go`, `catalog/routines.go` | §2 cases against PostgreSQL; regress polymorphism, plpgsql, rangefuncs | quals `f_ext(1) = c1` |
| P15-3 | Report swallowed errors; the guard; lazy COALESCE; EXISTS | — (UPDATE FROM/USING: document 13) | M | `executor/operators_{merge,generated,join_agg,fk}.go`, `copy.go`, `partial_index_maintain.go`, `pgindex_exprkey.go` | one case per row of the table in §3; the guard | — (wrong data) |
| P15-4a | Domains in DML: checks of base domains, exact IN, errors in checks reported | — | M | `executor/operators_fk.go`, `catalog` | INSERT, UPDATE, COPY × CHECK, NOT NULL, base domain | — (wrong data) |
| P15-4b | `CoerceToDomain` for casts, arguments and results; the check in text input | P15-2 | L | `optimizer`, `executor/expr.go`, `executor/plpgsql_runtime.go` | path × constraint matrix; regress domain | — (wrong data) |
| P15-4c | Error fields schema, table, column, data type, constraint | — | S | `executor/expr.go` (`ExecError`), `postmaster` | `\errverbose` of 23502, 23503, 23505, 23514 against PostgreSQL | — |
| P15-5 | Assignment coercion at parse analysis, its messages, FROM name errors; the row check of domains goes; what a shared plan may hold: IntervalStyle in input and key, no storing with `'now'` | P15-1b, P15-4b | M | `optimizer/planner.go`, new `assign.go`, `postmaster/dispatch.go` (key), `utils/adt/datetime` | regress insert, update; modify test; one text in two sessions with other DateStyle, TimeZone, IntervalStyle; `'now'` repeated | modify: 4 "converted when assigned", 4 "other words" |
| P15-6a | One simplifier in the core, without parameters | P15-1b, P15-5, **P15-8d** | L | `optimizer/foldconst.go` → `simplify.go`, `executor/fold_func.go` | `quals.out`; TPC row and plan gates | quals 8; constants in `declined` |
| P15-6b | Bound parameters, after which `boundParams` and the folding in `rexpr` are removed; exempt class; `choose_custom_plan` with counters; Parse and Describe without a plan | P15-6a | L | `postmaster/{dispatch,dispatch_extended,extended,conn_tx,plancache}.go`, `optimizer`, `postgresfdw/plan.go`, `rexpr/simplify.go` | `params.out`; the three statements of §7 under both forced modes; counters after 7 executions; pgbench in three modes | 1193, 1196–1201; scan 2, modify 1, join 3 |
| P15-7a | Inline scalar functions; plans with an inlined body are private | P15-2, P15-6a | M | new `optimizer/inline_function.go`, `postmaster/plancache.go` and its users, `executor/plpgsql_runtime.go` | two-role test and each refusal of §6; TPC gates | join 4, upper 18 |
| P15-7b | Inline set-returning functions | P15-7a | M | the same, `optimizer/planner.go` | the same, for its own refusals | – |
| P15-8 | `OutputText`: a) function and wire, b) other boundaries, c) canonical arrays and records, reg*, d) reg* input, with the shippability of reg* constants | P15-1b for d | L | `executor/{expr,datum,copy_text,codec_array}.go`, `postmaster/dispatch.go`, `utils/adt/datetime`, `postgresfdw/foreignexpr.go` | matrix; benchmark of a wide scan before and after | scan 1 (IntervalStyle), modify 1 (extra_float_digits) |
| P15-9 | Functions by `oprcode`/`castfunc`; make_interval, OVERLAPS, jsonb_typeof, inet, array `=`, point; formatting.c input | make_interval: P15-2 | L | `executor/builtin_*.go`, `grammar`, new `utils/adt/formatting` | quals test; regress inet, point, horology (parts) | quals: 7 "not accepted" (trim by merge), 3 "another error" |
| P15-10 | `USING` and sorting by a user's operator class; qualified class in CREATE INDEX | user comparison function: P15-2 | M | `optimizer/{sort_using,plan}.go`, `executor/operators_join_agg.go`, `catalog`, `postgresfdw` deparse | loopback and remote scripts; EXPLAIN; view definition | 1014, 1018, 1035, 1037, 1041, 1054 |
| P15-11 | Error context stack: a) PL/pgSQL, SPI, SQL functions, b) lock waits, c) COPY, d) partition DETAIL, DROP ROLE, type names | c: P15-8d for column text | L | `executor/{plpgsql_runtime,context,copy}.go`, `operators_{storage,upsert}.go`, `unique_insert.go` | texts against PostgreSQL; isolation lock timeout | 1310, 1311; modify 2 (\copy) |
| P15-12 | Whole-row values: record_in, CONTEXT, `record_eq`/`record_cmp` | P15-8c; plan side: document 14 | M | `executor/expr.go`, `contrib/postgresfdw` | regress rowtypes; §13 cases | 1290; with 14: join 3, modify 1 |
| P15-13 | pg_stat_get_activity | — | S | `catalog/builtin_srf_columns.go`, `optimizer/planner_builtin_srf.go`, `initdb/pg_stat_activity_view.go` | view and function agree; upstream script | 4276 |
| P15-14 | Text search stage A: catalog, regconfig, default configuration | P15-8d | M | `initdb`, `catalog/sys_pg_ts_*.go`, `executor` | `\dF`, `\dFd` as in PostgreSQL | done |
| P15-15 | Stage B: types, parser, simple dictionary, functions, `@@` | P15-14, P15-1b | L | new `internal/tsearch` | regress tstypes, tsearch (parts) | 465, 468, 474, 477; done |
| P15-16 | Stage C: generated stemmers, stop words | P15-15 | M | `scripts/gen-snowball.py`, `internal/tsearch/snowball` | word fixture for 29 languages | the same, for `english`; done |
| P15-17 | Remaining built-ins, by family; text search D and E | P15-9, P15-15 | L each | — | regress per family | none |
| P15-18 | Values of generated columns, columns of a domain over an array, enum values in DML | P15-3 | M | `executor/{operators_generated,enumcols,expr,domain_check}.go`, `catalog`, `optimizer/foreignvirtual.go` | generated columns × statement, 237 expressions and enum conditions against PostgreSQL | — (wrong data) |
| P15-19 | Silent wrong results of the evaluator: bounds of ranges, DISTINCT in array_agg/string_agg, -0, ceil/floor/trunc of numeric, precision of numeric sqrt/exp/ln/log/power, enum literals of PL/pgSQL | P15-18 | M | `executor/{numeric_math,rounding,float_math,range_ops,operators_join_agg}.go`, `optimizer/{numeric_math,range_ops}.go` | values against PostgreSQL | — (wrong data) |
| P15-20 | Mathematical functions: the overload is chosen as in func_select_candidate, so `round(integer)` is double precision; the missing ones (div, cbrt, trigonometry, width_bucket over numbers, …); glibc's last digit (`internal/libm`; not for erf, erfc, gamma, lgamma); floats and `$n` in PL/pgSQL expressions. Left: width_bucket(anycompatible, array), the operators `@`, `\|/`, `\|\|/`, extra_float_digits | P15-19 | M | `optimizer/mathcall.go`, `executor/{mathfuncs,float_math,plpgsql_runtime}.go`, `internal/libm` | every function × argument type against PostgreSQL | — (wrong data) |

Note: the upstream script makes `custom_search` as a copy of `pg_catalog.english`, and the visible values (`'00642':1`) are numbers, which `english` maps to `simple`. Stage B thus should suffice for the
listed output; stage C is still needed, as the words of `english` would be wrong without it, so do not ship B alone: until C, `english` must fail for word tokens with 0A000, never answer unstemmed.

Many upstream entries also carry the reason `output` (document 14); "removes" then means that the reason given here disappears.
