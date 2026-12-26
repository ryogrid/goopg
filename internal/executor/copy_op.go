package executor

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// copyOp is COPY with a file in a function. Outside of functions the server handles
// COPY, which can need the client.
type copyOp struct {
	plan *optimizer.Copy
	n    int64
	done bool
	ctx  *Context
}

func (o *copyOp) Open(ctx *Context) error {
	o.ctx = ctx
	if o.plan.Endpoint == optimizer.CopyEndpointStdin || o.plan.Endpoint == optimizer.CopyEndpointStdout {
		language := "PL/pgSQL"
		if ctx.errContexts != nil {
			if _, ok := ctx.errContexts.errContexter.(*sqlFunctionContext); ok {
				language = "an SQL function"
			}
		}
		// The error is of the function: SPI does not run the statement.
		old := ctx.errContexts
		if old != nil {
			if _, ok := old.errContexter.(*spiContext); ok {
				ctx.errContexts = old.outer
			}
		}
		defer func() { ctx.errContexts = old }()
		return ctx.withErrContext(&ExecError{Code: "0A000", Message: "cannot COPY to/from client in " + language})
	}
	s := &parser.CopyStmt{Endpoint: parser.CopyEndpointFile, Direction: parser.CopyTo}
	if o.plan.Direction == optimizer.CopyFrom {
		s.Direction = parser.CopyFrom
	}
	if o.plan.Endpoint == optimizer.CopyEndpointProgram {
		s.Endpoint = parser.CopyEndpointProgram
	}
	return CheckCopyServerAccess(ctx, s)
}

func (o *copyOp) Next() (TupleSlot, error) {
	if o.done {
		return nil, EOF
	}
	o.done = true
	if err := rejectCopyProgram(o.plan); err != nil {
		return nil, err
	}
	run := RunCopyFromFile
	if o.plan.Direction == optimizer.CopyTo {
		run = RunCopyToFile
	}
	var err error
	if o.n, err = run(o.ctx, o.plan); err != nil {
		return nil, err
	}
	return nil, EOF
}

func (o *copyOp) Close() error { return nil }

func (o *copyOp) Schema() optimizer.Schema { return nil }

// RowsAffected satisfies RowCounter.
func (o *copyOp) RowsAffected() int64 { return o.n }

// openCopyFile opens the file of COPY as the server's user.
func openCopyFile(plan *optimizer.Copy) (*os.File, error) {
	name := plan.Filename
	flags, verb, what := os.O_RDONLY, "reading", "COPY FROM instructs the PostgreSQL server process to read a file."
	if plan.Direction == optimizer.CopyTo {
		if !strings.HasPrefix(name, "/") {
			return nil, &ExecError{Code: "42602", Message: "relative path not allowed for COPY to file"}
		}
		flags, verb, what = os.O_WRONLY|os.O_CREATE|os.O_TRUNC, "writing", "COPY TO instructs the PostgreSQL server process to write a file."
	}
	f, err := os.OpenFile(name, flags, 0o644)
	if err != nil {
		ee := &ExecError{Code: fileErrorCode(err), Message: fmt.Sprintf("could not open file \"%s\" for %s: %s", name, verb, errnoText(err))}
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.EACCES) {
			ee.Hint = what + " You may want a client-side facility such as psql's \\copy."
		}
		return nil, ee
	}
	if st, err := f.Stat(); err == nil && st.IsDir() {
		f.Close()
		return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is a directory", name)}
	}
	return f, nil
}

// errnoText is strerror: Go has its texts with the first letter in lower case.
func errnoText(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err.Error()
	}
	s := errno.Error()
	return strings.ToUpper(s[:1]) + s[1:]
}

// fileErrorCode is errcode_for_file_access.
func fileErrorCode(err error) string {
	var errno syscall.Errno
	errors.As(err, &errno)
	switch errno {
	case syscall.EPERM, syscall.EACCES, syscall.EROFS:
		return "42501"
	case syscall.ENOENT:
		return "58P01"
	case syscall.EEXIST:
		return "58P02"
	case syscall.ENOTDIR, syscall.EISDIR, syscall.ENOTEMPTY:
		return "42809"
	case syscall.ENOSPC:
		return "53100"
	case syscall.ENOMEM:
		return "53200"
	case syscall.ENFILE, syscall.EMFILE:
		return "53000"
	case syscall.EIO:
		return "58030"
	case syscall.ENAMETOOLONG:
		return "58P03"
	}
	return "XX000"
}
