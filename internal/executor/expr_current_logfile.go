package executor

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// currentLogfilesName is LOG_METAINFO_DATAFILE (syslogger.h), the file the
// logging collector keeps in the data directory. Kept here as a literal
// because the executor cannot import internal/postmaster/syslogger.
const currentLogfilesName = "current_logfiles"

// evalPgCurrentLogfile is misc.c pg_current_logfile([text]). It reads
// $PGDATA/current_logfiles and returns the path on the first line, or on
// the line for the requested format (stderr, csvlog or jsonlog). It
// returns NULL when the file is missing (no logging collector) or has no
// such line. Any other format is ERROR 22023. M0095-0004h4.
func evalPgCurrentLogfile(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) > 1 {
		return Datum{}, &ExecError{Code: "42883", Message: "function pg_current_logfile does not exist"}
	}
	logfmt := ""
	if len(x.Args) == 1 {
		d, err := evalExprSlot(x.Args[0], slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		if !d.IsNull() {
			logfmt = d.StringValue()
			switch logfmt {
			case "stderr", "csvlog", "jsonlog":
			default:
				return Datum{}, &ExecError{Code: "22023",
					Message: fmt.Sprintf("log format \"%s\" is not supported", logfmt),
					Hint:    `The supported log formats are "stderr", "csvlog", and "jsonlog".`}
			}
		}
	}
	if ctx == nil || ctx.DataDir == "" {
		return NullDatum, nil
	}
	f, err := os.Open(filepath.Join(ctx.DataDir, currentLogfilesName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return NullDatum, nil
		}
		return Datum{}, &ExecError{Code: "58030",
			Message: fmt.Sprintf("could not read file \"%s\": %v", currentLogfilesName, err)}
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		format, path, ok := strings.Cut(line, " ")
		if !ok {
			return Datum{}, &ExecError{Code: "XX000",
				Message: fmt.Sprintf("missing space character in \"%s\"", currentLogfilesName)}
		}
		if logfmt == "" || logfmt == format {
			return NewStringDatum(path), nil
		}
	}
	return NullDatum, nil
}
