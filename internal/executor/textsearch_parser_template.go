package executor

// CREATE TEXT SEARCH PARSER / TEMPLATE (tsearchcmds.c DefineTSParser,
// DefineTSTemplate) and the lookups of parsers and templates by name
// (get_ts_parser_oid, get_ts_template_oid). They were parsed and discarded,
// so 002_pg_dump's `COMMENT ON TEXT SEARCH PARSER dump_test.alt_ts_prs1`
// found nothing. goopg runs only the built-in C functions, so a parser or
// template behaves as the built-in one with the same functions
// (catalog.TSParserBehaviour / TSTemplateBehaviour). M0110-0001o.

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/tsearch"
)

const (
	pgTSParserRelOID            = 3601
	pgTSParserNameNspIndexOID   = 3606
	pgTSParserOidIndexOID       = 3607
	pgTSTemplateRelOID          = 3764
	pgTSTemplateNameNspIndexOID = 3766
	pgTSTemplateOidIndexOID     = 3767
)

// tsSupportFunc is one support function of a parser or template:
// get_ts_parser_func / get_ts_template_func's argument and result types.
type tsSupportFunc struct {
	key  string
	args []string
	ret  string
}

var tsParserFuncs = []tsSupportFunc{
	{"start", []string{"internal", "integer"}, "internal"},
	{"gettoken", []string{"internal", "internal", "internal"}, "internal"},
	{"end", []string{"internal"}, "void"},
	{"headline", []string{"internal", "internal", "tsquery"}, "internal"},
	{"lextypes", []string{"internal"}, "internal"},
}

var tsTemplateFuncs = []tsSupportFunc{
	{"init", []string{"internal"}, "internal"},
	{"lexize", []string{"internal", "internal", "internal", "internal"}, "internal"},
}

// tsSupportFuncs resolves the options of a parser or template to function
// OIDs by key.
func (o *ddlOp) tsSupportFuncs(kind string, funcs []tsSupportFunc, opts []parser.TSDictOption) (map[string]uint32, error) {
	out := map[string]uint32{}
	for _, opt := range opts {
		key := opt.Key // compared as written: a quoted "Init" is not init
		i := slices.IndexFunc(funcs, func(f tsSupportFunc) bool { return f.key == key })
		if i < 0 {
			return nil, &ExecError{Code: "42601", Message: fmt.Sprintf("text search %s parameter \"%s\" not recognized", kind, opt.Key)}
		}
		if !opt.HasValue {
			return nil, tsOptionNeedsValue(opt.Key)
		}
		f := funcs[i]
		name := opt.Func
		if name.Name == "" {
			name = parser.ObjectName{Name: opt.Value}
		}
		r, err := functionNamed(o.ctx, name, f.args...)
		if err != nil {
			return nil, err
		}
		if ret := pgFormatTypeName(r.ReturnType.Name); ret != f.ret && !(f.ret == "integer" && ret == "int4") {
			return nil, &ExecError{Code: "42P17", Message: fmt.Sprintf("function %s(%s) should return type %s", name.String(), strings.Join(f.args, ", "), f.ret)}
		}
		out[key] = r.OID
	}
	return out, nil
}

// createTSParser is DefineTSParser.
func (o *ddlOp) createTSParser(im *catalog.InMemory, s *parser.CompatNoopStmt) error {
	if o.ctx.NonSuperuserRole != "" {
		return insufficientPrivilege("", "must be superuser to create text search parsers")
	}
	schema, err := o.tsCreationSchema(s.ObjName)
	if err != nil {
		return err
	}
	f, err := o.tsSupportFuncs("parser", tsParserFuncs, s.TSDictOptions)
	if err != nil {
		return err
	}
	for _, key := range []string{"start", "gettoken", "end", "lextypes"} {
		if f[key] == 0 {
			return &ExecError{Code: "42P17", Message: fmt.Sprintf("text search parser %s method is required", key)}
		}
	}
	p := &catalog.UserTSParser{Name: s.ObjName.Name, Start: f["start"], Token: f["gettoken"], End: f["end"], Headline: f["headline"], LexType: f["lextypes"]}
	if err := im.CreateTSParser(p, schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); err != nil {
		ns := im.SchemaOID(schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
		return uniqueCatalogViolation("pg_ts_parser", "pg_ts_parser_prsname_index", "prsname, prsnamespace", s.ObjName.Name, ns)
	}
	row := Row{NewIntDatum(int64(p.OID)), NewStringDatum(p.Name), NewIntDatum(int64(p.NamespaceOID)), NewIntDatum(int64(p.Start)),
		NewIntDatum(int64(p.Token)), NewIntDatum(int64(p.End)), NewIntDatum(int64(p.Headline)), NewIntDatum(int64(p.LexType))}
	return o.insertTSObjectRow(pgTSParserRelOID, PGTSParserColumnsPG18(), row, pgTSParserOidIndexOID, pgTSParserNameNspIndexOID, p.OID, p.Name, p.NamespaceOID)
}

// createTSTemplate is DefineTSTemplate.
func (o *ddlOp) createTSTemplate(im *catalog.InMemory, s *parser.CompatNoopStmt) error {
	if o.ctx.NonSuperuserRole != "" {
		return insufficientPrivilege("", "must be superuser to create text search templates")
	}
	schema, err := o.tsCreationSchema(s.ObjName)
	if err != nil {
		return err
	}
	f, err := o.tsSupportFuncs("template", tsTemplateFuncs, s.TSDictOptions)
	if err != nil {
		return err
	}
	if f["lexize"] == 0 {
		return &ExecError{Code: "42P17", Message: "text search template lexize method is required"}
	}
	t := &catalog.UserTSTemplate{Name: s.ObjName.Name, Init: f["init"], Lexize: f["lexize"]}
	if err := im.CreateTSTemplate(t, schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); err != nil {
		ns := im.SchemaOID(schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
		return uniqueCatalogViolation("pg_ts_template", "pg_ts_template_tmplname_index", "tmplname, tmplnamespace", s.ObjName.Name, ns)
	}
	row := Row{NewIntDatum(int64(t.OID)), NewStringDatum(t.Name), NewIntDatum(int64(t.NamespaceOID)), NewIntDatum(int64(t.Init)), NewIntDatum(int64(t.Lexize))}
	return o.insertTSObjectRow(pgTSTemplateRelOID, PGTSTemplateColumnsPG18(), row, pgTSTemplateOidIndexOID, pgTSTemplateNameNspIndexOID, t.OID, t.Name, t.NamespaceOID)
}

// PGTSParserColumnsPG18 and PGTSTemplateColumnsPG18 mirror FormData_pg_ts_parser
// and FormData_pg_ts_template (regproc columns are oids on disk). Exported for
// the initdb reload.
func PGTSParserColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}}, {Name: "prsname", Type: catalog.Type{Name: "name"}},
		{Name: "prsnamespace", Type: catalog.Type{Name: "oid"}}, {Name: "prsstart", Type: catalog.Type{Name: "oid"}},
		{Name: "prstoken", Type: catalog.Type{Name: "oid"}}, {Name: "prsend", Type: catalog.Type{Name: "oid"}},
		{Name: "prsheadline", Type: catalog.Type{Name: "oid"}}, {Name: "prslextype", Type: catalog.Type{Name: "oid"}},
	}
}

func PGTSTemplateColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}}, {Name: "tmplname", Type: catalog.Type{Name: "name"}},
		{Name: "tmplnamespace", Type: catalog.Type{Name: "oid"}}, {Name: "tmplinit", Type: catalog.Type{Name: "oid"}},
		{Name: "tmpllexize", Type: catalog.Type{Name: "oid"}},
	}
}

// insertTSObjectRow writes the catalog row of a new parser or template and
// its two index entries, as CatalogTupleInsert does.
func (o *ddlOp) insertTSObjectRow(relOID uint32, cols []catalog.Column, row Row, oidIndex, nameIndex, oid uint32, name string, ns uint32) error {
	ctx := o.ctx
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: relOID, Fork: storage.MainFork}
	tid, err := writeHeapRowCanonical(ctx, rel, cols, row)
	if err != nil {
		return err
	}
	blk, off := uint32(tid.Block), tid.Offset
	oidKey, nameKey := buildIndexTupleOidKey(blk, off, oid), buildIndexTupleNameOidKey(blk, off, name, ns)
	// The index OIDs are spelled out at each call: the split-key registry's
	// source pin (TestEverySysBtreeInsertPathIndexHasSplitKeyMeta) reads them.
	if relOID == pgTSParserRelOID {
		err = insertCanonicalSysBtreeLeaf(ctx, pgTSParserOidIndexOID, oidKey, cmpKeyUint32)
		if err == nil {
			err = insertCanonicalSysBtreeLeaf(ctx, pgTSParserNameNspIndexOID, nameKey, cmpKeyNameOid)
		}
	} else {
		err = insertCanonicalSysBtreeLeaf(ctx, pgTSTemplateOidIndexOID, oidKey, cmpKeyUint32)
		if err == nil {
			err = insertCanonicalSysBtreeLeaf(ctx, pgTSTemplateNameNspIndexOID, nameKey, cmpKeyNameOid)
		}
	}
	if err != nil {
		return err
	}
	mirrorTSObjectFiles(ctx, relOID, oidIndex, nameIndex)
	return nil
}

// deleteTSObjectRow stamps xmax on the row of a dropped parser or template.
func deleteTSObjectRow(ctx *Context, relOID, oid uint32) {
	if !catalogHeapSyncAvailable(ctx) || ctx.MaterializeWriterXID() != nil {
		return
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: relOID, Fork: storage.MainFork}
	stampCatalogRows(ctx, rel, ctx.Tx.XID, func(data []byte) bool {
		return len(data) >= 4 && binary.LittleEndian.Uint32(data[0:4]) == oid
	})
	if relOID == pgTSParserRelOID {
		mirrorTSObjectFiles(ctx, relOID, pgTSParserOidIndexOID, pgTSParserNameNspIndexOID)
	} else {
		mirrorTSObjectFiles(ctx, relOID, pgTSTemplateOidIndexOID, pgTSTemplateNameNspIndexOID)
	}
}

func mirrorTSObjectFiles(ctx *Context, rels ...uint32) {
	for _, r := range rels {
		_ = mirrorCatalogRelToPostgresDB(ctx, r)
	}
}

// tsLookupSchemas are the schemas a name is looked for in: its own, or
// pg_catalog and then the search path (the implicit pg_catalog first).
func tsLookupSchemas(ctx *Context, name parser.ObjectName) ([]string, error) {
	if name.Schema != "" {
		if ctx.Catalog.SchemaOID(name.Schema, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) == 0 {
			return nil, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", name.Schema)}
		}
		if err := checkSchemaUsage(ctx, name.Schema, 0); err != nil {
			return nil, err
		}
		return []string{name.Schema}, nil
	}
	path := searchPathSchemas(ctx)
	if !slices.Contains(path, "pg_catalog") {
		path = append([]string{"pg_catalog"}, path...)
	}
	return path, nil
}

// lookupTSParser is get_ts_parser_oid: the OID and the built-in parser it
// behaves as (ok false when goopg cannot run its functions).
func lookupTSParser(ctx *Context, name parser.ObjectName) (oid uint32, behaviour tsearch.ParserRow, ok bool, err error) {
	schemas, err := tsLookupSchemas(ctx, name)
	if err != nil {
		return 0, behaviour, false, err
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, sc := range schemas {
		if sc == "pg_catalog" {
			if p, found := catalog.TSParserByName(name.Name); found {
				return p.OID, p, true, nil
			}
			continue
		}
		if im == nil {
			continue
		}
		if p := im.FindTSParser(name.Name, sc, db); p != nil {
			behaviour, ok = im.TSParserBehaviour(p.OID, db)
			return p.OID, behaviour, ok, nil
		}
	}
	return 0, behaviour, false, &ExecError{Code: "42704", Message: fmt.Sprintf("text search parser \"%s\" does not exist", name)}
}

// lookupTSTemplate is get_ts_template_oid; the row is the built-in template
// with the template's own OID and name.
func lookupTSTemplate(ctx *Context, name parser.ObjectName) (tsearch.TemplateRow, error) {
	schemas, err := tsLookupSchemas(ctx, name)
	if err != nil {
		return tsearch.TemplateRow{}, err
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, sc := range schemas {
		if sc == "pg_catalog" {
			if t, found := catalog.TSTemplateByName(name.Name); found {
				return t, nil
			}
			continue
		}
		if im == nil {
			continue
		}
		if t := im.FindTSTemplate(name.Name, sc, db); t != nil {
			if row, ok := im.TSTemplateBehaviour(t.OID, db); ok {
				return row, nil
			}
			return tsearch.TemplateRow{}, &ExecError{Code: "0A000", Message: fmt.Sprintf("text search template \"%s\" calls a lexize function goopg cannot run", name)}
		}
	}
	return tsearch.TemplateRow{}, &ExecError{Code: "42704", Message: fmt.Sprintf("text search template \"%s\" does not exist", name)}
}

// tsTemplateOf is the template of a dictionary, a user's as the built-in one
// it behaves as.
func tsTemplateOf(ctx *Context, oid uint32) (tsearch.TemplateRow, bool) {
	if im, ok := underlyingInMemory(ctx.Catalog); ok && im != nil {
		return im.TSTemplateBehaviour(oid, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	}
	return catalog.TSTemplateByOID(oid)
}
