package postgresfdw

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
)

// Port of the ANALYZE part of postgres_fdw.c and deparse.c.

// analyzeConnection is the connection for the table's owner, whoever runs
// ANALYZE.
func analyzeConnection(ctx *executor.Context, tbl *catalog.Table) (*RemoteConn, *optimizer.ForeignTable, error) {
	im, ok := executor.UnderlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, nil, internalError("postgres_fdw needs the session's catalog")
	}
	ft, err := optimizer.GetForeignTable(im, tbl)
	if err != nil {
		return nil, nil, execError(err)
	}
	conn, err := GetConnectionFor(ctx, ft.Server.OID, executor.TableOwnerOID(ctx, tbl), false)
	return conn, ft, err
}

// queryOneRow runs a query that returns one row.
func queryOneRow(ctx *executor.Context, conn *RemoteConn, sql string, fields int, name string) (*client.Result, error) {
	res, err := conn.ExecQuery(ctx, sql)
	if err != nil {
		return nil, err
	}
	if res == nil || res.Status != client.TuplesOK {
		return nil, conn.ReportError(res, sql)
	}
	if res.NumRows() != 1 || len(res.Row(0)) != fields {
		return nil, internalError("unexpected result from %s query", name)
	}
	return res, nil
}

// AnalyzeForeignTable is postgresAnalyzeForeignTable.
func (Routine) AnalyzeForeignTable(ctx *executor.Context, tbl *catalog.Table) (executor.AcquireSampleRowsFunc, uint32, error) {
	conn, _, err := analyzeConnection(ctx, tbl)
	if err != nil {
		return nil, 0, err
	}
	res, err := queryOneRow(ctx, conn, DeparseAnalyzeSizeSQL(tbl), 1, "deparseAnalyzeSizeSql")
	if err != nil {
		return nil, 0, err
	}
	pages, _ := strconv.ParseUint(string(res.Value(0, 0)), 10, 64)
	return acquireSampleRows, uint32(pages), nil
}

// analyzeInfo is postgresGetAnalyzeInfoForForeignTable: reltuples, and whether
// TABLESAMPLE can be used.
func analyzeInfo(ctx *executor.Context, conn *RemoteConn, tbl *catalog.Table) (reltuples float64, canTablesample bool, err error) {
	res, err := queryOneRow(ctx, conn, DeparseAnalyzeInfoSQL(tbl), 2, "deparseAnalyzeInfoSql")
	if err != nil {
		return 0, false, err
	}
	reltuples, _ = strconv.ParseFloat(string(res.Value(0, 0)), 64)
	switch string(res.Value(0, 1)) {
	case "r", "m", "p":
		canTablesample = true
	}
	return reltuples, canTablesample, nil
}

// samplingMethods are the values of analyze_sampling except auto.
var samplingMethods = map[string]SamplingMethod{
	"off": SampleOff, "random": SampleRandom, "system": SampleSystem, "bernoulli": SampleBernoulli,
}

// chooseSampling decides how to take a sample of target rows. An explicit
// TABLESAMPLE method is used even if the relation does not support it, since it
// is better to fail then.
func chooseSampling(option string, target int, reltuples float64, canTablesample bool, serverVersion int) (SamplingMethod, float64) {
	// reltuples is 0 or -1 if the table was never vacuumed or analyzed.
	if option == "off" || reltuples <= 0 || float64(target) >= reltuples {
		return SampleOff, -1
	}
	method, ok := samplingMethods[option]
	if !ok {
		method = SampleBernoulli
		if !canTablesample || serverVersion < tablesampleVersion {
			method = SampleRandom
		}
	}
	return method, float64(target) / reltuples
}

// tablesampleVersion is what upstream compares with, although TABLESAMPLE came
// with 9.5, which is 90500.
const tablesampleVersion = 95000

// acquireSampleRows is postgresAcquireSampleRowsFunc.
func acquireSampleRows(ctx *executor.Context, tbl *catalog.Table, sample *executor.SampleReservoir) (float64, error) {
	conn, ft, err := analyzeConnection(ctx, tbl)
	if err != nil {
		return 0, err
	}
	sampling, fetchSize := "auto", defaultFetchSize
	for _, opts := range [][]optimizer.ForeignOption{optimizer.ForeignOptions(ft.Server.Options), ft.Options} {
		for _, o := range opts {
			switch o.Name {
			case "analyze_sampling":
				sampling = o.Value
			case "fetch_size":
				if v, ok := parseInt(o.Value); ok {
					fetchSize = v
				}
			}
		}
	}
	version := conn.ServerVersion()
	if version < tablesampleVersion && (sampling == "system" || sampling == "bernoulli") {
		return 0, &executor.ExecError{Code: "0A000", Message: "remote server does not support TABLESAMPLE feature"}
	}
	method, fraction, reltuples := SampleOff, -1.0, 0.0
	if sampling != "off" {
		var canTablesample bool
		if reltuples, canTablesample, err = analyzeInfo(ctx, conn, tbl); err != nil {
			return 0, err
		}
		method, fraction = chooseSampling(sampling, sample.Target(), reltuples, canTablesample, version)
	}

	stmt := DeparseAnalyzeSQL(tbl, method, fraction)
	cursor := remoteCursor{number: conn.GetCursorNumber()}
	sql := fmt.Sprintf("DECLARE c%d CURSOR FOR %s", cursor.number, stmt.SQL)
	if err := analyzeCommand(ctx, conn, sql); err != nil {
		return 0, err
	}
	conn.addCursor(&cursor)

	input := executor.NewForeignInput(ctx, tbl.Columns)
	attrs := make([]int, len(stmt.RetrievedAttrs))
	for i, attno := range stmt.RetrievedAttrs {
		attrs[i] = slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Ordinal == attno-1 && !c.Dropped })
	}
	fetch := fmt.Sprintf("FETCH %d FROM c%d", fetchSize, cursor.number)
	for {
		if err := stmtContext(ctx).Err(); err != nil {
			return 0, executor.StatementCanceled(err)
		}
		res, err := conn.ExecQuery(ctx, fetch)
		if err != nil {
			return 0, err
		}
		// On error, report the original query, not the FETCH.
		if res == nil || res.Status != client.TuplesOK {
			return 0, conn.ReportError(res, sql)
		}
		n := res.NumRows()
		for i := range n {
			if err := sample.Offer(func() (executor.Row, error) {
				row := make(executor.Row, len(tbl.Columns))
				for j, a := range attrs {
					var err error
					if row[a], err = input.Value(a, res.Value(i, j)); err != nil {
						return nil, executor.WithErrorContext(err, fmt.Sprintf("column \"%s\" of foreign table \"%s\"", tbl.Columns[a].Name, tbl.Name))
					}
				}
				return row, nil
			}); err != nil {
				return 0, err
			}
		}
		if n < fetchSize {
			break
		}
	}
	if err := analyzeCommand(ctx, conn, fmt.Sprintf("CLOSE c%d", cursor.number)); err != nil {
		return 0, err
	}
	conn.removeCursor(&cursor)

	// Without sampling all rows were seen.
	if method == SampleOff {
		return sample.Seen(), nil
	}
	return reltuples, nil
}

func analyzeCommand(ctx *executor.Context, conn *RemoteConn, sql string) error {
	res, err := conn.ExecQuery(ctx, sql)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return conn.ReportError(res, sql)
	}
	return nil
}
