package executor

import (
	"fmt"
	"strconv"

	"github.com/goopg/goopg/internal/optimizer"
)

// Replication-origin SQL functions (postgres/src/backend/replication/logical/
// origin.c). goopg's origins are the ones CREATE SUBSCRIPTION makes — one
// pg_<subid> per subscription, roident ReplOriginID(subid) — and their
// progress lives in transam's replication-state store, which the apply
// launcher reads its start position from. M0095-0004b6.

// replOriginCheckPrerequisites is replorigin_check_prerequisites.
func replOriginCheckPrerequisites(ctx *Context, checkOrigins, recoveryOK bool) error {
	if checkOrigins && replOriginMaxActive(ctx) == 0 {
		return &ExecError{Code: "55000",
			Message: `cannot query or manipulate replication origin when "max_active_replication_origins" is 0`}
	}
	if !recoveryOK && ctx.IsStandby {
		return &ExecError{Code: "55000", Message: "cannot manipulate replication origins during recovery"}
	}
	return nil
}

// replOriginMaxActive is max_active_replication_origins (default 10).
func replOriginMaxActive(ctx *Context) int {
	if ctx.GetSetting != nil {
		if v, ok := ctx.GetSetting("max_active_replication_origins"); ok {
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return 10
}

// replOriginByName is replorigin_by_name: the roident of the origin called
// name, from the subscriptions that own goopg's origins.
func replOriginByName(ctx *Context, name string) (uint16, bool) {
	if ctx.PubSub == nil {
		return 0, false
	}
	for _, sub := range ctx.PubSub.Subscriptions() {
		if fmt.Sprintf("pg_%d", sub.OID) == name {
			return ReplOriginID(sub.OID), true
		}
	}
	return 0, false
}

func replOriginNotFound(name string) error {
	return &ExecError{Code: "42704", Message: fmt.Sprintf("replication origin %q does not exist", name)}
}

// evalReplOriginArgs evaluates the call's arguments; null reports a NULL one
// (every origin function is STRICT).
func evalReplOriginArgs(x *optimizer.FuncCall, slot SlotView, ctx *Context, n int, fn string) (args []Datum, null bool, err error) {
	if len(x.Args) != n {
		return nil, false, &ExecError{Code: "42883", Message: fmt.Sprintf("function %s does not exist", fn)}
	}
	args = make([]Datum, n)
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return nil, false, err
		}
		if d.IsNull() {
			null = true
		}
		args[i] = d
	}
	return args, null, nil
}

// evalPgReplicationOriginAdvance is pg_replication_origin_advance(node_name
// text, lsn pg_lsn): replorigin_advance(node, lsn, InvalidXLogRecPtr,
// go_backward = true, wal_log = true) — the origin's remote_lsn becomes lsn,
// even when that is behind it.
func evalPgReplicationOriginAdvance(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args, null, err := evalReplOriginArgs(x, slot, ctx, 2, "pg_replication_origin_advance")
	if err != nil {
		return Datum{}, err
	}
	if null {
		return NullDatum, nil
	}
	if err := replOriginCheckPrerequisites(ctx, true, false); err != nil {
		return Datum{}, err
	}
	lsn, perr := parsePgLSN(args[1].StringValue())
	if perr != nil {
		return Datum{}, &ExecError{Code: "22P02",
			Message: fmt.Sprintf("invalid input syntax for type pg_lsn: \"%s\"", args[1].StringValue())}
	}
	name := args[0].StringValue()
	id, ok := replOriginByName(ctx, name)
	if !ok {
		return Datum{}, replOriginNotFound(name)
	}
	if ctx.TxnMgr == nil {
		return Datum{}, &ExecError{Code: "0A000", Message: "replication origins are not available in this context"}
	}
	if !ctx.TxnMgr.SetReplOriginRemote(id, lsn, true, replOriginMaxActive(ctx)) {
		return Datum{}, &ExecError{Code: "53400",
			Message: `could not find free replication state, increase "max_active_replication_origins"`}
	}
	return NullDatum, nil
}

// evalPgReplicationOriginOid is pg_replication_origin_oid(node_name text):
// the origin's roident, NULL when there is none.
func evalPgReplicationOriginOid(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args, null, err := evalReplOriginArgs(x, slot, ctx, 1, "pg_replication_origin_oid")
	if err != nil || null {
		return NullDatum, err
	}
	if err := replOriginCheckPrerequisites(ctx, false, true); err != nil {
		return Datum{}, err
	}
	id, ok := replOriginByName(ctx, args[0].StringValue())
	if !ok {
		return NullDatum, nil
	}
	return NewIntDatum(int64(id)), nil
}

// evalPgReplicationOriginProgress is pg_replication_origin_progress(node_name
// text, flush bool): the origin's remote_lsn, NULL when it has none.
func evalPgReplicationOriginProgress(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args, null, err := evalReplOriginArgs(x, slot, ctx, 2, "pg_replication_origin_progress")
	if err != nil || null {
		return NullDatum, err
	}
	if err := replOriginCheckPrerequisites(ctx, true, true); err != nil {
		return Datum{}, err
	}
	name := args[0].StringValue()
	id, ok := replOriginByName(ctx, name)
	if !ok {
		return Datum{}, replOriginNotFound(name)
	}
	if ctx.TxnMgr == nil {
		return NullDatum, nil
	}
	remote, ok := ctx.TxnMgr.ReplOriginProgress(id)
	if !ok || remote == 0 {
		return NullDatum, nil
	}
	return NewStringDatum(formatPgLSN(remote)), nil
}
