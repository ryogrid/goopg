package postgresfdw

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// importOptions are the options of IMPORT FOREIGN SCHEMA.
type importOptions struct{ collate, defaults, generated, notNull bool }

func parseImportOptions(opts []parser.FDWOptionChange) (importOptions, error) {
	o := importOptions{collate: true, generated: true, notNull: true}
	for _, opt := range opts {
		var dst *bool
		switch opt.Name {
		case "import_collate":
			dst = &o.collate
		case "import_default":
			dst = &o.defaults
		case "import_generated":
			dst = &o.generated
		case "import_not_null":
			dst = &o.notNull
		default:
			return o, &executor.ExecError{Code: "HV00D", Message: fmt.Sprintf("invalid option \"%s\"", opt.Name)}
		}
		v, err := optionBool(opt.Name, opt.Value)
		if err != nil {
			return o, err
		}
		*dst = v
	}
	return o, nil
}

// importQuery is the query for the tables and columns of the remote schema.
// Partitions are left out unless LIMIT TO names them: the partitioned table
// gives access to all the data. With search_path being pg_catalog alone, the
// names of types and functions in other schemas are qualified.
func importQuery(stmt *parser.ImportForeignSchemaStmt, version int, collate bool) string {
	var b strings.Builder
	b.WriteString("SELECT relname, " +
		"  attname, " +
		"  format_type(atttypid, atttypmod), " +
		"  attnotnull, " +
		"  pg_get_expr(adbin, adrelid), ")
	if version >= 120000 {
		b.WriteString("  attgenerated, ")
	} else {
		b.WriteString("  NULL, ")
	}
	if collate {
		b.WriteString("  collname, " +
			"  collnsp.nspname ")
	} else {
		b.WriteString("  NULL, NULL ")
	}
	b.WriteString("FROM pg_class c " +
		"  JOIN pg_namespace n ON " +
		"    relnamespace = n.oid " +
		"  LEFT JOIN pg_attribute a ON " +
		"    attrelid = c.oid AND attnum > 0 " +
		"      AND NOT attisdropped " +
		"  LEFT JOIN pg_attrdef ad ON " +
		"    adrelid = c.oid AND adnum = attnum ")
	if collate {
		b.WriteString("  LEFT JOIN pg_collation coll ON " +
			"    coll.oid = attcollation " +
			"  LEFT JOIN pg_namespace collnsp ON " +
			"    collnsp.oid = collnamespace ")
	}
	b.WriteString("WHERE c.relkind IN ('r','v','f','m','p') " +
		"  AND n.nspname = " + StringLiteral(stmt.RemoteSchema))
	if version >= 100000 && stmt.ListType != parser.ImportLimitTo {
		b.WriteString(" AND NOT c.relispartition ")
	}
	if stmt.ListType != parser.ImportAll {
		b.WriteString(" AND c.relname ")
		if stmt.ListType == parser.ImportExcept {
			b.WriteString("NOT ")
		}
		names := make([]string, len(stmt.Tables))
		for i, t := range stmt.Tables {
			names[i] = StringLiteral(t.Name)
		}
		b.WriteString("IN (" + strings.Join(names, ", ") + ")")
	}
	b.WriteString(" ORDER BY c.relname, a.attnum")
	return b.String()
}

// ImportForeignSchema is postgresImportForeignSchema.
func (Routine) ImportForeignSchema(ctx *executor.Context, stmt *parser.ImportForeignSchemaStmt, srv *catalog.ForeignServer) ([]string, error) {
	opts, err := parseImportOptions(stmt.Options)
	if err != nil {
		return nil, err
	}
	conn, err := GetConnectionFor(ctx, srv.OID, ctx.FdwUserOID("", false), false)
	if err != nil {
		return nil, err
	}
	if conn.ServerVersion() < 90100 {
		opts.collate = false
	}
	query := func(sql string) (*client.Result, error) {
		res, err := conn.ExecQuery(ctx, sql)
		if err == nil && (res == nil || res.Status != client.TuplesOK) {
			err = conn.ReportError(res, sql)
		}
		return res, err
	}
	res, err := query("SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = " + StringLiteral(stmt.RemoteSchema))
	if err != nil {
		return nil, err
	}
	if res.NumRows() != 1 {
		return nil, &executor.ExecError{Code: "HV00Q",
			Message: fmt.Sprintf("schema \"%s\" is not present on foreign server \"%s\"", stmt.RemoteSchema, srv.Name)}
	}
	if res, err = query(importQuery(stmt, conn.ServerVersion(), opts.collate)); err != nil {
		return nil, err
	}
	return importCommands(res, opts, stmt.RemoteSchema, srv.Name), nil
}

// importCommands makes the CREATE FOREIGN TABLE commands from the result of
// importQuery, which is in the order of tables.
func importCommands(res *client.Result, opts importOptions, schema, server string) []string {
	var commands []string
	for i := 0; i < res.NumRows(); {
		table := string(res.Value(i, 0))
		var cols []string
		for ; i < res.NumRows() && string(res.Value(i, 0)) == table; i++ {
			if res.Value(i, 1) != nil { // NULL for a table without columns
				cols = append(cols, "  "+importColumn(res.Row(i), opts))
			}
		}
		commands = append(commands, "CREATE FOREIGN TABLE "+quote(table)+" (\n"+strings.Join(cols, ",\n")+
			"\n) SERVER "+quote(server)+"\nOPTIONS (schema_name "+StringLiteral(schema)+", table_name "+StringLiteral(table)+");")
	}
	return commands
}

// importColumn defines one column. The column_name option keeps the
// association when the column is renamed here.
func importColumn(row [][]byte, opts importOptions) string {
	name, notNull, def, generated := string(row[1]), string(row[3]), row[4], string(row[5])
	s := quote(name) + " " + string(row[2]) + " OPTIONS (column_name " + StringLiteral(name) + ")"
	if opts.collate && row[6] != nil && row[7] != nil {
		s += " COLLATE " + quote(string(row[7])) + "." + quote(string(row[6]))
	}
	if opts.defaults && def != nil && generated == "" {
		s += " DEFAULT " + string(def)
	}
	if opts.generated && generated == "s" {
		s += " GENERATED ALWAYS AS (" + string(def) + ") STORED"
	}
	if opts.notNull && notNull == "t" {
		s += " NOT NULL"
	}
	return s
}

var (
	_ optimizer.FdwPlanRoutine   = Routine{}
	_ executor.FdwImportRoutine  = Routine{}
	_ executor.FdwAnalyzeRoutine = Routine{}
)
