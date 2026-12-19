package executor

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// TestReplicationOriginFunctions: pg_replication_origin_advance sets the
// remote_lsn of a subscription's origin pg_<subid> — backwards too, as
// go_backward = true does — and pg_replication_origin_progress /
// pg_replication_origin_oid read it back. pg_createsubscriber's
// set_replication_progress calls advance before enabling the subscription,
// and the apply launcher starts streaming from that position.
// M0095-0004b6.
func TestReplicationOriginFunctions(t *testing.T) {
	ps := catalog.NewPubSub()
	sub, err := ps.CreateSubscriptionAsOwner("s", "host=x", []string{"p"}, "", false, 10, 16385)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &Context{PubSub: ps, TxnMgr: transam.NewManager()}
	origin := fmt.Sprintf("pg_%d", sub.OID)
	call := func(name string, args ...optimizer.Expr) (Datum, error) {
		return evalFuncCall(&optimizer.FuncCall{Name: name, Args: args}, nil, ctx)
	}
	str := func(s string) optimizer.Expr { return &optimizer.StringConst{Value: s} }

	if d, err := call("pg_replication_origin_progress", str(origin), &optimizer.BooleanConst{Value: false}); err != nil || !d.IsNull() {
		t.Fatalf("progress before advance = %v, %v; want NULL", d, err)
	}
	if _, err := call("pg_replication_origin_advance", str(origin), str("0/3000060")); err != nil {
		t.Fatal(err)
	}
	if d, err := call("pg_replication_origin_progress", str(origin), &optimizer.BooleanConst{Value: true}); err != nil || d.StringValue() != "0/3000060" {
		t.Fatalf("progress = %v, %v; want 0/3000060", d, err)
	}
	// go_backward = true: an earlier position replaces a later one.
	if _, err := call("pg_replication_origin_advance", str(origin), str("0/2000000")); err != nil {
		t.Fatal(err)
	}
	if remote, ok := ctx.TxnMgr.ReplOriginProgress(ReplOriginID(sub.OID)); !ok || remote != 0x2000000 {
		t.Fatalf("store remote_lsn = %X, %v", remote, ok)
	}
	if d, err := call("pg_replication_origin_oid", str(origin)); err != nil || d.Int != int64(ReplOriginID(sub.OID)) {
		t.Fatalf("oid = %v, %v", d, err)
	}
	if d, err := call("pg_replication_origin_oid", str("nope")); err != nil || !d.IsNull() {
		t.Fatalf("oid of unknown origin = %v, %v; want NULL", d, err)
	}
	if _, err := call("pg_replication_origin_advance", str("nope"), str("0/1")); err == nil || !strings.Contains(err.Error(), `replication origin "nope" does not exist`) {
		t.Fatalf("advance of unknown origin: %v", err)
	}
	ctx.IsStandby = true
	if _, err := call("pg_replication_origin_advance", str(origin), str("0/1")); err == nil || !strings.Contains(err.Error(), "during recovery") {
		t.Fatalf("advance during recovery: %v", err)
	}
}
