package parser

import (
	"strings"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// FigureIndexColname is parse_target.c FigureIndexColname: the name
// transformIndexStmt gives an expression index column (indexcolname), which
// ChooseIndexColumnNames then uses for the index's attribute names and its
// generated name — `create index on t (abs(b))` is `t_abs_idx`. It returns
// "" where PG's FigureColnameInternal has no name (the caller falls back to
// "expr", ChooseIndexColumnNames' default).
//
// The arms follow FigureColnameInternal over goopg's raw AST; constructs
// goopg parses as a plain function call (coalesce, nullif, greatest, least,
// the SQL value functions) take the FuncCall arm, which names them the
// same way PG's dedicated arms do.
func FigureIndexColname(e Expr) string {
	name, _ := figureColnameInternal(e)
	return name
}

// figureColnameInternal returns the name and PG's strength: 0 no
// information, 1 second-best choice, 2 good choice.
func figureColnameInternal(e Expr) (string, int) {
	switch x := e.(type) {
	case nil:
		return "", 0
	case *ColumnRef:
		if x.Column != "" {
			return x.Column, 2
		}
	case *FieldSelect:
		if x.Field != "" {
			return x.Field, 2
		}
		return figureColnameInternal(x.Arg)
	case *ArraySubscriptExpr:
		// A_Indirection with only subscripts: no field name, so the
		// subscripted expression names the column — `(regexp_matches(s,
		// p))[1]` is regexp_matches, `(array[1,2])[1]` is array.
		return figureColnameInternal(x.Base)
	case *FuncCall:
		if x.Operator != nil || x.Name.Name == JSONIsPredicateFunc && x.SQLSyntax {
			return "", 0 // an OpExpr, or IS JSON: no name
		}
		return x.Name.Name, 2
	case *CastExpr:
		name, strength := figureColnameInternal(x.Operand)
		if strength <= 1 && x.Type.Name != "" {
			// Quoted "char" is the one-byte type, named char; the bare
			// keyword CHAR is SystemTypeName("bpchar"). The grammar folds
			// both into Name "char" and tells them apart only by the bare
			// keyword's implicit length-1 typmod (typmodsFor).
			// A qualified name is never the keyword (M0149-0001h1a37), and the
			// label ignores an array tail (systemTypeColname).
			if elem, _ := trimArrayTail(x.Type.Name); elem == "char" && (x.Type.Schema != "" || len(x.Typmods) == 0) {
				return "char", 1
			}
			return systemTypeColname(x.Type), 1
		}
		return name, strength
	case *CollateExpr:
		return figureColnameInternal(x.Operand)
	case *ExtractExpr:
		return "extract", 2
	case *GroupingCall:
		return "grouping", 2
	case *ExistsExpr:
		return "exists", 2
	case *ArraySubqueryExpr, *ArrayConstructorExpr:
		return "array", 2
	case *SubqueryExpr:
		// EXPR_SUBLINK: the subquery's single target's name.
		if x.Inner != nil && len(x.Inner.Targets) > 0 {
			t := x.Inner.Targets[0]
			if t.Alias != "" {
				return t.Alias, 2
			}
			if name, strength := figureColnameInternal(t.Expr); strength > 0 {
				return name, 2
			}
			return "?column?", 2
		}
	case *CaseExpr:
		name, strength := figureColnameInternal(x.Else)
		if strength <= 1 {
			return "case", 1
		}
		return name, strength
	case *RowExpr:
		return "row", 2
	case *StarExpr:
		if x.Table != "" { // `t.*` as a value
			return x.Table, 2
		}
	}
	return "", 0
}

// systemTypeColname is the last name of a cast's TypeName as PG's grammar
// builds it: the SQL-standard type keywords become SystemTypeName("int4")
// and the like (gram.y Numeric / Character / Bit rules), so `1::integer`
// names its column int4.
func systemTypeColname(t ObjectName) string {
	// FigureColnameInternal takes the type name's last component, which
	// never carries array bounds: `x::int[]` is named int4, `x::date[]`
	// date (M0149-0001h1a78b).
	for strings.HasSuffix(t.Name, "[]") {
		t.Name = strings.TrimSpace(t.Name[:len(t.Name)-2])
	}
	if t.Schema != "" {
		return t.Name
	}
	if i := strings.LastIndexByte(t.Name, '.'); i >= 0 && sqlkeywords.IsBuiltinTypeName(t.Name[i+1:]) {
		return t.Name[i+1:]
	}
	switch t.Name {
	case "int", "integer":
		return "int4"
	case "smallint":
		return "int2"
	case "bigint":
		return "int8"
	case "real":
		return "float4"
	case "float", "double precision":
		return "float8"
	case "decimal", "dec":
		return "numeric"
	case "boolean":
		return "bool"
	case "char", "character", "nchar", "national character":
		return "bpchar"
	case "character varying", "char varying", "national character varying", "nchar varying":
		return "varchar"
	}
	return t.Name
}

// OutputName is the name of the output column t makes (FigureColname).
func OutputName(t ResTarget) string {
	if t.Alias != "" {
		return t.Alias
	}
	if name := FigureIndexColname(t.Expr); name != "" {
		return name
	}
	return "?column?"
}

// SelectListItem returns the select-list expression that an ORDER BY, GROUP BY
// or DISTINCT ON item names by its position or its output name (the special
// cases of findTargetlistEntrySQL92), or e itself. A column of a `*` cannot be
// returned; e is unchanged then too.
func SelectListItem(e Expr, targets []ResTarget) Expr {
	switch x := e.(type) {
	case *IntegerConst:
		for i, t := range targets {
			if isStar(t.Expr) {
				break
			}
			if int64(i)+1 == int64(x.Value) {
				return t.Expr
			}
		}
	case *ColumnRef:
		if x.Schema != "" || x.Table != "" {
			break
		}
		for _, t := range targets {
			if !isStar(t.Expr) && OutputName(t) == x.Column {
				return t.Expr
			}
		}
	}
	return e
}

func isStar(e Expr) bool {
	switch e.(type) {
	case *StarExpr, *IndirectionStar:
		return true
	}
	return false
}
