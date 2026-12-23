package optimizer

import (
	"fmt"
	"os"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// GOOPG_ROUTINE_LOG names a file for the calls where bindRoutineCall and the
// choice by value disagree. It goes away with the latter (doc 11 §2, P15-2c).
var routineLog = os.Getenv("GOOPG_ROUTINE_LOG")

// LogRoutineChoice compares what the call was bound to with the routine chosen
// by value, or the error it raised.
func LogRoutineChoice(where, call, bound string, r *catalog.Routine, err error) {
	if routineLog == "" || bound == "" {
		return
	}
	chosen := "error"
	if err != nil {
		chosen += " " + err.Error()
	} else if r != nil {
		chosen = fmt.Sprintf("%d", r.OID)
	}
	if bound == chosen || strings.HasPrefix(bound, "error") && err != nil {
		return
	}
	if r != nil {
		chosen += " " + r.QualifiedName() + r.Signature()
	}
	f, ferr := os.OpenFile(routineLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\t%s\tbound=%s\tvalue=%s\n", where, call, strings.ReplaceAll(bound, "\n", " "), strings.ReplaceAll(chosen, "\n", " "))
}

func shadowBind(cat catalog.Catalog, rc routineCall, resolve func(parser.Expr) (Expr, error)) string {
	if routineLog == "" {
		return ""
	}
	bc, err := bindRoutineCall(cat, rc, resolve)
	switch {
	case err != nil:
		return "error " + err.Error()
	case bc == nil:
		return ""
	case bc.routine != nil:
		return fmt.Sprintf("%d", bc.routine.OID)
	case bc.cast != "":
		return "cast " + bc.cast
	}
	return "builtin"
}
