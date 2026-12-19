package postmaster

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// serverLogMu serialises server-log writes so one message's lines stay
// together, as the syslogger's per-message chunk protocol keeps them.
var serverLogMu sync.Mutex

// serverMessageLevels is guc_tables.c server_message_level_options in
// elevel order. The server log keeps a message whose level is at or after
// the log_min_messages / log_min_error_statement setting (is_log_level_output).
var serverMessageLevels = map[string]int{
	"debug5": 0, "debug4": 1, "debug3": 2, "debug2": 3, "debug": 3, "debug1": 4,
	"info": 5, "notice": 6, "warning": 7, "error": 8, "log": 9, "fatal": 10, "panic": 11,
}

// serverLogLevelOutput reports whether a message at level passes the
// server-level threshold GUC name (log_min_messages or
// log_min_error_statement). An unknown or missing setting keeps the
// message.
func (s *Server) serverLogLevelOutput(name, level string) bool {
	if s.cfg.Registry == nil {
		return true
	}
	v, ok := s.cfg.Registry.Get(name)
	if !ok {
		return true
	}
	min, ok := serverMessageLevels[strings.ToLower(v.Value)]
	if !ok {
		return true
	}
	return serverMessageLevels[level] >= min
}

// logStatementError is the server-log half of errfinish for a statement's
// ERROR (elog.c send_message_to_server_log, stderr format):
//
//	<log_line_prefix>ERROR:  <message>     (verbose: "ERROR:  <sqlstate>: <message>")
//	<log_line_prefix>DETAIL:  <detail>     (unless log_error_verbosity = terse)
//	<log_line_prefix>HINT:  <hint>         (unless terse)
//	<log_line_prefix>STATEMENT:  <query>   (log_min_error_statement <= error)
//
// The backend's pid, user, database, application name and query come from
// its pg_stat_activity slot (MyProcPort and debug_query_string in PG). The
// thresholds are read from the server's settings, not the session's.
func (s *Server) logStatementError(code errcodes.Code, msg, detail, hint string) {
	if s.cfg.ServerLog == nil || !s.serverLogLevelOutput("log_min_messages", "error") {
		return
	}
	var lc activity.LogContext
	if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok && reg != nil {
		lc, _ = reg.LogContext(procNum)
	}
	prefix := ""
	if s.cfg.Registry != nil {
		if v, ok := s.cfg.Registry.Get("log_line_prefix"); ok && v.Value != "" {
			f := logLineFields{Time: time.Now(), User: lc.User, Database: lc.Database, AppName: lc.AppName}
			if pid, err := strconv.ParseUint(lc.PID, 10, 32); err == nil {
				f.PID = uint32(pid)
			}
			prefix = formatLogLinePrefix(v.Value, f)
		}
	}
	verbosity := "default"
	if s.cfg.Registry != nil {
		if v, ok := s.cfg.Registry.Get("log_error_verbosity"); ok {
			verbosity = strings.ToLower(v.Value)
		}
	}
	terse := verbosity == "terse"
	var b strings.Builder
	line := func(label, text string) {
		b.WriteString(prefix)
		b.WriteString(label)
		b.WriteString(":  ")
		b.WriteString(text)
		b.WriteByte('\n')
	}
	if verbosity == "verbose" {
		line("ERROR", string(code)+": "+msg) // the SQLSTATE before the text
	} else {
		line("ERROR", msg)
	}
	if !terse && detail != "" {
		line("DETAIL", detail)
	}
	if !terse && hint != "" {
		line("HINT", hint)
	}
	if lc.Query != "" && s.serverLogLevelOutput("log_min_error_statement", "error") {
		line("STATEMENT", lc.Query)
	}
	serverLogMu.Lock()
	_, _ = s.cfg.ServerLog.Write([]byte(b.String()))
	serverLogMu.Unlock()
}

// noteDebugQuery records q as the backend's current statement before it is
// parsed, as exec_simple_query and exec_parse_message set
// debug_query_string and report the query text first. A parse or analysis
// error then still has a STATEMENT line, and pg_stat_activity.query shows
// the failed text, as in PG. The backend state is left as it is: the
// dispatch path reports active/idle around execution.
func (s *Server) noteDebugQuery(q string) {
	reg, procNum, ok := activity.LookupCurrentGoroutine()
	if !ok || reg == nil || q == "" {
		return
	}
	if len(q) > 1024 {
		q = q[:1024] // the dispatch path's track_activity_query_size cut
	}
	reg.UpdateState(procNum, "", q)
}
