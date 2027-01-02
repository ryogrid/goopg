package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/tsearch"
)

// The statements on text search dictionaries and configurations: a port of
// tsearchcmds.c. There is no CREATE TEXT SEARCH PARSER or TEMPLATE, because both load C
// functions.

const (
	tsDictKind   = "text search dictionary"
	tsConfigKind = "text search configuration"
)

func lookupTSDict(ctx *Context, name parser.ObjectName) (*catalog.UserTSDict, error) {
	oid, err := lookupTextSearch(ctx, "regdictionary", objectNameParts(name), 0, false)
	if err != nil {
		return nil, err
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	return im.TSDictByOID(oid, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)), nil
}

func lookupTSConfig(ctx *Context, name parser.ObjectName) (*catalog.UserTSConfig, error) {
	oid, err := lookupTextSearch(ctx, "regconfig", objectNameParts(name), 0, false)
	if err != nil {
		return nil, err
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	return im.TSConfigByOID(oid, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)), nil
}

func objectNameParts(n parser.ObjectName) []string {
	if n.Schema == "" {
		return []string{n.Name}
	}
	return []string{n.Schema, n.Name}
}

// lookupTSBuiltin finds a parser or a template. All of them are in pg_catalog.
func lookupTSBuiltin[T any](ctx *Context, kind string, name parser.ObjectName, find func(name string) (T, bool)) (row T, err error) {
	if name.Schema != "" {
		if ctx.Catalog.SchemaOID(name.Schema, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) == 0 {
			return row, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", name.Schema)}
		}
		if err := checkSchemaUsage(ctx, name.Schema, 0); err != nil {
			return row, err
		}
	}
	if name.Schema == "" || name.Schema == "pg_catalog" {
		if found, ok := find(name.Name); ok {
			return found, nil
		}
	}
	return row, &ExecError{Code: "42704", Message: fmt.Sprintf("text search %s \"%s\" does not exist", kind, name)}
}

func duplicateTSObject(kind, name, schema string) error {
	return duplicateObject("%s \"%s\" already exists in schema \"%s\"", kind, name, schema)
}

// createTSDict is DefineTSDictionary.
func (o *ddlOp) createTSDict(im *catalog.InMemory, s *parser.CompatNoopStmt) error {
	for _, opt := range s.TSDictOptions {
		if !opt.HasValue {
			return tsOptionNeedsValue(opt.Key)
		}
	}
	if s.TSDictTemplate.Name == "" {
		return &ExecError{Code: "42P17", Message: "text search template is required"}
	}
	tmpl, err := lookupTSTemplate(o.ctx, s.TSDictTemplate)
	if err != nil {
		return err
	}
	if tmpl.Init == 0 && len(s.TSDictOptions) > 0 {
		// verify_dictoptions: a template without an init method takes none.
		return &ExecError{Code: "22023", Message: fmt.Sprintf("text search template \"%s\" does not accept options", s.TSDictTemplate.Name)}
	}
	if err := verifyTSDictOptions(tmpl, s.TSDictOptions); err != nil {
		return err
	}
	schema, err := o.tsCreationSchema(s.ObjName)
	if err != nil {
		return err
	}
	d := &catalog.UserTSDict{Name: s.ObjName.Name, Owner: o.currentDDLOwnerOID(), Template: tmpl.OID,
		InitOption: catalog.SerializeTSDictOptions(s.TSDictOptions)}
	if _, err := im.CreateTSDict(d, schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); err != nil {
		ns := im.SchemaOID(schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
		return uniqueCatalogViolation("pg_ts_dict", "pg_ts_dict_dictname_index", "dictname, dictnamespace", s.ObjName.Name, ns)
	}
	return upsertTSDictCatalogRow(o.ctx, d)
}

// tsOptionNeedsValue is defGetString's error.
func tsOptionNeedsValue(key string) error {
	return &ExecError{Code: "42601", Message: key + " requires a parameter"}
}

// uniqueCatalogViolation is what the unique index of a system catalog reports.
func uniqueCatalogViolation(table, index, columns, name string, ns uint32) error {
	return &ExecError{Code: "23505", Message: fmt.Sprintf("duplicate key value violates unique constraint \"%s\"", index),
		Detail:      fmt.Sprintf("Key (%s)=(%s, %d) already exists.", columns, name, ns),
		ErrorObject: ErrorObject{Schema: "pg_catalog", Table: table, Constraint: index}}
}

func (o *ddlOp) tsCreationSchema(name parser.ObjectName) (string, error) {
	if _, err := o.typeCreationNamespace(name); err != nil {
		return "", err
	}
	if name.Schema == "" {
		return currentWritableSchema(o.ctx), nil
	}
	return name.Schema, nil
}

// createTSConfig is DefineTSConfiguration.
func (o *ddlOp) createTSConfig(im *catalog.InMemory, s *parser.CompatNoopStmt) error {
	for _, opt := range s.TSDictOptions {
		if opt.Key == "parser" || opt.Key == "copy" {
			return tsOptionNeedsValue(opt.Key)
		}
		return &ExecError{Code: "42601", Message: fmt.Sprintf("text search configuration parameter \"%s\" not recognized", opt.Key)}
	}
	if s.TSConfigParser.Name != "" && s.TSConfigCopySource.Name != "" {
		return &ExecError{Code: "42601", Message: "cannot specify both PARSER and COPY options"}
	}
	cfg := &catalog.UserTSConfig{Name: s.ObjName.Name, Owner: o.currentDDLOwnerOID()}
	switch {
	case s.TSConfigCopySource.Name != "":
		source, err := lookupTSConfig(o.ctx, s.TSConfigCopySource)
		if err != nil {
			return err
		}
		cfg.Parser, cfg.Mappings = source.Parser, slices.Clone(source.Mappings)
	case s.TSConfigParser.Name != "":
		oid, _, _, err := lookupTSParser(o.ctx, s.TSConfigParser)
		if err != nil {
			return err
		}
		cfg.Parser = oid
	default:
		return &ExecError{Code: "42P17", Message: "text search parser is required"}
	}
	schema, err := o.tsCreationSchema(s.ObjName)
	if err != nil {
		return err
	}
	if _, err := im.CreateTSConfig(cfg, schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); err != nil {
		ns := im.SchemaOID(schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
		return uniqueCatalogViolation("pg_ts_config", "pg_ts_config_cfgname_index", "cfgname, cfgnamespace", s.ObjName.Name, ns)
	}
	return upsertTSConfigCatalogRow(o.ctx, cfg)
}

// tsObjectOfInitdb refuses to change an object that initdb made. PostgreSQL pins only
// "simple", but the others have no rows of their own in goopg's registry.
func tsObjectOfInitdb(kind, name string, oid uint32) error {
	if oid >= catalog.FirstUserOID {
		return nil
	}
	return &ExecError{Code: "0A000", Message: fmt.Sprintf("changing the %s \"%s\" of the system is not supported", kind, name),
		Hint: "Create a copy of it."}
}

func (o *ddlOp) execAlterTSDict(s *parser.AlterTSDictStmt) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return &ExecError{Code: "XX000", Message: "ALTER TEXT SEARCH DICTIONARY requires InMemory catalog"}
	}
	d, err := lookupTSDict(o.ctx, s.DictName)
	if err != nil {
		return err
	}
	if err := tsObjectOfInitdb(tsDictKind, d.Name, d.OID); err != nil {
		return err
	}
	newName, newSchema, newNamespace, newOwner, err := o.alteredTSObject(im, d.Name, d.NamespaceOID, d.Owner, s.NewName, s.NewSchema, s.NewOwner)
	if err != nil {
		return err
	}
	options := d.InitOption
	if s.Action == "options" {
		// AlterTSDictionary: an option takes the place of the old one, and one without a
		// value only removes it.
		opts := catalog.DeserializeTSDictOptions(d.InitOption)
		for _, opt := range s.Options {
			opts = slices.DeleteFunc(opts, func(old parser.TSDictOption) bool { return old.Key == opt.Key })
			if opt.HasValue {
				opts = append(opts, opt)
			}
		}
		tmpl, _ := tsTemplateOf(o.ctx, d.Template)
		if err := verifyTSDictOptions(tmpl, opts); err != nil {
			return err
		}
		options = catalog.SerializeTSDictOptions(opts)
	}
	err = im.ChangeTSDict(d, func(d *catalog.UserTSDict) {
		d.Name, d.NamespaceOID, d.Owner, d.InitOption = newName, newNamespace, newOwner, options
	})
	if err != nil {
		return duplicateTSObject(tsDictKind, newName, newSchema)
	}
	return upsertTSDictCatalogRow(o.ctx, d)
}

// alteredTSObject applies RENAME TO, SET SCHEMA and OWNER TO, of which a statement has at
// most one.
func (o *ddlOp) alteredTSObject(im *catalog.InMemory, name string, ns, owner uint32, toName, toSchema, toOwner string) (string, string, uint32, uint32, error) {
	schema := im.SchemaNameForOID(ns)
	if toName != "" {
		name = toName
	}
	if toSchema != "" {
		schema = toSchema
		if ns = im.SchemaOID(cmpSchema(toSchema), catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); ns == 0 {
			return "", "", 0, 0, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", toSchema)}
		}
	}
	if toOwner != "" {
		var err error
		if owner, err = o.resolveNewOwnerOID(toOwner, 0); err != nil {
			return "", "", 0, 0, err
		}
	}
	return name, schema, ns, owner, nil
}

func (o *ddlOp) execAlterTSConfig(s *parser.AlterTSConfigStmt) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return &ExecError{Code: "XX000", Message: "ALTER TEXT SEARCH CONFIGURATION requires InMemory catalog"}
	}
	cfg, err := lookupTSConfig(o.ctx, s.ConfigName)
	if err != nil {
		return err
	}
	if err := tsObjectOfInitdb(tsConfigKind, cfg.Name, cfg.OID); err != nil {
		return err
	}
	newName, newSchema, newNamespace, newOwner, err := o.alteredTSObject(im, cfg.Name, cfg.NamespaceOID, cfg.Owner, s.NewName, s.NewSchema, s.NewOwner)
	if err != nil {
		return err
	}
	mappings, err := o.alteredTSMappings(cfg, s)
	if err != nil {
		return err
	}
	err = im.ChangeTSConfig(cfg, func(cfg *catalog.UserTSConfig) {
		cfg.Name, cfg.NamespaceOID, cfg.Owner, cfg.Mappings = newName, newNamespace, newOwner, mappings
	})
	if err != nil {
		return duplicateTSObject(tsConfigKind, newName, newSchema)
	}
	return upsertTSConfigCatalogRow(o.ctx, cfg)
}

// alteredTSMappings is MakeConfigurationMapping and DropConfigurationMapping. The result
// is a new list.
func (o *ddlOp) alteredTSMappings(cfg *catalog.UserTSConfig, s *parser.AlterTSConfigStmt) ([]catalog.TSConfigMapping, error) {
	mappings := slices.Clone(cfg.Mappings)
	tokens, err := resolveTSTokenTypes(s.TokenTypes)
	if err != nil {
		return nil, err
	}
	at := func(token string) int {
		return slices.IndexFunc(mappings, func(m catalog.TSConfigMapping) bool { return m.TokenType == token })
	}
	names := s.Dictionaries
	if s.Action == "replacedict" {
		names = []parser.ObjectName{s.OldDict, s.NewDict}
	}
	var dicts []uint32
	for _, name := range names {
		d, err := lookupTSDict(o.ctx, name)
		if err != nil {
			return nil, err
		}
		dicts = append(dicts, d.OID)
	}
	switch s.Action {
	case "dropmapping":
		for _, token := range tokens {
			i := at(token)
			if i >= 0 {
				mappings = slices.Delete(mappings, i, i+1)
				continue
			}
			msg := fmt.Sprintf("mapping for token type \"%s\" does not exist", token)
			if !s.IfExists {
				return nil, &ExecError{Code: "42704", Message: msg}
			}
			o.ctx.AddNotice(msg + ", skipping")
		}
	case "replacedict":
		for i, m := range mappings {
			if len(tokens) > 0 && !slices.Contains(tokens, m.TokenType) {
				continue
			}
			mappings[i].DictOIDs = slices.Clone(m.DictOIDs)
			for j, dict := range m.DictOIDs {
				if dict == dicts[0] {
					mappings[i].DictOIDs[j] = dicts[1]
				}
			}
		}
	case "addmapping", "altermapping":
		for _, token := range tokens {
			i := at(token)
			switch {
			case i < 0:
				mappings = append(mappings, catalog.TSConfigMapping{TokenType: token, DictOIDs: dicts})
			case s.Action == "altermapping":
				mappings[i].DictOIDs = dicts
			default:
				id, _ := catalog.TSTokenTypeID(token)
				return nil, &ExecError{Code: "23505", Message: `duplicate key value violates unique constraint "pg_ts_config_map_index"`,
					Detail:      fmt.Sprintf("Key (mapcfg, maptokentype, mapseqno)=(%d, %d, 1) already exists.", cfg.OID, id),
					ErrorObject: ErrorObject{Schema: "pg_catalog", Table: "pg_ts_config_map", Constraint: "pg_ts_config_map_index"}}
			}
		}
	}
	return mappings, nil
}

// resolveTSTokenTypes is getTokenTypes: each token once, and only those that the parser
// can return. IF EXISTS does not cover the others.
func resolveTSTokenTypes(tokens []string) ([]string, error) {
	var out []string
	for _, token := range tokens {
		if slices.Contains(out, token) {
			continue
		}
		if _, ok := catalog.TSTokenTypeID(token); !ok {
			return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("token type \"%s\" does not exist", token)}
		}
		out = append(out, token)
	}
	return out, nil
}

// verifyTSDictOptions is verify_dictoptions, which runs the init function of the template:
// of the templates that internal/tsearch does not have only the checks of the options.
func verifyTSDictOptions(tmpl tsearch.TemplateRow, opts []parser.TSDictOption) error {
	spec, ok := tsTemplateOptions[tmpl.Name]
	if !ok {
		_, err := tsearch.NewDictionary(tmpl.Name, tsOptions(opts))
		return tsError(err, 0)
	}
	invalid := func(format string, args ...any) error {
		return &ExecError{Code: "22023", Message: fmt.Sprintf(format, args...)}
	}
	seen := map[string]bool{}
	for _, opt := range opts {
		i := slices.IndexFunc(spec.names, func(n string) bool { return strings.EqualFold(n, opt.Key) })
		if i < 0 || opt.Key != strings.ToLower(opt.Key) {
			return invalid("unrecognized %s parameter: \"%s\"", spec.label, opt.Key)
		}
		if seen[opt.Key] && tmpl.Name != "synonym" {
			return invalid("multiple %s parameters", spec.names[i])
		}
		seen[opt.Key] = true
		switch opt.Key {
		case "casesensitive":
			switch v := strings.ToLower(opt.Value); {
			case v == "true" || v == "false" || v == "on" || v == "off":
			case opt.IsNumeric && (v == "0" || v == "1"):
			default:
				return &ExecError{Code: "42601", Message: opt.Key + " requires a Boolean value"}
			}
		}
	}
	for _, n := range spec.names[:spec.needed] {
		if !seen[strings.ToLower(n)] {
			return invalid("missing %s parameter", n)
		}
	}
	return nil
}

func tsOptions(opts []parser.TSDictOption) (out []tsearch.Option) {
	for _, o := range opts {
		out = append(out, tsearch.Option{Name: o.Key, Value: o.Value, Numeric: o.IsNumeric})
	}
	return out
}

// tsTemplateOptions has the options of the templates, first those that must be given.
var tsTemplateOptions = map[string]struct {
	label  string
	needed int
	names  []string
}{
	"synonym":   {"synonym", 1, []string{"Synonyms", "CaseSensitive"}},
	"ispell":    {"Ispell", 2, []string{"AffFile", "DictFile", "StopWords"}},
	"thesaurus": {"Thesaurus", 2, []string{"DictFile", "Dictionary"}},
}
