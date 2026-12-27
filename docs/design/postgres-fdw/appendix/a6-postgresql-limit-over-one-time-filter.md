# A defect of PostgreSQL 18.3: LIMIT over a foreign join loses a condition without columns

Found on 2026-12-25 by `TestPort_PostgresFdwRandomChanges` (seed 3263). goopg does
not have the defect. It has not been reported to PostgreSQL, and we have not looked
whether a later version repairs it.

A condition that reads no column of the query level (a parameter, a column of the
query around it) is checked once, in a `Result` with a `One-Time Filter` above the
scan. If the level is a join on one server and has a `LIMIT`, PostgreSQL 18.3 sends
the join with the `LIMIT` and forgets the condition:

```sql
SET plan_cache_mode = force_generic_plan;
PREPARE q(int) AS SELECT id FROM f1 LEFT JOIN f2 USING (id) WHERE $1 = 1 ORDER BY id LIMIT 2;
EXECUTE q(0);      -- two rows instead of none
SELECT o.id FROM o WHERE NOT EXISTS
  (SELECT f1.id FROM f1 LEFT JOIN f2 USING (id) WHERE o.v IS NOT NULL ORDER BY 1 LIMIT 1 OFFSET 1);
                   -- lacks the rows of o with v IS NULL
```

`add_foreign_final_paths` (`contrib/postgres_fdw/postgres_fdw.c`, line 7204) keeps the
`LIMIT` here if the relation has `local_conds`, but a pseudoconstant condition is not
among them. For one foreign table instead of the join the filter stays in the plan.

The random tests report such a statement as a difference in rows; this file tells
that goopg is right then.

Known cases are the seeds 3263 of `TestPort_PostgresFdwRandomChanges` and 6941 of
`TestPort_PostgresFdwRandomLayouts`:

```sql
... AND t4.n NOT IN (SELECT t6.n FROM d t5 RIGHT JOIN d t6 ON t5.k = t6.n
  WHERE t3.v IS NOT NULL ORDER BY 1 LIMIT 4)   -- t3 is of the query around it
```
