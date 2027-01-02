# CREATE TEXT SEARCH PARSER / TEMPLATE (M0110-0001o)

Status: done 2027-01-02. Origin: 002_pg_dump setup (`COMMENT ON TEXT SEARCH
PARSER dump_test.alt_ts_prs1` failed: the parser had never been created).

## PostgreSQL

tsearchcmds.c DefineTSParser / DefineTSTemplate (superuser only): each
option names a support function, resolved by get_ts_parser_func /
get_ts_template_func with fixed argument types and checked for its result
type; start, gettoken, end and lextypes (parser) and lexize (template) are
required; option names are compared as written. The row goes to pg_ts_parser /
pg_ts_template (no owner), with dependencies on the namespace and the
functions; a configuration depends on its parser, a dictionary on its
template. verify_dictoptions refuses options for a template without init.

## goopg

- Parser (hand-written, `internal/parser/textsearch.go`): the options of
  PARSER / TEMPLATE keep the qualified function name (`TSDictOption.Func`).
- Catalog (`internal/catalog/text_search.go`): `UserTSParser` / `UserTSTemplate`
  per database, undo-journaled; the pg_ts_parser / pg_ts_template views list
  the built-in rows then the user's (per connection in `operators.go`).
- Executor (`internal/executor/textsearch_parser_template.go`): the checks
  above, the PG-layout heap rows with both index entries (registered in the
  system-btree split registry), the startup reload
  (`reloadUserTSParsersAndTemplatesFromHeap`), lookups along search_path
  (`lookupTSParser`, `lookupTSTemplate`) used by dictionaries, configurations,
  ts_token_type, COMMENT, DROP and DROP SCHEMA.
- goopg runs only the built-in C functions, so a parser / template behaves as
  the built-in one with the same functions (`catalog.TSParserBehaviour`,
  `TSTemplateBehaviour`: the built-in template under the user's OID and init).

## Left (deferral ledger 2027-01-02)

ALTER TEXT SEARCH PARSER / TEMPLATE RENAME / SET SCHEMA are still no-ops; no
pg_depend rows for the function dependencies; a parser or template made of
functions goopg cannot run is accepted and fails only when used; the reload
reads the connecting default database's heap only, as the dictionaries do.
