# pg_get_viewdef after a restart (M0149-0001h1a81b)

Status: done 2026-12-16.

## Problem

After a server restart, `pg_get_viewdef('v')` for `create view v as select
t + 1 as m from tz3` returned `({QUERY :commandType 1 ...})`. That is the
view's pg_rewrite ev_action node tree, not its query. pg_dump of every such
view broke after a restart.

## Cause

At CREATE VIEW, `catalog.Table.ViewDef` holds the captured SQL text, and the
view deparser (`deparseViewDef`) parses it. The catalog reload
(`initdb/catalog_heap_reload.go`, loadViewsFromHeap) rebuilds the view AST
from pg_rewrite.ev_action (`nodes.RebuildViewQuery`) into `tbl.View`. It sets
`ViewDef` to the stored ev_action, which for a canonical rule is the node
tree `({QUERY ...})`. The deparser could not parse that, so pg_get_viewdef
fell back to echoing `ViewDef`, the node tree itself.

## Change

- `viewDefSelect` (viewdef_deparse.go): for a node-tree ViewDef, the
  deparser takes the SELECT from `view.View`, the AST the reload rebuilt;
  otherwise it parses the text as before.
- `pg_get_viewdef` never returns a node-tree ViewDef as text.

The catalog re-sync (`canonicalViewEvAction`) already re-resolves from
`tbl.View`, so it needed no change.

## Verification

- `TestPort_ViewdefSurvivesRestart` (PG 18.3 arm, with a restart on each arm)
  covers:
  - an expression view;
  - a plain projection;
  - grouping and ordering;
  - a column-alias view;
  - DISTINCT;
  - the pretty form and the OID form.

  The output must match before and after the restart, and match PG. It fails
  on HEAD.
- A manual probe with 7 views on a scratch server gave identical output
  before and after a restart.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm.

  Out of the fire set's scope. No regress A/B: the runner never restarts the
  server, and the change fires only on a node-tree ViewDef.

## Left open

- Views outside the deparser's subset print their captured text, before
  and after a restart alike (M0134-0169a, M0148-0001g1). Examples: `select *`,
  a string literal (PG prints `'a'::text`), and an int literal against numeric
  (PG prints `(2)::numeric`).
- pg_views and information_schema.views do not exist (M0150-0075).
