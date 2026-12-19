package syslogger

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
)

// Record is the part of elog's ErrorData (plus MyProcPort and
// debug_query_string) that the csvlog and jsonlog formats write.
type Record struct {
	Time         string // get_formatted_log_time: "%Y-%m-%d %H:%M:%S.mmm %Z" in log_timezone
	User         string
	Database     string
	PID          int
	SessionStart string // get_formatted_start_time, same layout without milliseconds
	SessionID    string // "%x.%x" of the session start time and pid
	Severity     string // error_severity: "ERROR", "LOG", ...
	SQLState     string
	Message      string
	Detail       string
	Hint         string
	Statement    string // debug_query_string when check_log_of_query allows it
	AppName      string
	BackendType  string // get_backend_type_for_log: "client backend", ...
}

// lineNumbers is the per-pid log_line_number csvlog and jsonlog keep: each
// backend counts its own records from 1.
var (
	lineMu      sync.Mutex
	lineNumbers = map[int]int64{}
)

func nextLine(pid int) int64 {
	lineMu.Lock()
	defer lineMu.Unlock()
	lineNumbers[pid]++
	return lineNumbers[pid]
}

// csvLiteral is appendCSVLiteral: a quoted field with "" for each quote; an
// empty value (NULL in PG) leaves the field empty.
func csvLiteral(b *strings.Builder, s string) {
	if s == "" {
		return
	}
	b.WriteByte('"')
	b.WriteString(strings.ReplaceAll(s, `"`, `""`))
	b.WriteByte('"')
}

// FormatCSV is csvlog.c write_csvlog: 26 comma-separated fields and a newline.
func FormatCSV(r Record, line int64) string {
	var b strings.Builder
	b.WriteString(r.Time)
	b.WriteByte(',')
	csvLiteral(&b, r.User)
	b.WriteByte(',')
	csvLiteral(&b, r.Database)
	b.WriteByte(',')
	if r.PID != 0 {
		b.WriteString(strconv.Itoa(r.PID))
	}
	b.WriteByte(',')
	// remote host:port is not tracked for the record (left empty).
	b.WriteByte(',')
	b.WriteString(r.SessionID)
	b.WriteByte(',')
	b.WriteString(strconv.FormatInt(line, 10))
	b.WriteByte(',')
	// ps display (command tag) is not tracked.
	b.WriteByte(',')
	b.WriteString(r.SessionStart)
	b.WriteByte(',')
	// virtual transaction id
	b.WriteByte(',')
	b.WriteString("0") // GetTopTransactionIdIfAny: none after the error
	b.WriteByte(',')
	b.WriteString(r.Severity)
	b.WriteByte(',')
	b.WriteString(r.SQLState)
	b.WriteByte(',')
	csvLiteral(&b, r.Message)
	b.WriteByte(',')
	csvLiteral(&b, r.Detail)
	b.WriteByte(',')
	csvLiteral(&b, r.Hint)
	b.WriteString(",,,,") // internal query, internal position, context
	csvLiteral(&b, r.Statement)
	b.WriteString(",,,") // cursor position, location
	csvLiteral(&b, r.AppName)
	b.WriteByte(',')
	csvLiteral(&b, r.BackendType)
	b.WriteString(",,0\n") // leader pid, query id
	return b.String()
}

// FormatJSON is jsonlog.c write_jsonlog: one JSON object per line, keys in
// PG's order. A key with no value is left out, as appendJSONKeyValue does
// for NULL.
func FormatJSON(r Record, line int64) string {
	var b strings.Builder
	str := func(key, val string, first bool) {
		if val == "" && !first {
			return
		}
		if !first {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(key)
		v, _ := json.Marshal(val)
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	num := func(key string, val int64) {
		k, _ := json.Marshal(key)
		b.WriteByte(',')
		b.Write(k)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(val, 10))
	}
	b.WriteByte('{')
	str("timestamp", r.Time, true)
	str("user", r.User, false)
	str("dbname", r.Database, false)
	if r.PID != 0 {
		num("pid", int64(r.PID))
	}
	str("session_id", r.SessionID, false)
	num("line_num", line)
	str("session_start", r.SessionStart, false)
	num("txid", 0)
	str("error_severity", r.Severity, false)
	str("state_code", r.SQLState, false)
	str("message", r.Message, false)
	str("detail", r.Detail, false)
	str("hint", r.Hint, false)
	str("statement", r.Statement, false)
	str("application_name", r.AppName, false)
	str("backend_type", r.BackendType, false)
	num("query_id", 0)
	b.WriteString("}\n")
	return b.String()
}
