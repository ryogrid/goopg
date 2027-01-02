package postmaster

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// oidInt4 / oidText are pg_type.oids pinned to upstream's pg_type.dat
// entries (postgres/src/include/catalog/pg_type.dat).
const (
	oidInt4  = 23
	oidText  = 25
	oidBytea = 17
)

// setIsSuperuserGUC keeps the reportable "is_superuser" GUC (see
// isSuperuserRoleName / server.go's startup wiring) in sync whenever
// SET ROLE / SET SESSION AUTHORIZATION / their RESET counterparts flip
// connTx.NonSuperuserRole. Without this, a client that ran e.g. `SET
// ROLE some_role` then re-checked its own privilege level (as some
// tools do) would see a stale "on" from connection startup.
func setIsSuperuserGUC(sess *misc.SessionRegistry, isSuper bool) {
	val := "off"
	if isSuper {
		val = "on"
	}
	_ = sess.SetInternal("is_superuser", val)
}

// handleQuery implements the simple Query path. v0 recognises:
//
//   - SELECT 1                       → single int4 column, value "1"
//   - SHOW name | SHOW ALL           → registry inspection
//   - SET name = value | SET LOCAL …
//   - RESET name | RESET ALL
//   - <empty / whitespace only>      → EmptyQueryResponse
//
// Everything else still returns a feature-not-supported ErrorResponse.
// Each statement is terminated with ReadyForQuery('I') so the client
// can keep going.
func (s *Server) handleQuery(ctx context.Context, r *libpq.FrameReader, w *libpq.FrameWriter, sess *misc.SessionRegistry, payload []byte, connTx *connTxState, prepStmts *preparedStatements) error {
	q, err := extractCString(payload)
	if err != nil {
		return s.writeQueryError(w, errcodes.ProtocolViolation,
			fmt.Sprintf("malformed Query message: %v", err))
	}
	trimmed := strings.TrimSpace(q)
	if trimmed == "" {
		if err := w.WriteEmptyQueryResponse(); err != nil {
			return err
		}
		return w.ReadyForQuery()
	}
	if err := writeIdentTruncationNotices(w, q); err != nil { // M0150-0154
		return err
	}

	// Per-statement query logging (GOOPG_LOG_STATEMENT). Logged here — the
	// earliest point the full simple-query string is known, before routing to
	// the string-match path, the CREATE/DROP DATABASE|ROLE intercepts, or the
	// executor — mirroring PostgreSQL's exec_simple_query, which logs before
	// parse. No-op when logging is disabled. root-0023.
	stmtStart := time.Now()
	s.noteDebugQuery(q)
	wasLogged := s.logStatement("simple", trimmed, sess, connTx)
	// `log_min_duration_statement` (check_log_duration, postgres.c): timed
	// across every return path below via defer, since handleQuery's
	// string-match fast paths and the executor dispatch each return
	// independently. root-0023 follow-up.
	defer s.logDuration(stmtStart, wasLogged, "simple", trimmed, sess, connTx)

	matchable := strings.TrimRight(trimmed, ";")
	matchable = dropSessionScope(strings.TrimSpace(matchable))

	// Multi-statement queries (internal ';' after stripping trailing ones)
	// must go through the parser-based executor so each statement is parsed
	// and executed individually. The string-matching path below only handles
	// single statements correctly.
	if strings.ContainsRune(matchable, ';') && s.cfg.hasStorage() {
		return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
	}

	upper := strings.ToUpper(matchable)

	// M0132-S5: the aborted-block gate must sit AHEAD of the string-match fast
	// paths below, not only inside dispatchSimpleQueryViaExecutor's
	// per-statement loop. A constant `SELECT 1` (and `SHOW`/`SET`/`RESET`)
	// never reaches that loop, so a failed block answered them normally while
	// PostgreSQL rejects every statement except the block-ending verbs
	// (M0132-S1 finding (ii), pinned by
	// TestM0132S1_ConstantSelectBypassesTheAbortedBlockGate). The loop's own
	// gate stays: it is the one that covers each statement of a multi-statement
	// message, which this single-statement gate deliberately does not touch.
	if connTx != nil && connTx.IsFailed() && !allowedInAbortedBlock(upper) {
		// Raw parsing comes first in exec_simple_query, so a syntax error is one here too.
		if _, err := parser.Parse(trimmed); err != nil && s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
		}
		return s.writeQueryError(w, "25P02", abortedBlockMessage)
	}

	if strings.EqualFold(matchable, "SELECT 1") {
		// A SELECT takes the transaction snapshot (exec_simple_query's
		// GetTransactionSnapshot): in a REPEATABLE READ block it is the
		// one every later statement sees, and CREATE_REPLICATION_SLOT ...
		// (SNAPSHOT 'use') can no longer replace it. M0149-0069a1.
		if connTx != nil && connTx.InExplicit() && s.cfg.TxnMgr != nil {
			if _, err := s.cfg.TxnMgr.SnapshotFor(connTx.Tx()); err != nil {
				return s.writeQueryError(w, errcodes.SystemError, err.Error())
			}
			connTx.Session().NoteSnapshot()
		}
		return s.respondSelectOne(w)
	}

	switch {
	case upper == "SHOW ALL":
		return s.handleShowAll(w, sess)
	// SHOW TIME ZONE — PG's dedicated two-word alias for the "timezone" GUC
	// (gram.y:1974 VariableShowStmt). Must be checked before the generic
	// "SHOW " case, which would otherwise mis-read "TIME" as the bare GUC
	// name and fail with `unrecognized configuration parameter "TIME"`.
	// M0134-0028a round 2 (mirrors the parser-level fix in
	// internal/parser/parser.go's parseShow — this fast path never reaches
	// the parser for a single-statement simple-query message).
	case upper == "SHOW TIME ZONE":
		return s.handleShow(w, sess, "timezone")
	// transaction_read_only is the transaction's XactReadOnly, which only
	// the executor knows (a standby, the block's mode,
	// default_transaction_read_only). M0149-0009a.
	case isTransactionReadOnlyGUCStmt(upper) && s.cfg.hasStorage():
		return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
	case strings.HasPrefix(upper, "SHOW "):
		name := strings.TrimSpace(matchable[len("SHOW "):])
		if strings.EqualFold(name, "ALL") {
			return s.handleShowAll(w, sess)
		}
		return s.handleShow(w, sess, name)
	// SET [LOCAL|SESSION] TRANSACTION <mode> and SET SESSION CHARACTERISTICS AS
	// TRANSACTION <mode> set transaction characteristics (isolation level,
	// read-only), NOT a GUC. They must be routed through the parser-based
	// executor (which builds a SetTransactionStmt) before the generic "SET "
	// case below, otherwise handleSet mis-reads "TRANSACTION" as a GUC name and
	// fails with `unrecognized configuration parameter "TRANSACTION"`. pg_dump's
	// setup_connection issues `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ,
	// READ ONLY`. The "TRANSACTION " trailing space distinguishes this from the
	// transaction_timeout GUC ("SET TRANSACTION_TIMEOUT ...").
	case isSetTransaction(upper):
		if s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
		}
		// No storage backend (bare protocol server): accept as a no-op.
		if err := w.WriteCommandComplete("SET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// SET CONSTRAINTS { ALL | name [, ...] } { DEFERRED | IMMEDIATE } controls
	// runtime constraint deferral, NOT a GUC — route through the parser-based
	// executor (which builds a SetConstraintsStmt and updates the executor
	// session's deferral state) before the generic "SET " GUC case, which would
	// otherwise mis-read "CONSTRAINTS" as a configuration parameter. 0119-0004.
	case strings.HasPrefix(upper, "SET CONSTRAINTS "):
		if s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
		}
		// No storage backend (bare protocol server): accept as a no-op.
		if err := w.WriteCommandComplete("SET CONSTRAINTS"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// SET [LOCAL] TIME ZONE <zone_value> — PG's dedicated two-word alias for
	// the "timezone" GUC (gram.y:1709 set_rest). Must be checked before the
	// generic "SET LOCAL "/"SET " cases below, which would otherwise
	// mis-read "TIME" as the bare GUC name (splitSet stops at the first
	// whitespace) and fail with `unrecognized configuration parameter
	// "TIME"`. Rewrites "TIME ZONE <value>" to "timezone <value>" and hands
	// it to the existing handleSet/splitSet path rather than duplicating
	// its quote-stripping/TO/DEFAULT value parsing — splitSet already
	// canonicalizes DEFAULT to a Reset via SessionRegistry.Set. M0134-0028a
	// round 2 (mirrors the parser-level fix in internal/parser/parser.go's
	// parseSet — this fast path never reaches the parser for a
	// single-statement simple-query message).
	//
	// zone_value has forms no text split can flatten — INTERVAL 'x' [HOUR
	// TO MINUTE], INTERVAL(p) 'x', LOCAL — so with a storage backend the
	// statement goes through the grammar (tz_* actions) and the executor's
	// SET, like a multi-statement message's would. M0122-0008.
	case strings.HasPrefix(upper, "SET LOCAL TIME ZONE "), upper == "SET LOCAL TIME ZONE":
		if s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
		}
		value := strings.TrimSpace(matchable[len("SET LOCAL TIME ZONE"):])
		return s.handleSet(w, sess, "timezone "+value, true)
	case strings.HasPrefix(upper, "SET TIME ZONE "), upper == "SET TIME ZONE":
		if s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
		}
		value := strings.TrimSpace(matchable[len("SET TIME ZONE"):])
		return s.handleSet(w, sess, "timezone "+value, false)
	// SET LOCAL SESSION AUTHORIZATION name — must check before generic "SET LOCAL ".
	case strings.HasPrefix(upper, "SET LOCAL SESSION AUTHORIZATION "),
		upper == "SET LOCAL SESSION AUTHORIZATION":
		if connTx != nil {
			if setAuthzGenericSetForm(matchable[len("SET LOCAL SESSION AUTHORIZATION"):]) {
				// SESSION AUTHORIZATION has no generic_set grammar upstream
				// (gram.y:1764/:1774 dedicated productions: bare rolename or
				// DEFAULT only — unlike SET ROLE, which also parses through
				// generic_set because ROLE is an unreserved keyword), so
				// `TO x` / `= x` must reach the real parser for PG's 42601
				// "syntax error at or near ..." instead of being applied as
				// a role name. M0134-0155.
				return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
			}
			if !sess.InTransactionBlock() {
				// Outside a block the local identity would end with the
				// statement's own transaction: warn and change nothing.
				if err := w.WriteNoticeResponse(setLocalOutsideBlockNotice()); err != nil {
					return err
				}
			} else {
				role := setRoleNameText(matchable[len("SET LOCAL SESSION AUTHORIZATION"):])
				if err := s.setSessionAuthorization(sess, connTx, role, true); err != nil {
					code, msg := setRoleError(err)
					return s.writeQueryError(w, code, msg)
				}
			}
		}
		if err := w.WriteCommandComplete("SET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// SET LOCAL ROLE rolename — must check before generic "SET LOCAL ", which
	// would otherwise mis-parse "ROLE rolename" as GUC name "role" and fail
	// with "unrecognized configuration parameter" ("role" is not a
	// config.Registry variable — SET ROLE is tracked entirely via
	// connTx.NonSuperuserRole, not the GUC layer). Mirrors the "SET LOCAL
	// SESSION AUTHORIZATION" case above.
	case strings.HasPrefix(upper, "SET LOCAL ROLE "), upper == "SET LOCAL ROLE":
		if connTx != nil {
			if !sess.InTransactionBlock() {
				// See SET LOCAL SESSION AUTHORIZATION above.
				if err := w.WriteNoticeResponse(setLocalOutsideBlockNotice()); err != nil {
					return err
				}
			} else {
				role := setRoleNameText(stripSetToOrEquals(matchable[len("SET LOCAL ROLE"):]))
				if err := s.setRole(sess, connTx, role, true); err != nil {
					code, msg := setRoleError(err)
					return s.writeQueryError(w, code, msg)
				}
			}
		}
		if err := w.WriteCommandComplete("SET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	case strings.HasPrefix(upper, "SET LOCAL "):
		if _, _, ok := splitSet(matchable[len("SET LOCAL "):]); !ok && s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts) // the syntax error
		}
		return s.handleSet(w, sess, matchable[len("SET LOCAL "):], true)
	// SET SESSION AUTHORIZATION name — track non-superuser role for privilege checks.
	// Must be checked before the generic "SET " case so splitSet doesn't mis-parse
	// "SESSION AUTHORIZATION name" as parameter "SESSION" with value "AUTHORIZATION name".
	case strings.HasPrefix(upper, "SET SESSION AUTHORIZATION "),
		upper == "SET SESSION AUTHORIZATION":
		if connTx != nil {
			if setAuthzGenericSetForm(matchable[len("SET SESSION AUTHORIZATION"):]) {
				// See the SET LOCAL SESSION AUTHORIZATION case above: no
				// generic_set grammar upstream; parse for the true 42601.
				// M0134-0155.
				return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
			}
			// Extract the role name after "SET SESSION AUTHORIZATION ".
			role := setRoleNameText(matchable[len("SET SESSION AUTHORIZATION"):])
			if err := s.setSessionAuthorization(sess, connTx, role, false); err != nil {
				code, msg := setRoleError(err)
				return s.writeQueryError(w, code, msg)
			}
		}
		if err := w.WriteCommandComplete("SET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// SET ROLE rolename — track the effective role for privilege checks.
	// Must be before the generic "SET " case so "ROLE" is not passed to handleSet.
	// Like SET SESSION AUTHORIZATION, a non-superuser target populates
	// connTx.NonSuperuserRole so the executor enforces object privileges
	// (e.g. TRUNCATE — truncate-conflict isolation spec, M0118-0008); NONE /
	// DEFAULT go back to the session user.
	case strings.HasPrefix(upper, "SET ROLE "), upper == "SET ROLE":
		if connTx != nil {
			role := setRoleNameText(stripSetToOrEquals(matchable[len("SET ROLE"):]))
			if err := s.setRole(sess, connTx, role, false); err != nil {
				code, msg := setRoleError(err)
				return s.writeQueryError(w, code, msg)
			}
		}
		if err := w.WriteCommandComplete("SET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	case strings.HasPrefix(upper, "SET "):
		if _, _, ok := splitSet(matchable[len("SET "):]); !ok && s.cfg.hasStorage() {
			return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts) // the syntax error
		}
		return s.handleSet(w, sess, matchable[len("SET "):], false)
	case upper == "RESET ALL":
		sess.ResetAll()
		if err := w.WriteCommandComplete("RESET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// RESET SESSION AUTHORIZATION — restore the login role.
	// Must be checked before the generic "RESET " case so "SESSION AUTHORIZATION"
	// is not used verbatim as a GUC parameter name.
	case upper == "RESET SESSION AUTHORIZATION":
		if connTx != nil {
			if err := s.setSessionAuthorization(sess, connTx, "", false); err != nil {
				code, msg := setRoleError(err)
				return s.writeQueryError(w, code, msg)
			}
		}
		if err := w.WriteCommandComplete("RESET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// RESET ROLE — go back to the session user.
	case upper == "RESET ROLE":
		if connTx != nil {
			if err := s.setRole(sess, connTx, "", false); err != nil {
				code, msg := setRoleError(err)
				return s.writeQueryError(w, code, msg)
			}
		}
		if err := w.WriteCommandComplete("RESET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	// RESET TIME ZONE — PG's dedicated two-word alias for the "timezone" GUC
	// (gram.y:1904 generic_reset). Must be checked before the generic
	// "RESET " case, which would otherwise take the whole remainder "TIME
	// ZONE" verbatim as the GUC name and fail with `unrecognized
	// configuration parameter "TIME ZONE"`. M0134-0028a round 2 (mirrors
	// the parser-level fix in internal/parser/parser.go's parseReset).
	case upper == "RESET TIME ZONE":
		if err := sess.Reset("timezone"); err != nil {
			return s.writeQueryError(w, errcodes.UndefinedObject, err.Error())
		}
		if err := w.WriteCommandComplete("RESET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	case strings.HasPrefix(upper, "RESET "):
		name := settingName(strings.TrimSpace(matchable[len("RESET "):]))
		if err := sess.Reset(name); err != nil {
			qe := gucResetError(err)
			var extra []libpq.ErrorField
			if qe.Detail != "" {
				extra = append(extra, libpq.ErrorField{Code: libpq.FieldDetail, Value: qe.Detail})
			}
			return s.writeQueryError(w, qe.Code, qe.Message, extra...)
		}
		if err := w.WriteCommandComplete("RESET"); err != nil {
			return err
		}
		return w.ReadyForQuery()
	}

	if s.cfg.hasStorage() {
		return s.dispatchSimpleQueryViaExecutor(ctx, r, w, sess, trimmed, connTx, prepStmts)
	}

	return s.writeQueryError(w, errcodes.FeatureNotSupported,
		fmt.Sprintf("query not supported by goopg v0: %q "+
			"(only SELECT 1 / SHOW / SET / RESET are recognised until storage is wired via -D)", trimmed))
}

// handleShow returns the value of one variable as a single text column
// named after the variable. Matches upstream's SHOW behaviour.
func (s *Server) handleShow(w *libpq.FrameWriter, sess *misc.SessionRegistry, name string) error {
	name = strings.Trim(name, " \"'")
	v, eff, ok := sess.GetDisplay(name)
	if !ok {
		return s.writeQueryError(w, errcodes.UndefinedObject,
			fmt.Sprintf("unrecognized configuration parameter %q", name))
	}
	if err := w.WriteRowDescription([]libpq.FieldDescription{{
		Name: v.Name, TableOID: 0, ColumnAttNum: 0,
		TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0,
	}}); err != nil {
		return err
	}
	if err := w.WriteDataRow([][]byte{[]byte(eff)}); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("SHOW"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// showAllFields is the RowDescription PG's SHOW ALL sends: name, setting and
// description (guc.c ShowAllGUCConfig). goopg used to omit the description
// column, so a client reading the third field — by index or by name — broke
// (review/260831-2 EO2-8). Every SHOW ALL path (simple query here, and the two
// extended-protocol arms) shares this so they cannot disagree.
func showAllFields() []libpq.FieldDescription {
	return []libpq.FieldDescription{
		{Name: "name", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "setting", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "description", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
	}
}

// gucShortDescriptions maps GUC name -> pg_settings.short_desc, the text SHOW
// ALL prints in its description column. GUCs the pg_settings view does not
// carry yet come back with an empty description rather than invented text.
func (s *Server) gucShortDescriptions() map[string]string {
	out := map[string]string{}
	if s.cfg.Catalog == nil {
		return out
	}
	tbl, ok := s.cfg.Catalog.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_settings"})
	if !ok || tbl == nil || tbl.VirtualRows == nil {
		return out
	}
	const shortDescCol = 4 // pg_settings column ordinal
	for _, r := range tbl.VirtualRows() {
		if len(r) > shortDescCol {
			out[strings.ToLower(r[0])] = r[shortDescCol]
		}
	}
	return out
}

// handleShowAll returns every variable as (name, setting, description).
func (s *Server) handleShowAll(w *libpq.FrameWriter, sess *misc.SessionRegistry) error {
	if err := w.WriteRowDescription(showAllFields()); err != nil {
		return err
	}
	descs := s.gucShortDescriptions()
	rows := sess.AllDisplay()
	for _, kv := range rows {
		if err := w.WriteDataRow([][]byte{[]byte(kv.Name), []byte(kv.Value), []byte(descs[strings.ToLower(kv.Name)])}); err != nil {
			return err
		}
	}
	if err := w.WriteCommandComplete("SHOW"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// gucSetError maps a SET-time GUC validation failure to the wire error:
// the SQLSTATE (22023 unless the check raised another, like interval_in's
// 22007 inside check_timezone), the message, and the DETAIL / HINT that
// PostgreSQL attaches separately (GUC_check_errdetail, an enum GUC's
// "Available values: ..." errhint). Other failures pass their Error() text
// through as 22023 with no extra fields.
func gucSetError(err error) *extendedQueryError {
	var verr *misc.ValidationError
	if errors.As(err, &verr) {
		return &extendedQueryError{Code: errcodes.Code(verr.SQLState()), Message: verr.Msg, Detail: verr.Detail, Hint: verr.Hint}
	}
	return &extendedQueryError{Code: errcodes.InvalidParameterValue, Message: err.Error()}
}

// gucResetError maps a RESET failure: a typed GUC error keeps its SQLSTATE
// (42501 for a superuser-only parameter, M0146-0158), anything else is an
// unknown parameter (42704).
func gucResetError(err error) *extendedQueryError {
	var verr *misc.ValidationError
	if errors.As(err, &verr) {
		return gucSetError(err)
	}
	return &extendedQueryError{Code: errcodes.UndefinedObject, Message: err.Error()}
}

// handleSet applies a SET / SET LOCAL statement. Body is the text after
// the keyword: "name = value", "name TO value", or "name value".
func (s *Server) handleSet(w *libpq.FrameWriter, sess *misc.SessionRegistry, body string, isLocal bool) error {
	name, value, ok, err := splitSetFlattened(body)
	if !ok {
		return s.writeQueryError(w, errcodes.SyntaxError,
			fmt.Sprintf("could not parse SET statement: %q", body))
	}
	if err != nil {
		return s.writeQueryError(w, errcodes.InvalidParameterValue, err.Error())
	}
	apply := sess.Set
	if isLocal && !sess.InTransactionBlock() {
		// A lone SET LOCAL statement outside a block: warn, then validate
		// only — the value would be discarded with the statement's own
		// transaction, so nothing else is observable.
		if err := w.WriteNoticeResponse(setLocalOutsideBlockNotice()); err != nil {
			return err
		}
		apply = func(name, value string, _ bool) error { return sess.CheckSet(name, value) }
	}
	if err := apply(name, value, isLocal); err != nil {
		e := gucSetError(err)
		var extra []libpq.ErrorField
		if e.Detail != "" {
			extra = append(extra, libpq.ErrorField{Code: libpq.FieldDetail, Value: e.Detail})
		}
		if e.Hint != "" {
			extra = append(extra, libpq.ErrorField{Code: libpq.FieldHint, Value: e.Hint})
		}
		return s.writeQueryError(w, e.Code, e.Message, extra...)
	}
	if err := w.WriteCommandComplete("SET"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// isSetTransaction reports whether the statement is SET TRANSACTION or SET SESSION
// CHARACTERISTICS, with any scope, rather than a setting of such a name.
func isSetTransaction(upper string) bool {
	if !strings.HasPrefix(upper, "SET ") {
		return false
	}
	words := strings.Fields(upper)
	for i := 1; i < len(words)-1 && i <= 3; i++ {
		next := words[i+1]
		if next == "TO" || strings.HasPrefix(next, "=") {
			return false
		}
		switch words[i] {
		case "TRANSACTION", "CHARACTERISTICS":
			return true
		case "SESSION", "LOCAL":
		default:
			return false
		}
	}
	return false
}

// dropSessionScope turns SET SESSION name into SET name, which means the same.
func dropSessionScope(stmt string) string {
	const prefix = "SET SESSION "
	if len(stmt) < len(prefix) || !strings.EqualFold(stmt[:len(prefix)], prefix) {
		return stmt
	}
	rest := strings.TrimSpace(stmt[len(prefix):])
	word, _, _ := strings.Cut(strings.ToUpper(rest), " ")
	if word == "TO" || strings.HasPrefix(word, "=") || word == "AUTHORIZATION" || isSetTransaction(strings.ToUpper(stmt)) {
		return stmt
	}
	return "SET " + rest
}

// stripSetToOrEquals removes an optional "TO " or "=" separator from the
// front of s, mirroring PG's generic_set grammar (gram.y:1656-1693:
// `var_name TO var_list | var_name '=' var_list`, both also accepted for
// `var_name TO DEFAULT`/`var_name '=' DEFAULT`). SET ROLE is matched as a
// fixed-prefix fast path below rather than going through splitSet's generic
// name/value split, and because ROLE is an unreserved keyword upstream it
// ALSO parses through generic_set (gram.y:1754 dedicated bare-form prod +
// generic_set fallback), so the ROLE call sites need this normalization
// applied to their already-prefix-stripped remainder before treating it as
// the target role name. Without this, `SET ROLE TO x` silently stored the
// literal garbage role name "TO x" instead of "x" — a non-empty,
// never-matching NonSuperuserRole that permanently (until the next explicit
// SET/RESET ROLE) denied every CREATEROLE-gated privilege check for the
// *real* superuser session. NOTE: this deliberately does NOT apply to SET
// [LOCAL] SESSION AUTHORIZATION — those have no generic_set grammar upstream
// (see setAuthzGenericSetForm). M0134-0155.
func stripSetToOrEquals(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "=")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToUpper(s), "TO ") {
		s = strings.TrimSpace(s[3:])
	} else if strings.EqualFold(s, "to") {
		s = ""
	}
	return s
}

// setAuthzGenericSetForm reports whether rest — the text following a
// "SET [LOCAL] SESSION AUTHORIZATION" prefix — begins with one of PG's
// generic_set separators ("=" or TO), i.e. a spelling that looks like
// `SET ... SESSION AUTHORIZATION TO x` / `= x`. Those spellings are syntax
// errors upstream (no generic_set production for SESSION AUTHORIZATION,
// gram.y:1764/:1774; oracle-verified 42601 on PG 18.3), so the wire fast
// paths must not apply them as role names — callers hand such statements to
// the parser-driven path for the genuine error instead. M0134-0155.
func setAuthzGenericSetForm(rest string) bool {
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, "=") {
		return true
	}
	return len(rest) >= 2 && strings.EqualFold(rest[:2], "to") &&
		(len(rest) == 2 || rest[2] == ' ' || rest[2] == '\t')
}

// splitSetFlattened is splitSet for the wire fast paths (simple and
// extended protocol), plus the flattening the grammar path applies: a value
// that parses as a var_list goes through flatten_set_variable_args —
// identifiers downcased, list elements joined with ", " and, for
// GUC_LIST_QUOTE variables, identifier-quoted; more than one element for a
// scalar variable is err. Anything else (DEFAULT, TIME ZONE's LOCAL and
// INTERVAL forms) keeps splitSet's value.
func splitSetFlattened(body string) (name, value string, ok bool, err error) {
	name, value, ok = splitSet(body)
	if !ok {
		return name, value, false, nil
	}
	if args, isList := parser.ParseSetArgList(splitSetRawValue(body)); isList && !isBareSetKeyword(args, "local") {
		value, err = misc.FlattenSetArgs(strings.ToLower(name), args)
	}
	return name, value, true, err
}

// isBareSetKeyword reports whether args is the single unquoted word kw.
// ParseSetArgList cannot tell an identifier from a string literal, so the
// raw-text callers check the text themselves when it matters; here a lone
// "local" is only ever SET TIME ZONE LOCAL (a reset upstream), which splitSet
// already handles.
func isBareSetKeyword(args []misc.SetArg, kw string) bool {
	return len(args) == 1 && args[0].Kind == misc.SetArgString && strings.EqualFold(args[0].Val, kw)
}

// splitSetRawValue returns the value text of a SET body — what follows the
// name and its optional '=' / TO — without splitSet's quote stripping.
func splitSetRawValue(body string) string {
	body = strings.TrimSpace(body)
	end := 0
	for end < len(body) && body[end] != ' ' && body[end] != '\t' && body[end] != '=' {
		end++
	}
	rest := strings.TrimSpace(body[end:])
	rest = strings.TrimPrefix(rest, "=")
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(strings.ToUpper(rest), "TO ") {
		rest = strings.TrimSpace(rest[3:])
	}
	return rest
}

// splitSet splits "name = value", "name TO value", or "name value" into
// (name, value). Quoted values strip the surrounding quotes; "DEFAULT"
// returns the boot value.
func splitSet(body string) (string, string, bool) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", "", false
	}
	// Find the first whitespace or '=' after the name.
	end := 0
	for end < len(body) && body[end] != ' ' && body[end] != '\t' && body[end] != '=' {
		end++
	}
	if end == 0 {
		return "", "", false
	}
	name := settingName(body[:end])
	rest := strings.TrimSpace(body[end:])
	rest = strings.TrimPrefix(rest, "=")
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(strings.ToUpper(rest), "TO ") {
		rest = strings.TrimSpace(rest[3:])
	}
	if rest == "" {
		return "", "", false
	}
	// Strip outer single quotes (and double them out per SQL spec).
	if strings.HasPrefix(rest, "'") && strings.HasSuffix(rest, "'") && len(rest) >= 2 {
		inner := rest[1 : len(rest)-1]
		inner = strings.ReplaceAll(inner, "''", "'")
		return name, inner, true
	}
	return name, rest, true
}

// settingName reads gram.y's var_name: identifiers separated by dots, folded to
// lower case unless quoted.
func settingName(text string) string {
	var b strings.Builder
	quoted := false
	for _, part := range strings.Split(text, `"`) {
		if quoted {
			b.WriteString(part)
		} else {
			b.WriteString(strings.ToLower(part))
		}
		quoted = !quoted
	}
	return b.String()
}

func (s *Server) respondSelectOne(w *libpq.FrameWriter) error {
	if err := w.WriteRowDescription([]libpq.FieldDescription{{
		Name:         "?column?",
		TableOID:     0,
		ColumnAttNum: 0,
		TypeOID:      oidInt4,
		TypeSize:     4,
		TypeModifier: -1,
		Format:       0, // text
	}}); err != nil {
		return err
	}
	if err := w.WriteDataRow([][]byte{[]byte("1")}); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("SELECT 1"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// errQueryErrorSent is a sentinel returned by writeQueryError when the
// ErrorResponse + ReadyForQuery pair was successfully written to the client.
// Callers that loop over statements (e.g. dispatchSimpleQueryViaExecutor)
// MUST check for this sentinel and NOT send an additional ReadyForQuery.
// The runPostStartupLoop MUST treat this as a "keep-going" signal (the
// client received a clean error response and is ready for the next query).
var errQueryErrorSent = errors.New("server: error response sent to client")

// errShutdownSent reports that a server stop ended the statement: the
// shutdown's own message (quickdie's notice, or die()'s FATAL) was sent
// instead of the statement's error, and the connection must close (the
// backend exits). See shutdownEndsStatement.
var errShutdownSent = errors.New("server: shutdown message sent to client")

// characterPosition turns pos, a byte offset into query counted from 1, into
// the count of characters that clients expect (parser_errposition).
func characterPosition(query string, pos int) int {
	if pos <= 0 || pos-1 > len(query) {
		return pos
	}
	return utf8.RuneCountInString(query[:pos-1]) + 1
}

// writeQueryError emits an ErrorResponse with the given SQLSTATE plus a
// trailing ReadyForQuery, matching how upstream finishes a failed simple
// Query (the parse error is reported and the connection stays open).
// extra fields (e.g. FieldPosition) are appended after the standard set.
//
// Returns errQueryErrorSent (not nil) on success so that callers in a
// multi-statement loop can detect the error-and-stop condition without
// sending a duplicate ReadyForQuery (M0097-0003 normalization fix).
func (s *Server) writeQueryError(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error {
	// A server stop interrupted the statement: the shutdown's message
	// replaces the statement's (cancellation) error.
	if err := s.shutdownEndsStatement(w, code); err != nil {
		return err
	}
	fields := []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "ERROR"},
		{Code: libpq.FieldSeverityNonLocal, Value: "ERROR"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: msg},
		{Code: libpq.FieldRoutine, Value: "postmaster.handleQuery"},
	}
	fields = append(fields, extra...)
	var detail, hint, errCtx string
	for i, f := range extra {
		switch f.Code {
		case libpq.FieldPosition:
			if p, err := strconv.Atoi(f.Value); err == nil {
				// The statement was parsed without its leading blanks
				// (handleQuery's TrimSpace); PG's cursor position counts
				// them, as it is an offset in the query string. M0150-0155.
				if p > 0 {
					p += len(w.Statement) - len(strings.TrimLeftFunc(w.Statement, unicode.IsSpace))
				}
				fields[len(fields)-len(extra)+i].Value = strconv.Itoa(characterPosition(w.Statement, p))
			}
		case libpq.FieldDetail:
			detail = f.Value
		case libpq.FieldHint:
			hint = f.Value
		case libpq.FieldWhere:
			errCtx = f.Value
		}
	}
	s.logStatementError(code, msg, detail, hint, errCtx)
	if err := w.WriteErrorResponse(fields); err != nil {
		return err
	}
	// afterError: an explicit transaction block that is erroring right now
	// reports 'E', even though dispatch marks connTxState failed only after
	// this returns errQueryErrorSent. See connTxState.wireStatus.
	if err := w.ReadyForQueryAfterError(); err != nil {
		return err
	}
	return errQueryErrorSent
}

// extractCString returns the C string at the start of buf (everything up to
// the first NUL). The buf is required to end in a NUL; the bytes after that
// NUL are ignored, matching upstream's exec_simple_query which only looks
// at the leading string.
func extractCString(buf []byte) (string, error) {
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i]), nil
		}
	}
	return "", errors.New("missing NUL terminator")
}

// isTransactionReadOnlyGUCStmt reports a SHOW, SET [SESSION | LOCAL] or RESET of a
// parameter that is a characteristic of the transaction (upper-cased
// statement text): only the executor has its state. A SET of
// default_text_search_config looks into the catalog.
// M0149-0009a, M0095-0004i12.
func isTransactionReadOnlyGUCStmt(upper string) bool {
	if !strings.HasPrefix(upper, "SHOW") && !strings.HasPrefix(upper, "SET") && !strings.HasPrefix(upper, "RESET") {
		return false // before the work below, which every statement would pay for
	}
	f := strings.Fields(strings.NewReplacer("=", " = ").Replace(upper))
	if len(f) < 2 {
		return false
	}
	switch f[0] {
	case "SHOW":
		// transaction_isolation is the live XactIsoLevel too, also spelled
		// SHOW TRANSACTION ISOLATION LEVEL (gram.y VariableShowStmt).
		// M0095-0004i12.
		switch strings.Trim(f[1], `"`) {
		case "TRANSACTION_READ_ONLY", "TRANSACTION_ISOLATION", "TRANSACTION_DEFERRABLE":
			return true
		case "TRANSACTION":
			return len(f) >= 4 && f[2] == "ISOLATION" && f[3] == "LEVEL"
		}
		return false
	case "RESET":
		return executor.IsXactSetting(strings.Trim(f[1], `"`))
	case "SET":
		i := 1
		if f[1] == "SESSION" || f[1] == "LOCAL" {
			i = 2
		}
		if i >= len(f) {
			return false
		}
		switch strings.Trim(f[i], `"`) {
		case "TRANSACTION_READ_ONLY", "TRANSACTION_ISOLATION", "TRANSACTION_DEFERRABLE", "DEFAULT_TEXT_SEARCH_CONFIG":
			return true
		}
		return false
	}
	return false
}
