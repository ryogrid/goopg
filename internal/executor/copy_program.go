package executor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/goopg/goopg/internal/optimizer"
)

// COPY … FROM / TO PROGRAM 'command' (M0150-0150): the command runs through
// the shell with the data directory as its working directory, as PG's
// OpenPipeStream (popen) does from the backend; COPY FROM reads its standard
// output and COPY TO writes its standard input. Its standard error goes to the
// server log. The privilege check (pg_execute_server_program) is
// CheckCopyServerAccess.

// copyProgram is a started COPY program.
type copyProgram struct {
	plan *optimizer.Copy
	cmd  *exec.Cmd
	pipe io.Closer
}

// startCopyProgram starts plan's program with a pipe from its standard output
// (COPY FROM) or to its standard input (COPY TO).
func startCopyProgram(ctx *Context, plan *optimizer.Copy) (*copyProgram, io.Reader, io.Writer, error) {
	cmd := exec.Command("/bin/sh", "-c", plan.Filename)
	if ctx != nil && ctx.DataDir != "" {
		cmd.Dir = ctx.DataDir
	}
	cmd.Stderr = os.Stderr
	p := &copyProgram{plan: plan, cmd: cmd}
	var r io.Reader
	var w io.Writer
	var err error
	if plan.Direction == optimizer.CopyFrom {
		var rc io.ReadCloser
		rc, err = cmd.StdoutPipe()
		r, p.pipe = rc, rc
	} else {
		var wc io.WriteCloser
		wc, err = cmd.StdinPipe()
		w, p.pipe = wc, wc
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return nil, nil, nil, &ExecError{Code: fileErrorCode(err),
			Message: fmt.Sprintf("could not execute command \"%s\": %s", plan.Filename, errnoText(err))}
	}
	return p, r, w, nil
}

// abort ends the program after an error: its pipe is closed and it is waited
// for, without looking at how it ended (the transaction's cleanup closes the
// pipe in PG).
func (p *copyProgram) abort() {
	_ = p.pipe.Close()
	_ = p.cmd.Wait()
}

// finish closes the pipe and waits for the program: ClosePipeFromProgram /
// ClosePipeToProgram. A program that did not exit 0 fails the COPY with
// 38000; COPY FROM that stopped before the end of the data (reachedEOF false)
// accepts a program killed by SIGPIPE.
func (p *copyProgram) finish(reachedEOF bool) error {
	_ = p.pipe.Close()
	err := p.cmd.Wait()
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return &ExecError{Code: "58030", Message: fmt.Sprintf("could not close pipe to external command: %s", errnoText(err))}
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok {
		return &ExecError{Code: "38000", Message: fmt.Sprintf("program \"%s\" failed", p.plan.Filename), Detail: err.Error()}
	}
	if p.plan.Direction == optimizer.CopyFrom && !reachedEOF && waitResultIsSignal(ws, syscall.SIGPIPE) {
		return nil
	}
	return &ExecError{Code: "38000", Message: fmt.Sprintf("program \"%s\" failed", p.plan.Filename), Detail: waitResultText(ws)}
}

// waitResultIsSignal is wait_result_is_signal: the program died of sig, or a
// shell reports that its child did (exit status 128 + sig).
func waitResultIsSignal(ws syscall.WaitStatus, sig syscall.Signal) bool {
	return ws.Signaled() && ws.Signal() == sig || ws.Exited() && ws.ExitStatus() == 128+int(sig)
}

// waitResultText is wait_result_to_str (common/wait_error.c).
func waitResultText(ws syscall.WaitStatus) string {
	switch {
	case ws.Exited():
		switch ws.ExitStatus() {
		case 126:
			return "command not executable"
		case 127:
			return "command not found"
		}
		return fmt.Sprintf("child process exited with exit code %d", ws.ExitStatus())
	case ws.Signaled():
		return fmt.Sprintf("child process was terminated by signal %d: %s", int(ws.Signal()), signalText(ws.Signal()))
	}
	return fmt.Sprintf("child process exited with unrecognized status %d", int(ws))
}

// signalText is pg_strsignal (strsignal): Go's names are in lower case.
func signalText(s syscall.Signal) string {
	t := s.String()
	if t != "" && t[0] >= 'a' && t[0] <= 'z' {
		t = string(t[0]-'a'+'A') + t[1:]
	}
	return t
}
