# 20 — Expressions of PL/pgSQL are planned once and kept

- Status: reviewed 2026-12-28 (by reading the code); the findings are incorporated
- Date: 2026-12-28
- Tasks in `TODO-PFDW.md`: P18-179 (step 0), P18-180 (a), P18-181 (b), P18-182 (c), P17-197 (d); uses the cache of P17-196

## 1. What is wrong today

An expression of a PL/pgSQL function is evaluated in one of two ways.

1. `lowerPLpgSQLNode` (`internal/executor/plpgsql_runtime.go`) makes an `optimizer.Expr` of it with rules of its own. They cover literals,
   variables and record fields, operators, casts, function calls, `CASE`, `IN` lists, `ARRAY[]`, `ROW`, subscripts, `IS NULL`,
   `IS DISTINCT FROM` and `EXTRACT`. The analyzer never sees the expression, so the casts that it adds are missing.
2. For what these rules refuse, `evalExprViaSQL` puts the values of the variables as literals into `SELECT e`, and analyzes, plans and runs it
   at each evaluation: about 200 us.

The first way gave wrong values again and again: `timestamptz - timestamp` without the cast, `ARRAY[date, timestamp]`, `justify_days('35 days')`,
`to_jsonb(5) -> 0`, `CASE` over a `date` and a `timestamptz` (P18-172 to P18-178). The second way is right and slow. PostgreSQL has one way:
`exec_eval_expr` plans every expression once, and `exec_eval_simple_expr` evaluates the tree of a simple one again and again.

## 2. The target

Every expression is analyzed and planned as `SELECT e`, once for a session. The interpreter has no rules about types.

### 2.1 Parameters

`bindParamNames` already finds the references to variables with the rules of `plpgsql_post_column_ref`. It gets a second kind of `paramNames` that
returns `$n` in place of a literal. `n` is the slot of the variable plus one, as the `dno` of PostgreSQL. So `ctx.Params` is `frame.values` itself and
`SearchPathCatalog.ParamTypes` is `frame.types`: nothing is copied before an evaluation, and a parameter is read when the expression reads it
(`plpgsql_param_fetch`). Both are set together before each evaluation, since `newSlot` can move the slices, and restored after it.

| Reference | Today | Parameter |
|---|---|---|
| variable | literal | its slot |
| `$2` in the body | replaced by a separate pass, only if the frame has `params` | the slot of that argument; an unknown number is refused. Left alone it would read slot 1 of the frame |
| field of a record | `plVariable.cells` | the slot of the cell |
| field of a variable of a composite type | lowered expression; there are no cells | `($n).f` |
| whole record | `ROW(...)` of literals, without names | `ROW($a, $b, ...)`, and the names of the fields for the analyzer |
| `FOUND`, `TG_*`, `new.tableoid` | a Go field, or lowered | slots. `TG_NAME`, `TG_RELNAME`, `TG_TABLE_NAME` get type `name` (`pl_comp.c`), today `text` |
| variable with `COLLATE` | literal | `$n COLLATE c` |

**Values.** A plan expects the datum that a scan of a column of the type gives. Slots hold other forms today: `time` and `timetz` as a string, bit strings
as text, the columns of `NEW` and `OLD` as the row has them. Literals hide this, because the value is read again. Every write to a slot has to store the
form of the type; this is step 0. Until a type is converted, expressions with parameters of it stay on the old way.

**Records.** Slot and type do not identify a field. `bindRecordRowComposite` uses the slots again by position, so after `SELECT 1 AS a INTO r` and
`SELECT 2 AS b INTO r` a kept `r.a` would return `b`, where PostgreSQL raises `record "r" has no field "a"`. After `r := NULL` the old slot would be
read, where the error is 55000. A record therefore has a shape number that changes with the names, types and number of its fields and with
being null as a whole (`er_tupdesc_id`). An entry keeps the reference and the shape it was bound for, and binds again if the shape differs.

### 2.2 The cache

`SessionPlans` of P17-196 gets a second map, from the key of `sqlFunctionKey` to

```go
type plpgsqlPlans struct {
	block *plpgsql.Block               // the parsed body that the expressions belong to
	exprs map[parser.Expr]*plpgsqlExpr // by the node in the body
	casts map[castKey]*plpgsqlCast     // section 2.5
}

type plpgsqlExpr struct {
	nestedPlan
	params []plpgsqlParam // reference, slot, type and shape of the record
	simple *simpleExpr    // nil if the plan has to be executed
}
```

A `DO` block has a `plpgsqlPlans` of its own, which ends with it. The key of a trigger function has the OID of the trigger, and every key the input collation,
as `compute_function_hashkey`. A function whose key is `""` (arguments of type `record` or a polymorphic type) uses the types of the call.

The call runs `plpgsqlPlans.block`. `plpgsqlBlockCache` cannot be used for this: it is keyed by the text of the body, so two functions with one body replace each
other's nodes. The block belongs to all sessions, and planning may write to a tree, so a copy is planned.

`nestedPlan.plan` decides between a generic and a custom plan as `plancache.c` does; simple expressions need a way that takes the generic plan always, without the five custom
plans before. DDL, statistics, search path and role make a plan invalid, as in P17-196. The check is made at each evaluation. Checking once in a call would be
wrong: a called function, or a rolled back `SET`, can change the path. `nestedPlan.plan` does more than compare (snapshot, settings, a mutex, locks), so simple expressions
get a check of their own. They have no relations, so the lock epoch and statistics do not concern them.

`TimeZone`, `DateStyle` and the like do not make a plan invalid, as in PostgreSQL. Literals must instead be fixed when the plan is made: `'now'::timestamp` needs
`LiteralClock`, as for prepared statements, and a literal read with the `DateStyle` of the session must not be read again later.

A plan made while the session is changing the catalog must not outlive the change. `changingCatalog` is set for the whole of a DDL statement, also `CREATE TABLE AS`, which
may call a function for each row; the plan is then kept for the call of the function instead of being made again each time.

### 2.3 Simple expressions

`exec_is_simple_query`: a `SELECT` with one target and without `FROM`, `WHERE`, aggregates, window functions, set-returning functions, sublinks or any
other clause. The planner of goopg makes a `Project` over `Values` with one empty row of it; its target is kept. Any other shape is not simple.

```go
type simpleExpr struct {
	expr    optimizer.Expr
	typ     catalog.Type
	mutable bool // contain_mutable_functions
}
```

An evaluation does what `exec_eval_simple_expr` does:

1. If the plan is not valid any more, plan again; the entry is not simple while that runs, so an error leaves a sane state.
2. `ctx.takeSnapshot` always, which is `EnsurePortalSnapshotExists`: the expression can be the first thing after a `COMMIT`.
   If `mutable` and the function is volatile: `routineCommandCounterIncrement` and a new snapshot (`snapshotRefresh`); `ctx.Snap` is restored afterwards.
3. Set `ctx.Params` and the types, call `evalExpr`, restore them, also after an error.

`expr_simple_in_use` is needed in PostgreSQL because an `ExprState` holds values while it runs. A kept tree of goopg must never be written, then recursion and errors
need no such mark. That is not so today: `evalTypedStringLit` and `evalIntervalLit` write `CachedTime` and `CacheValid` into their node, which is also a data race between
workers. These fields are filled before the plan is stored. Values that depend on the evaluation are kept in the context by the address of the node (`inListConsts`, `lastInText`,
`inListPlanMeta`); an expression with an `InExpr` starts with these empty. The remaining nodes (patterns, json paths, the compiled forms of `exprnode.go`) are
checked in step (a), with a test that calls a function recursively from inside its own expression, and one that raises an error in it.

### 2.4 Other expressions

They run the kept plan with the same parameters. If the expression has none, the planner is told so (`setup_param_list`), which is not `len(ctx.Params) == 0` any more.

The results of sublinks are kept in the context by the address of the plan (`nonCorrelatedCacheKey`), and a sublink that reads only `$n` counts as not correlated.
With a kept plan, `x := (SELECT max(a) FROM t WHERE b = v)` in a loop would return the first value for ever. Each execution therefore starts with
`InitPlanValues`, the hash tables of sublinks, `subqBudget`, `subqCacheSafe`, `subqCacheScoped`, `inListConsts`, `lastInText` and `inListPlanMeta` set to nil. They are not cleared in place, since an
open portal shares them. One function does this for `sqlBody.plan` too, whose list is shorter today.

A plan that is executed reads its parameters while the function may not change variables, so sharing the slice is safe. This does not hold for a cursor or
a `FOR` loop over a query, whose body assigns to variables between two rows: these copy the values when they open (`copyParamList`).

### 2.5 Assignment

`exec_assign_value` casts the value from the type of the expression to that of the variable, with `coerce_to_target_type` and `COERCION_PLPGSQL`, or by
output and input function if there is no cast. goopg gets the same: `castKey` is source type, source typmod, target type and target typmod, and the entry
holds the planned cast over a `CaseTestExpr`, or says that nothing is to do. It follows the same validity rules as a plan. `RETURN`, default values, `FOR` bounds, arguments of
`RAISE` and conditions go through it. `plpgsqlAssignCoerce`, `assignTyped` and `mayNeedSourceType`, which look at the value to guess its type, go away.

## 3. Errors

Positions, `QUERY` and `CONTEXT` stay as in PostgreSQL. The kept tree has the positions of the text of the expression, so an error while it is evaluated can
be reported as now by `planningError`, without planning again to find a position. The errors of the analyzer now appear for every expression, also in a
branch of `CASE` that is not evaluated (`coalesce(1, 'x')` is refused).

## 4. Steps

| Step | Content | Test |
|---|---|---|
| 0 (P18-179) | every write to a slot stores the form of the type (section 2.1) | `time`, `timetz`, bit strings, floats and trigger rows, written in each way: assignment, `INTO`, `FOR`, argument, default |
| a (P18-180) | parameters in `bindParamNames`, the map in `SessionPlans`, simple expressions; the old way remains for the others | all scripts of `testdata/types` with PL/pgSQL, random functions of `random_functions_test.go`, recursion, error inside an expression, changed record type, DDL and `SET search_path` between two evaluations |
| b (P18-181) | the other expressions, casts of assignments | the same; `SELECT INTO`, arrays, `ANY` |
| c (P18-182) | remove `lowerPLpgSQLNode`, `plpgsql_lowered.go` and `evalExprViaSQL` | the regression tests plpgsql, plpgsql_* and triggers against the base |
| d (P17-197) | statements (`bindStatement`), cursors, foreign tables (P17-197) | remote conditions still get the values, partitions are pruned |

Between the steps a and c the function `lowered` decides: an expression that the new way takes never reaches the old one.

Measured before (c), against the state before (a): a function called once in a session, a loop of 20000 evaluations for five kinds of expression, a trigger on
10000 rows, `pgbench`, and `perf stat` instructions instead of times, since the host is shared.

## 5. Open points

- Domains, polymorphic types and the collation of parameters were not covered by the review; step (a) starts with tests of them.
- A function that is called once pays for a plan instead of a lowering. PostgreSQL pays the same, but its planner is faster. If the measurement shows a loss that
  matters, a shorter way through the planner for `SELECT e` without `FROM` is the answer, not rules of the interpreter.
- Parallel workers call functions too. `SessionPlans` is protected by a mutex, the kept trees are only read.
