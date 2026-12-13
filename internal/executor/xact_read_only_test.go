package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestXactReadOnlyChecks pins the read-only gates against PG 18.3
// (M0149-0009a): PreventCommandIfReadOnly / PreventCommandDuringRecovery
// texts, ExecCheckXactReadOnly's temp-table exemption (none on a standby),
// default_transaction_read_only for an implicit transaction, and
// ClassifyUtilityCommandAsReadOnly's three classes.
func TestXactReadOnlyChecks(t *testing.T) {
	msg := func(err error) string {
		var ee *ExecError
		if !errors.As(err, &ee) {
			if err != nil {
				return "?" + err.Error()
			}
			return ""
		}
		return ee.Code + ":" + ee.Message
	}
	primary := &Context{}
	standby := &Context{IsStandby: true}
	defaultRO := &Context{GetSetting: func(name string) (string, bool) {
		return "on", name == "default_transaction_read_only"
	}}
	temp := &catalog.Table{Name: "tt", Temp: true}
	perm := &catalog.Table{Name: "t"}

	for _, tc := range []struct {
		name string
		got  error
		want string
	}{
		{"primary write", checkXactReadOnlyTarget(primary, "INSERT", perm), ""},
		{"nil ctx", checkXactReadOnlyTarget(nil, "INSERT", perm), ""},
		{"standby write", checkXactReadOnlyTarget(standby, "INSERT", perm), "25006:cannot execute INSERT in a read-only transaction"},
		{"standby temp write", checkXactReadOnlyTarget(standby, "INSERT", temp), "25006:cannot execute INSERT in a read-only transaction"},
		{"default RO write", checkXactReadOnlyTarget(defaultRO, "UPDATE", perm), "25006:cannot execute UPDATE in a read-only transaction"},
		{"default RO temp write", checkXactReadOnlyTarget(defaultRO, "UPDATE", temp), ""},
		{"standby COPY FROM", checkCopyFromReadOnly(standby, perm), "25006:cannot execute COPY during recovery"},
		{"default RO COPY FROM", checkCopyFromReadOnly(defaultRO, perm), "25006:cannot execute COPY FROM in a read-only transaction"},
		{"standby DDL", checkUtilityReadOnly(standby, &parser.CreateTableStmt{}, "CREATE TABLE"), "25006:cannot execute CREATE TABLE in a read-only transaction"},
		{"standby VACUUM", checkUtilityReadOnly(standby, &parser.VacuumStmt{}, "VACUUM"), "25006:cannot execute VACUUM during recovery"},
		{"default RO VACUUM", checkUtilityReadOnly(defaultRO, &parser.VacuumStmt{}, "VACUUM"), ""},
		{"standby SET", checkUtilityReadOnly(standby, &parser.SetStmt{}, "SET"), ""},
		{"standby DO", checkUtilityReadOnly(standby, &parser.DoStmt{}, "DO"), ""},
		{"standby LOCK ACCESS SHARE", checkUtilityReadOnly(standby, &parser.LockTableStmt{Mode: "AccessShareLock"}, "LOCK TABLE"), ""},
		{"standby LOCK default mode", checkUtilityReadOnly(standby, &parser.LockTableStmt{}, "LOCK TABLE"), "25006:cannot execute LOCK TABLE during recovery"},
		{"standby LOCK ROW EXCLUSIVE", checkUtilityReadOnly(standby, &parser.LockTableStmt{Mode: "RowExclusiveLock"}, "LOCK TABLE"), ""},
		{"standby LOCK SHARE", checkUtilityReadOnly(standby, &parser.LockTableStmt{Mode: "ShareLock"}, "LOCK TABLE"), "25006:cannot execute LOCK TABLE during recovery"},
		{"primary DDL", checkUtilityReadOnly(primary, &parser.CreateTableStmt{}, "CREATE TABLE"), ""},
	} {
		if got := msg(tc.got); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	if ro, err := beginReadOnlyMode(standby, false, true); msg(err) != "0A000:cannot set transaction read-write mode during recovery" || !ro {
		t.Errorf("standby BEGIN READ WRITE: ro=%v err=%v", ro, err)
	}
	if ro, err := beginReadOnlyMode(defaultRO, false, true); err != nil || ro {
		t.Errorf("default RO BEGIN READ WRITE: ro=%v err=%v", ro, err)
	}
	if ro, err := beginReadOnlyMode(defaultRO, false, false); err != nil || !ro {
		t.Errorf("default RO BEGIN: ro=%v err=%v", ro, err)
	}
	if ro, err := beginReadOnlyMode(primary, false, false); err != nil || ro {
		t.Errorf("primary BEGIN: ro=%v err=%v", ro, err)
	}
}
