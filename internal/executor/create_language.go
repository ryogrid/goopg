package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// execCreateLanguage is CREATE [OR REPLACE] [TRUSTED] [PROCEDURAL] LANGUAGE
// (proclang.c CreateProceduralLanguage). With no HANDLER clause, PG's
// grammar turns the statement into CREATE EXTENSION name (IF NOT EXISTS for
// OR REPLACE), the form that installs a shipped language. With one, a
// superuser registers a pg_language row whose handler returns
// language_handler, whose inline handler takes internal and whose validator
// takes oid. 002_pg_dump creates `pltestlang` this way. M0110-0001c.
func (o *ddlOp) execCreateLanguage(s *parser.CreateLanguageStmt) error {
	if s.Handler == nil {
		return o.execCreateExtension(&parser.CreateExtensionStmt{Name: s.Name, IfNotExists: s.Replace})
	}
	if !o.currentRoleIsSuperuser() {
		return &ExecError{Code: "42501", Pos: s.Pos(),
			Message: "must be superuser to create custom procedural language"}
	}
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return &ExecError{Code: "0A000", Pos: s.Pos(), Message: "CREATE LANGUAGE requires the in-memory catalog"}
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	handler, err := o.languageSupportFunc(*s.Handler, "", "language_handler", s.Pos())
	if err != nil {
		return err
	}
	var inline, validator uint32
	if s.Inline != nil {
		if inline, err = o.languageSupportFunc(*s.Inline, "internal", "", s.Pos()); err != nil {
			return err
		}
	}
	if s.Validator != nil {
		if validator, err = o.languageSupportFunc(*s.Validator, "oid", "", s.Pos()); err != nil {
			return err
		}
	}
	if _, exists := im.LookupUserLanguage(db, s.Name); exists && !s.Replace {
		return &ExecError{Code: "42710", Pos: s.Pos(), Message: fmt.Sprintf("language %q already exists", s.Name)}
	}
	for _, builtin := range []string{"internal", "c", "sql", "plpgsql"} {
		if s.Name == builtin {
			if !s.Replace {
				return &ExecError{Code: "42710", Pos: s.Pos(), Message: fmt.Sprintf("language %q already exists", s.Name)}
			}
			return &ExecError{Code: "0A000", Pos: s.Pos(),
				Message: fmt.Sprintf("replacing the built-in language %q is not supported", s.Name)}
		}
	}
	return writeLanguageRow(o.ctx, im.PutUserLanguage(&catalog.UserLanguage{
		DBOid: db, Name: s.Name, Owner: o.currentDDLOwnerOID(), Trusted: s.Trusted,
		Handler: handler, Inline: inline, Validator: validator,
	}))
}

// dropLanguages is DROP LANGUAGE. No function can be in a language of CREATE
// LANGUAGE, so nothing depends on one.
func (o *ddlOp) dropLanguages(s *parser.DropCompatStmt) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return &ExecError{Code: "0A000", Message: "DROP LANGUAGE requires the in-memory catalog"}
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	for _, n := range s.Names {
		l, ok := im.LookupUserLanguage(db, n.Name)
		switch {
		case ok:
			im.DropUserLanguage(l)
			if err := deleteLanguageRow(o.ctx, l.OID); err != nil {
				return err
			}
		case n.Name == "plpgsql":
			return &ExecError{Code: "2BP01", Message: "cannot drop language plpgsql because extension plpgsql requires it",
				Hint: "You can drop extension plpgsql instead."}
		case catalog.LanguageNameToOID(n.Name) != 0:
			return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop language %s because it is required by the database system", n.Name)}
		case s.IfExists:
			o.ctx.AddNotice(fmt.Sprintf("language %q does not exist, skipping", n.Name))
		default:
			return undefinedObject("language \"%s\" does not exist", n.Name)
		}
	}
	return nil
}

// languageSupportFunc resolves a language support function as
// CreateProceduralLanguage does: LookupFuncName(name, nargs, argtypes) —
// none for the call handler, internal for the inline handler, oid for the
// validator — and, for the call handler, a return type of language_handler
// (42809 otherwise). User functions are tried first, then pg_catalog's
// built-ins. M0110-0001c.
func (o *ddlOp) languageSupportFunc(name parser.ObjectName, argType, wantRet string, pos int) (uint32, error) {
	sig := name.String() + "(" + argType + ")"
	if rs := routineRegistry(o.ctx); rs != nil {
		for _, r := range rs.LookupByName(name, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
			var in []catalog.Type
			for i, t := range r.ArgTypes {
				if i < len(r.ArgModes) && r.ArgModes[i] == "o" {
					continue
				}
				in = append(in, t)
			}
			if argType == "" && len(in) != 0 || argType != "" && (len(in) != 1 || !strings.EqualFold(in[0].Name, argType)) {
				continue
			}
			if wantRet != "" && !strings.EqualFold(r.ReturnType.Name, wantRet) {
				return 0, &ExecError{Code: "42809", Pos: pos,
					Message: fmt.Sprintf("function %s must return type %s", name.String()+"()", wantRet)}
			}
			return r.OID, nil
		}
	}
	if name.Schema == "" || name.Schema == "pg_catalog" {
		var want []uint32
		switch argType {
		case "internal":
			want = []uint32{2281}
		case "oid":
			want = []uint32{26}
		}
		if oid, ok := builtinProcByArgs(strings.ToLower(name.Name), want); ok {
			return oid, nil
		}
		// plpgsql's support functions are installed by initdb's plpgsql
		// extension (OIDs 13624-13626, the handlers the pg_language plpgsql
		// row names), not by pg_proc.dat, so the built-in name table lacks
		// them.
		if p, ok := plpgsqlSupportFuncs[strings.ToLower(name.Name)]; ok && p.arg == argType {
			return p.oid, nil
		}
	}
	return 0, &ExecError{Code: "42883", Pos: pos, Message: fmt.Sprintf("function %s does not exist", sig)}
}

// plpgsqlSupportFuncs are the plpgsql extension's language support
// functions as a PG 18.3 initdb installs them in pg_catalog. M0110-0001c.
var plpgsqlSupportFuncs = map[string]struct {
	oid uint32
	arg string
}{
	"plpgsql_call_handler":   {13624, ""},
	"plpgsql_inline_handler": {13625, "internal"},
	"plpgsql_validator":      {13626, "oid"},
}
