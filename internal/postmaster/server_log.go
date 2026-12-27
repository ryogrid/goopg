package postmaster

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/postmaster/syslogger"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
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
//	<log_line_prefix>CONTEXT:  <context>   (unless terse)
//	<log_line_prefix>STATEMENT:  <query>   (log_min_error_statement <= error)
//
// The backend's pid, user, database, application name and query come from
// its pg_stat_activity slot (MyProcPort and debug_query_string in PG). The
// thresholds are read from the server's settings, not the session's.
func (s *Server) logStatementError(code errcodes.Code, msg, detail, hint, errCtx string) {
	if (s.cfg.ServerLog == nil && s.cfg.LogRecords == nil) || !s.serverLogLevelOutput("log_min_messages", "error") {
		return
	}
	lc, f, prefix := s.serverLogPrefix()
	now := f.Time
	printStmt := lc.Query != "" && s.serverLogLevelOutput("log_min_error_statement", "error")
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
	if !terse && errCtx != "" {
		// append_with_tabs: each further context line is indented by a tab.
		line("CONTEXT", strings.ReplaceAll(errCtx, "\n", "\n\t"))
	}
	if printStmt {
		line("STATEMENT", lc.Query)
	}
	if s.cfg.ServerLog != nil {
		serverLogMu.Lock()
		_, _ = s.cfg.ServerLog.Write([]byte(b.String()))
		serverLogMu.Unlock()
	}
	if s.cfg.LogRecords != nil {
		rec := syslogger.Record{
			Time:        formatLogLinePrefix("%m", f),
			User:        lc.User,
			Database:    lc.Database,
			PID:         int(f.PID),
			Severity:    "ERROR",
			SQLState:    string(code),
			Message:     msg,
			Detail:      detail,
			Hint:        hint,
			AppName:     lc.AppName,
			BackendType: lc.BackendType,
		}
		// get_backend_type_for_log prints GetBackendTypeDesc ("client
		// backend"); the activity slot keeps the underscored form.
		rec.BackendType = strings.ReplaceAll(rec.BackendType, "_", " ")
		if rec.BackendType == "" {
			rec.BackendType = "client backend"
		}
		if printStmt {
			rec.Statement = lc.Query
		}
		if lc.BackendStart != 0 {
			start := time.Unix(0, lc.BackendStart)
			// get_formatted_start_time: "%Y-%m-%d %H:%M:%S %Z".
			rec.SessionStart = start.In(now.Location()).Format("2006-01-02 15:04:05 MST")
			rec.SessionID = strconv.FormatInt(start.Unix(), 16) + "." + strconv.FormatUint(uint64(f.PID), 16)
		}
		s.cfg.LogRecords.WriteRecord(rec)
	}
}

// logServerLogLine writes one LOG-level message to the server log in elog's
// stderr format ("<log_line_prefix>LOG:  <message>") and, when csvlog or
// jsonlog is collecting, as a LOG record. prefix is the expanded
// log_line_prefix. The message is written as is: elog quotes nothing.
// LOG is always at or above log_min_messages' useful range (is_log_level_output
// puts LOG above ERROR), so no threshold applies here. M0095-0004m5.
func (s *Server) logServerLogLine(msg, prefix string) {
	if s.cfg.ServerLog != nil {
		serverLogMu.Lock()
		_, _ = s.cfg.ServerLog.Write([]byte(prefix + "LOG:  " + msg + "\n"))
		serverLogMu.Unlock()
	}
	if s.cfg.LogRecords != nil {
		lc, f, _ := s.serverLogPrefix()
		rec := syslogger.Record{
			Time:        formatLogLinePrefix("%m", f),
			User:        lc.User,
			Database:    lc.Database,
			PID:         int(f.PID),
			Severity:    "LOG",
			SQLState:    "00000",
			Message:     msg,
			AppName:     lc.AppName,
			BackendType: strings.ReplaceAll(lc.BackendType, "_", " "),
		}
		if rec.BackendType == "" {
			rec.BackendType = "client backend"
		}
		if lc.BackendStart != 0 {
			start := time.Unix(0, lc.BackendStart)
			rec.SessionStart = start.In(f.Time.Location()).Format("2006-01-02 15:04:05 MST")
			rec.SessionID = strconv.FormatInt(start.Unix(), 16) + "." + strconv.FormatUint(uint64(f.PID), 16)
		}
		s.cfg.LogRecords.WriteRecord(rec)
	}
}

// noteDebugQuery records q as the backend's current statement before it is
// parsed, as exec_simple_query and exec_parse_message set
// debug_query_string and report the query text first. A parse or analysis
// error then still has a STATEMENT line, and pg_stat_activity.query shows
// the failed text, as in PG. Bind and Execute report the text again. The state
// ends with ReadyForQuery (installXactHooks).
func (s *Server) noteDebugQuery(q string) {
	reg, procNum, ok := activity.LookupCurrentGoroutine()
	if ok {
		reportRunning(reg, procNum, q)
	}
}

func reportRunning(reg *activity.ActivityRegistry, procNum int32, q string) {
	if reg == nil || q == "" {
		return
	}
	if len(q) > 1024 {
		q = q[:1024] // the dispatch path's track_activity_query_size cut
	}
	reg.UpdateState(procNum, "active", q)
}

// portalParamsContext is params.c ParamsErrorCallback's text for a portal's
// bind parameters, built as BuildParamLogString does with maxLen
// (log_parameter_max_length_on_error): "" when maxLen is 0 or there are no
// parameters. M0095-0004i4a.
func portalParamsContext(portalName string, params []boundParam, maxLen int) string {
	if maxLen == 0 || len(params) == 0 {
		return ""
	}
	if portalName != "" {
		return "portal \"" + portalName + "\" with parameters: " + buildParamLogString(params, maxLen)
	}
	return "unnamed portal with parameters: " + buildParamLogString(params, maxLen)
}

// buildParamLogString is params.c BuildParamLogString over goopg's text bind
// values: "$1 = 'v', $2 = NULL", each value quoted and clipped to maxLen bytes.
func buildParamLogString(params []boundParam, maxLen int) string {
	var b strings.Builder
	for i, p := range params {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("$" + strconv.Itoa(i+1) + " = ")
		if p.IsNull {
			b.WriteString("NULL")
			continue
		}
		b.WriteString(quotedParamValue(p.Text, maxLen))
	}
	return b.String()
}

// quotedParamValue is appendStringInfoStringQuoted: the value in single
// quotes with each quote doubled, clipped to maxLen bytes at a character
// boundary (pg_mbcliplen) with "..." before the closing quote when clipped.
// A negative maxLen keeps the whole value.
func quotedParamValue(v string, maxLen int) string {
	ellipsis := false
	if maxLen >= 0 && maxLen < len(v) {
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(v[cut]) {
			cut--
		}
		v = v[:cut]
		ellipsis = true
	}
	v = "'" + strings.ReplaceAll(v, "'", "''")
	if ellipsis {
		return v + "...'"
	}
	return v + "'"
}

// sessionIntGUC reads an integer setting from the session, falling back to
// def when it is unset or not an integer.
func sessionIntGUC(sess *misc.SessionRegistry, name string, def int) int {
	if sess == nil {
		return def
	}
	_, eff, ok := sess.Get(name)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(eff))
	if err != nil {
		return def
	}
	return n
}

// serverLogPrefix returns the calling backend's LogContext, its
// log_line_prefix fields at the current time, and the expanded prefix.
func (s *Server) serverLogPrefix() (activity.LogContext, logLineFields, string) {
	var lc activity.LogContext
	if reg, procNum, ok := activity.LookupCurrentGoroutine(); ok && reg != nil {
		lc, _ = reg.LogContext(procNum)
	}
	f := logLineFields{Time: time.Now(), User: lc.User, Database: lc.Database, AppName: lc.AppName}
	if pid, err := strconv.ParseUint(lc.PID, 10, 32); err == nil {
		f.PID = uint32(pid)
	}
	prefix := ""
	if s.cfg.Registry != nil {
		if v, ok := s.cfg.Registry.Get("log_line_prefix"); ok && v.Value != "" {
			prefix = formatLogLinePrefix(v.Value, f)
		}
	}
	return lc, f, prefix
}

// logExtendedDuration is check_log_duration's statement line for one
// extended-protocol message (postgres.c exec_parse_message /
// exec_bind_message / exec_execute_message), written in elog's stderr
// format when the message took at least log_min_duration_statement:
//
//	<prefix>LOG:  duration: 0.123 ms  bind <unnamed>: select $1
//	<prefix>DETAIL:  Parameters: $1 = '42'
//
// phase is "parse", "bind" or "execute"; the statement name is "<unnamed>"
// when empty and the portal name follows a "/" when set. Bind and Execute
// add errdetail_params' DETAIL line, built with log_parameter_max_length (0
// leaves it out). M0095-0004i4c.
func (s *Server) logExtendedDuration(start time.Time, phase, stmtName, portalName, query string, params []boundParam, withParams bool, sess *misc.SessionRegistry) {
	if s.cfg.ServerLog == nil {
		return
	}
	threshold := sessionLogMinDurationStatement(sess)
	if threshold < 0 {
		return
	}
	elapsedMs := float64(time.Since(start)) / float64(time.Millisecond)
	if !exceedsLogMinDuration(elapsedMs, threshold) {
		return
	}
	_, _, prefix := s.serverLogPrefix()
	name := stmtName
	if name == "" {
		name = "<unnamed>"
	}
	slash := ""
	if portalName != "" {
		slash = "/"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%sLOG:  duration: %.3f ms  %s %s%s%s: %s\n", prefix, elapsedMs, phase, name, slash, portalName, query)
	if withParams && len(params) > 0 {
		if maxLen := sessionIntGUC(sess, "log_parameter_max_length", -1); maxLen != 0 {
			fmt.Fprintf(&b, "%sDETAIL:  Parameters: %s\n", prefix, buildParamLogString(params, maxLen))
		}
	}
	serverLogMu.Lock()
	_, _ = s.cfg.ServerLog.Write([]byte(b.String()))
	serverLogMu.Unlock()
}
