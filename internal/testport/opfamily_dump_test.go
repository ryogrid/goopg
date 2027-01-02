package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_OpFamilyDump: 002_pg_dump's operator family and class objects dump
// as PG 18.3 dumps them. Built-in support functions (btint8sortsupport,
// btequalimage) resolve; their types follow assignProcTypes (the class's input
// type for btree functions 2 and 4); btadjustmembers makes optional functions
// and cross-type members loose family members, so pg_dump emits them in the
// family's ALTER OPERATOR FAMILY ... ADD; and a range type depends on its
// subtype_opclass, so the operator class is dumped first. Kept across a
// restart. M0110-0001t.
func TestPort_OpFamilyDump(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "opfamilydump")
	n.Start()
	n.SafePSQL("postgres", `create schema dump_test;
CREATE OPERATOR FAMILY dump_test.op_family USING btree;
CREATE OPERATOR CLASS dump_test.op_class FOR TYPE bigint USING btree FAMILY dump_test.op_family AS STORAGE bigint,
  OPERATOR 1 <(bigint,bigint), OPERATOR 2 <=(bigint,bigint), OPERATOR 3 =(bigint,bigint), OPERATOR 4 >=(bigint,bigint),
  OPERATOR 5 >(bigint,bigint), FUNCTION 1 btint8cmp(bigint,bigint), FUNCTION 2 btint8sortsupport(internal), FUNCTION 4 btequalimage(oid);
CREATE OPERATOR dump_test.~~ (PROCEDURE = int4eq, LEFTARG = int, RIGHTARG = int);
CREATE OPERATOR CLASS dump_test.op_class_custom FOR TYPE int USING btree AS OPERATOR 3 dump_test.~~;
CREATE TYPE dump_test.range_type_custom AS RANGE (subtype = int, subtype_opclass = dump_test.op_class_custom);
ALTER OPERATOR FAMILY dump_test.op_family USING btree ADD OPERATOR 1 <(bigint,int4), OPERATOR 2 <=(bigint,int4),
  OPERATOR 3 =(bigint,int4), OPERATOR 4 >=(bigint,int4), OPERATOR 5 >(bigint,int4), FUNCTION 1 (int4, int4) btint4cmp(int4,int4),
  FUNCTION 2 (int4, int4) btint4sortsupport(internal), FUNCTION 4 (int4, int4) btequalimage(oid);`)

	const family = "ALTER OPERATOR FAMILY dump_test.op_family USING btree ADD\n" +
		"    OPERATOR 1 <(bigint,integer) ,\n    OPERATOR 2 <=(bigint,integer) ,\n    OPERATOR 3 =(bigint,integer) ,\n" +
		"    OPERATOR 4 >=(bigint,integer) ,\n    OPERATOR 5 >(bigint,integer) ,\n" +
		"    FUNCTION 1 (integer, integer) btint4cmp(integer,integer) ,\n" +
		"    FUNCTION 2 (bigint, bigint) btint8sortsupport(internal) ,\n" +
		"    FUNCTION 2 (integer, integer) btint4sortsupport(internal) ,\n" +
		"    FUNCTION 4 (bigint, bigint) btequalimage(oid) ,\n" +
		"    FUNCTION 4 (integer, integer) btequalimage(oid);\n"
	const class = "CREATE OPERATOR CLASS dump_test.op_class\n    FOR TYPE bigint USING btree FAMILY dump_test.op_family AS\n" +
		"    OPERATOR 1 <(bigint,bigint) ,\n    OPERATOR 2 <=(bigint,bigint) ,\n    OPERATOR 3 =(bigint,bigint) ,\n" +
		"    OPERATOR 4 >=(bigint,bigint) ,\n    OPERATOR 5 >(bigint,bigint) ,\n" +
		"    FUNCTION 1 (bigint, bigint) btint8cmp(bigint,bigint);\n"
	check := func(when string) {
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x",
			"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
		if err != nil {
			t.Fatalf("%s: pg_dump: %v\n%s", when, err, out)
		}
		dump := string(out)
		for _, s := range []string{family, class} {
			if !strings.Contains(dump, s) {
				t.Errorf("%s: pg_dump lacks\n%s\n---- dump:\n%s", when, s, dump)
			}
		}
		opclass := strings.Index(dump, "CREATE OPERATOR CLASS dump_test.op_class_custom")
		rng := strings.Index(dump, "CREATE TYPE dump_test.range_type_custom AS RANGE")
		if opclass < 0 || rng < opclass {
			t.Errorf("%s: op_class_custom at %d, range_type_custom at %d", when, opclass, rng)
		}
	}
	check("after CREATE")
	n.Restart()
	check("after a restart")
}
