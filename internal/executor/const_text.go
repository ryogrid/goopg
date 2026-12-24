package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// EvalConstSQL evaluates a scalar expression of type typ that reads no table and
// returns its text output. Literals are read under in's settings and the result is
// printed under out's, as postgres_fdw prints constants under its own
// DateStyle. A panic counts as an error: the caller then leaves the expression
// alone.
func EvalConstSQL(expr string, typ catalog.Type, in, out *Context) (text string, isNull bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cannot evaluate %s: %v", expr, r)
		}
	}()
	stmts, err := parser.Parse("SELECT " + expr)
	if err != nil {
		return "", false, err
	}
	if len(stmts) != 1 {
		return "", false, fmt.Errorf("not one expression: %s", expr)
	}
	cat := in.Catalog
	if cat == nil {
		cat = catalog.NewInMemory()
	}
	ps := optimizer.DefaultPlannerSettings()
	if in.GetSetting != nil { // the planner reads date and time literals
		ps.TimeZone, _ = in.GetSetting("timezone")
		ps.DateStyle, _ = in.GetSetting("datestyle")
		ps.TimezoneAbbreviations, _ = in.GetSetting("timezone_abbreviations")
		ps.IntervalStyle, _ = in.GetSetting("intervalstyle")
	}
	plan, err := optimizer.PlanWithSettings(stmts[0], cat, ps)
	if err != nil {
		return "", false, err
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return "", false, err
	}
	if err := op.Open(in); err != nil {
		return "", false, err
	}
	defer op.Close()
	slot, err := op.Next()
	if err != nil {
		return "", false, err
	}
	row := slot.Row()
	if len(row) != 1 {
		return "", false, fmt.Errorf("not one column: %s", expr)
	}
	if row[0].IsNull() {
		return "", true, nil
	}
	return OutputText(out, typ, row[0]), false, nil
}

// ConstContext is a Context for EvalConstSQL: no storage, no snapshot, only
// the catalog and the session's settings.
func ConstContext(cat catalog.Catalog, settings func(string) (string, bool)) *Context {
	return &Context{Catalog: cat, GetSetting: settings, CmdID: storage.InvalidCommandId}
}

// RegConst reads text as a value of the reg* type typ, and writes it as a session does
// whose search_path is pg_catalog.
func RegConst(cat catalog.Catalog, settings func(string) (string, bool), typ, text string) (oid uint32, name string, err error) {
	in := planningContext(cat)
	if settings != nil {
		in.GetSetting = settings
	}
	v, err := regIdentifierInput(NewStringDatum(text), typ, in, 0)
	if err != nil {
		return 0, "", err
	}
	if v.Kind != KindInt {
		return 0, "", fmt.Errorf("%s of %q is not an OID", typ, text)
	}
	out := *in
	out.GetSetting = func(name string) (string, bool) {
		if strings.EqualFold(name, "search_path") {
			return "pg_catalog", true
		}
		return in.GetSetting(name)
	}
	oid = uint32(v.Int)
	if oid == 0 {
		return 0, "-", nil
	}
	return oid, RegOutSession(&out, typ, oid), nil
}

// ColumnTypeIdentity returns the pg_attribute atttypid, atttypmod and
// attcollation of a column; ok is false when the type cannot be named with
// certainty (the row then falls back to text).
func ColumnTypeIdentity(cat catalog.Catalog, tbl *catalog.Table, col catalog.Column) (typeOID uint32, typmod int32, collation uint32, ok bool) {
	row := buildUserPGAttributeRow(cat, tbl, col)
	typeOID = uint32(row[attTypidRowIdx].Int)
	typmod = int32(row[attTypmodRowIdx].Int)
	collation = uint32(row[attCollationRowIdx].Int)
	if (typeOID == catalog.OIDText || typeOID == catalog.OIDArrayText) && catalog.TypeNameToOID(col.Type.Name) == catalog.OIDText && col.Type.Name != "text" {
		return 0, 0, 0, false
	}
	return typeOID, typmod, collation, true
}
