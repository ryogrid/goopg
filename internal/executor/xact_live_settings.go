package executor

import "strings"

// liveXactSetting returns the value of a GUC that PostgreSQL binds to the
// running transaction's state rather than to a stored setting:
// transaction_isolation shows XactIsoLevel (fixed at StartTransaction from
// default_transaction_isolation, or by BEGIN / SET TRANSACTION ISOLATION
// LEVEL) and transaction_read_only shows XactReadOnly (guc_tables.c binds
// both GUCs to those variables). SHOW and current_setting() both read them
// through here. ok is false for every other name. M0095-0004i12.
func liveXactSetting(ctx *Context, name string) (string, bool) {
	if ctx == nil {
		return "", false
	}
	switch strings.ToLower(name) {
	case "transaction_isolation":
		if ctx.Tx.Handle == 0 {
			return "", false
		}
		return ctx.Tx.Isolation.String(), true
	case "transaction_read_only":
		return onOff(XactReadOnly(ctx)), true
	case "transaction_deferrable":
		return onOff(ctx.XactModes().Deferrable), true
	}
	return "", false
}
