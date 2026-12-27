package replication

import "context"
import "testing"

type fakeTxn struct {
	block, rr, ro, snap, sub bool
}

func (f fakeTxn) InTransactionBlock() bool { return f.block }
func (f fakeTxn) RepeatableRead() bool     { return f.rr }
func (f fakeTxn) ReadOnly() bool           { return f.ro }
func (f fakeTxn) SnapshotSet() bool        { return f.snap }
func (f fakeTxn) InSubtransaction() bool   { return f.sub }
func (f fakeTxn) PinSnapshotAt(context.Context, func() uint64) (uint64, error) {
	return 0, nil
}

// TestSnapshotActionError: CreateReplicationSlot's SNAPSHOT preconditions,
// in walsender.c's order and with its texts (M0149-0069a1).
func TestSnapshotActionError(t *testing.T) {
	const use = "CREATE_REPLICATION_SLOT ... (SNAPSHOT 'use')"
	ok := fakeTxn{block: true, rr: true, ro: true}
	for _, c := range []struct {
		name   string
		txn    TxnSession
		action string
		want   string
	}{
		{"use, no session", nil, "use", use + " must be called inside a transaction"},
		{"use, no block", fakeTxn{rr: true, ro: true}, "use", use + " must be called inside a transaction"},
		{"use, read committed", fakeTxn{block: true, ro: true, sub: true}, "use", use + " must be called in REPEATABLE READ isolation mode transaction"},
		{"use, read write", fakeTxn{block: true, rr: true, snap: true}, "use", use + " must be called in a read-only transaction"},
		{"use, after a query", fakeTxn{block: true, rr: true, ro: true, snap: true, sub: true}, "use", use + " must be called before any query"},
		{"use, subtransaction", fakeTxn{block: true, rr: true, ro: true, sub: true}, "use", use + " must not be called in a subtransaction"},
		{"use, ok", ok, "use", ""},
		{"export, in block", ok, "export", "CREATE_REPLICATION_SLOT ... (SNAPSHOT 'export') must not be called inside a transaction"},
		{"export, no block", nil, "export", ""},
		{"nothing, in block", ok, "nothing", ""},
	} {
		if got := snapshotActionError(c.txn, c.action); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
