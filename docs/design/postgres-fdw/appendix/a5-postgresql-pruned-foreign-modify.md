# A defect of PostgreSQL 18.3: pruned partitions and foreign tables in UPDATE and DELETE

Found on 2026-12-25 by `TestPort_PostgresFdwRandomChanges` (seed 464), which runs
random scripts on goopg and on PostgreSQL. goopg does not have the defect.
It has not been reported to PostgreSQL, and we have not looked whether a later
version repairs it.

## What happens

An `UPDATE`, `DELETE` or `MERGE` of a partitioned table with foreign partitions
can, if the executor prunes a partition before it starts (a generic plan with
`k = $1`, or a stable function in the condition):

1. send the statement of **another partition**. The row is found in the right
   table, then `UPDATE ... WHERE ctid = $1` goes to a table of the same server that
   may have a different row at that place. This changes or deletes wrong rows
   without an error;
2. fail with an error like `relation "w.t2" does not exist`, if that table is on
   another server;
3. crash the backend, and so restart the cluster, if a local partition is pruned
   before a foreign one that is changed directly on its server.

[a5-postgresql-pruned-foreign-modify.sql](a5-postgresql-pruned-foreign-modify.sql)
shows 1 and 3. PostgreSQL 18.3 prints for the first case

```
Update on public.t
  Foreign Update on public.t2 t_1
    Remote SQL: UPDATE public.r1 SET v = $2 WHERE ctid = $1     <- r1 is the table of t1
...
r1|1|two0
r2|2|two
```

and goopg, like a custom plan of PostgreSQL,

```
r1|1|one
r2|2|two0
```

## Why

`ExecInitModifyTable` (`src/backend/executor/nodeModifyTable.c`) leaves the pruned
relations out of `resultRelations` first. It makes shorter copies of
`withCheckOptionLists`, `returningLists`, `updateColnosLists`, `mergeActionLists`
and `mergeJoinConditions` with them, but not of the two fields for foreign tables.
The loop over the relations that are left then reads both with its own counter:

```c
resultRelInfo->ri_usesFdwDirectModify =
    bms_is_member(i, node->fdwDirectModifyPlans);          /* line 4826 */
...
List *fdw_private = (List *) list_nth(node->fdwPrivLists, i);   /* line 4855 */
```

`i` is the number after pruning, while the plan has the numbers before it. So `t2`,
the first relation left, gets the entry of `t1`. In case 3 the bit of the local
partition says that there is no direct change, `BeginForeignModify` is called, and
the list that it reads is empty.

## When it matters

- Only 18: earlier versions do not prune result relations in the executor's start
  (`ExecInitModifyTable` of 17 opens all of them).
- No prepared statement is needed: `UPDATE t SET ... WHERE k = f()` with a stable
  function `f` changes the wrong row, too. Prepared statements switch to a generic
  plan after five executions, if it is not more expensive; the script sets
  `plan_cache_mode = force_generic_plan` to have it at once. `force_custom_plan`
  avoids the case of parameters, but not that of stable functions.
- A sharded table with coordinators that run PostgreSQL 18.3 is exactly this case.

## goopg

goopg keeps the remote statement with the node of the partition, so pruning cannot
shift it. The random test leaves out scripts for which PostgreSQL fails in this way.
