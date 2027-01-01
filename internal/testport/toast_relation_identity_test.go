package testport

import (
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ToastRelationIdentity: a TOAST relation and its index have OIDs of
// their own from the OID counter, each with the file of the same number, as
// create_toast_table gives them — also when a rewrite makes the table's first
// TOAST relation. VACUUM FULL keeps both OIDs and gives both new file numbers
// (swap_toast_by_content). The values stay readable, and all of it survives a
// restart. M0150-0088 found the table's OID plus 100000000 / 200000000.
func TestPort_ToastRelationIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "toastident")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE big (id int, t text)")
	n.SafePSQL("postgres", "ALTER TABLE big ALTER t SET STORAGE EXTERNAL")
	n.SafePSQL("postgres", "INSERT INTO big SELECT g, repeat(md5(g::text), 400) FROM generate_series(1, 3) g")
	n.SafePSQL("postgres", "CREATE TABLE late (id int, a int)")
	n.SafePSQL("postgres", "INSERT INTO late VALUES (1, 7)")
	n.SafePSQL("postgres", "ALTER TABLE late ALTER a TYPE text USING repeat(md5(a::text), 500)")

	// relfilenode, reltoastrelid, TOAST relfilenode, TOAST index OID, its relfilenode
	ident := func(rel string) []int {
		out := n.SafePSQL("postgres", `SELECT c.relfilenode, c.reltoastrelid, t.relfilenode, i.indexrelid, ic.relfilenode
			FROM pg_class c JOIN pg_class t ON t.oid = c.reltoastrelid JOIN pg_index i ON i.indrelid = t.oid
			JOIN pg_class ic ON ic.oid = i.indexrelid WHERE c.relname = '`+rel+`'`)
		var v []int
		for _, f := range strings.Split(out, "|") {
			x, err := strconv.Atoi(f)
			if err != nil {
				t.Fatalf("%s identity %q", rel, out)
			}
			v = append(v, x)
		}
		return v
	}
	const synthetic = 100000000
	for _, rel := range []string{"big", "late"} {
		v := ident(rel)
		if v[1] >= synthetic || v[3] >= synthetic || v[2] != v[1] || v[4] != v[3] || v[3] != v[1]+1 {
			t.Errorf("%s: (relfilenode, reltoastrelid, toast file, index, index file) = %v; want counter OIDs, index after relation, file = OID", rel, v)
		}
	}
	before := ident("big")
	n.SafePSQL("postgres", "VACUUM FULL big")
	after := ident("big")
	if after[1] != before[1] || after[3] != before[3] || after[2] == before[2] || after[4] == before[4] || after[2] >= synthetic || after[4] >= synthetic {
		t.Errorf("VACUUM FULL: before %v, after %v; want the OIDs kept and new counter file numbers", before, after)
	}
	const values = "SELECT string_agg(id || ':' || length(t) || ':' || md5(t), ',' ORDER BY id) FROM big"
	want := n.SafePSQL("postgres", values)
	lateWant := n.SafePSQL("postgres", "SELECT length(a) || ':' || md5(a) FROM late")
	n.Restart()
	if got := ident("big"); joinInts(got) != joinInts(after) {
		t.Errorf("big after restart: %v, want %v", got, after)
	}
	if got := n.SafePSQL("postgres", values); got != want || !strings.Contains(got, "1:12800:") {
		t.Errorf("big values after restart: %q, want %q", got, want)
	}
	if got := n.SafePSQL("postgres", "SELECT length(a) || ':' || md5(a) FROM late"); got != lateWant || !strings.HasPrefix(got, "16000:") {
		t.Errorf("late value after restart: %q, want %q", got, lateWant)
	}
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, x := range v {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, " ")
}
