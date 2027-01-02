# pg_views, pg_matviews and information_schema.views (M0150-0075)

Status: done 2026-12-30.

## What PostgreSQL does

`system_views.sql` defines `pg_views` and `pg_matviews` over `pg_class`
(relkind `'v'` and `'m'`), with `pg_get_userbyid(c.relowner)` as the owner and
`pg_get_viewdef(c.oid)` as the definition; `pg_matviews` adds the tablespace
name, `relhasindex` and `relispopulated`. `information_schema.sql` defines
`information_schema.views` over relkind `'v'`, leaving out other sessions'
temporary schemas:

- `view_definition` is `pg_get_viewdef(c.oid)` when the current user has
  `pg_has_role(c.relowner, 'USAGE')`, NULL otherwise;
- `check_option` is `CASCADED` / `LOCAL` / `NONE` from the `check_option`
  reloption;
- `is_updatable` is YES when `pg_relation_is_updatable(c.oid, false)` has both
  the UPDATE and DELETE bits (`& 20 = 20`), `is_insertable_into` when it has
  the INSERT bit (`& 8`);
- the `is_trigger_*` columns are YES when the view has a row-level INSTEAD OF
  trigger for that event (`tgtype & 81 = 81` for UPDATE, and so on).

`pg_relation_is_updatable` is `relation_is_updatable` in `rewriteHandler.c`. A
table supports every event. Otherwise:

- each unconditional DO INSTEAD rule adds its event;
- a foreign table supports what its FDW reports;
- an automatically updatable view (`view_query_is_auto_updatable` with
  `check_cols` false) supports DELETE, plus INSERT and UPDATE when it has at
  least one updatable column. The base relation must allow the same events;
  that is checked recursively, limited to the base columns behind the view's
  updatable columns, and an empty set means all columns.

## What goopg does

- `internal/initdb/view_catalog_views.go` registers the three relations as
  virtual tables. Their rows depend on the connecting database and on the
  executor's `pg_get_viewdef`, so `valuesOp.Open`
  (`internal/executor/operators.go`) builds them per session through
  `viewCatalogViewRows` (`internal/executor/view_catalog_views.go`). This is
  the same split that `pg_sequences` uses.
- `catalog.(*InMemory).ViewRelations` lists one database's views and
  materialized views. `catalog.SeedSystemViews` lists the 145 initdb views (80
  in pg\_catalog, 65 in information\_schema) from the seeded PG 18.3 pg\_class
  rows.
- `viewDefinitionText` holds the body of `pg_get_viewdef`, so the builtin and
  the views print the same text.
- `optimizer.RelationIsUpdatable` ports `relation_is_updatable` with
  `include_triggers` false. It reuses the view-DML analysis (`viewLevelOf`,
  `view_query_is_auto_updatable`), called with DELETE so that the column check
  is skipped as `check_cols` false does.

## Differences that remain (deferred, in the ledger)

- ~~The initdb system views are listed with a NULL definition.~~ Resolved by
  M0110-0001k (2027-01-02): `internal/catalog/system_viewdefs.json` holds PG
  18.3's `pg_get_viewdef(oid, false)` / `(oid, true)` of the 145 views,
  recorded by `scripts/capture-system-viewdefs.sh` from a scratch PG 18.3
  cluster; `pg_get_viewdef`, `pg_views` and `information_schema.views` return
  them (`catalog.SystemViewDef`). The text was captured under the default
  search\_path, and `pg_get_viewdef(oid, wrap_column)` returns the pretty text
  without re-wrapping. Regress rules 2104 → 673.
- The information\_schema columns are text, not the `sql_identifier`,
  `character_data` and `yes_or_no` domains, matching goopg's other
  information\_schema virtual tables.
- `information_schema.views` does not apply PG's privilege filter
  (`pg_has_role` OR `has_table_privilege` OR `has_any_column_privilege`), so a
  role sees views it has no rights on. Privilege defects are recorded, not
  worked.
- The builtin `pg_relation_is_updatable` / `pg_column_is_updatable` are still
  not callable from SQL.
- A foreign table is reported as supporting every event: postgres\_fdw's
  `updatable` option is not consulted.

## Tests

- `TestPort_ViewCatalogViews` (`internal/testport/view_catalog_views_test.go`)
  covers:
  - definitions and owners;
  - matview tablespace, `hasindexes` and `ispopulated`;
  - the check option;
  - updatability: a simple view, a view without updatable columns, INSTEAD
    rules, a join, and a view over a view;
  - INSTEAD OF triggers;
  - the system views;
  - per-database scoping.
- Regress mismatch lines on this change compared with a HEAD build: collate
  90→76, create\_view 350→346, rangefuncs 201→160, updatable\_views 686→566,
  xml 1030→1028, rules unchanged. No case gained a line.
