package executor

import (
	"strings"
	"testing"
)

// TestHstoreIn pins hstore_in + hstore_out (contrib/hstore/hstore_io.c,
// M0149-0046f) against PG 18.3 answers: pairs sorted by key length then
// bytes, the first of a duplicate key kept, an unquoted null (any case) is
// NULL while "NULL" quoted is the string, '"' and '\' backslash-escaped on
// output, the empty hstore is "", and the two syntax-error texts.
func TestHstoreIn(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`b=>2, a=>1, a=>3, c=>NULL`, `"a"=>"1", "b"=>"2", "c"=>NULL`},
		{`"a"=>"1"`, `"a"=>"1"`},
		{`"yellow horse"=>"moaned"`, `"yellow horse"=>"moaned"`},
		{`"123"=>"321"`, `"123"=>"321"`},
		{``, ``},
		{`a=>null, b=>"NULL"`, `"a"=>NULL, "b"=>"NULL"`},
		{`a=>1,`, `"a"=>"1"`},
		{`zzz=>foo, a=>"x\"y"`, `"a"=>"x\"y", "zzz"=>"foo"`},
		{`k => v`, `"k"=>"v"`},
	} {
		got, err := hstoreIn(tc.in, 0)
		if err != nil {
			t.Fatalf("hstoreIn(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("hstoreIn(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{`a=>`, "syntax error in hstore: unexpected end of string"},
		{` a = > 1 `, `syntax error in hstore, near " " at position 4`},
		{`yellow horse=>moaned`, `syntax error in hstore, near "h" at position 7`},
	} {
		_, err := hstoreIn(tc.in, 0)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("hstoreIn(%q) err = %v, want %q", tc.in, err, tc.want)
		}
	}
}

// TestHstoreBinary: hstore_send's bytes of PostgreSQL 18.3 and hstore_recv's errors.
func TestHstoreBinary(t *testing.T) {
	const wire = "\x00\x00\x00\x02\x00\x00\x00\x01a\xff\xff\xff\xff\x00\x00\x00\x01b\x00\x00\x00\x012"
	b, err := hstoreSend(`"a"=>NULL, "b"=>"2"`)
	if err != nil || string(b) != wire {
		t.Errorf("send: %q %v", b, err)
	}
	for _, c := range []struct{ in, want, code string }{
		{wire, `"a"=>NULL, "b"=>"2"`, ""},
		{"\x00\x00\x00\x00", "", ""},
		{"\x00\x00\x00\x02\x00\x00\x00\x01a\x00\x00\x00\x011\x00\x00\x00\x01a\x00\x00\x00\x012", `"a"=>"1"`, ""},
		{"\x00\x00\x00\x01\xff\xff\xff\xff\xff\xff\xff\xff", "", "22004"},
		{"\xff\xff\xff\xff", "", "54000"},
		{"\x7f\xff\xff\xff", "", "54000"},
		{wire[:20], "", "08P01"},
		{wire + "x", "", "22P03"},
		{"\x00\x00\x00\x01\x00\x00\x00\x01\xc3\xff\xff\xff\xff", "", "22021"},
	} {
		got, err := hstoreRecv([]byte(c.in))
		code := ""
		if ee, ok := err.(*ExecError); ok {
			code = ee.Code
		}
		if got != c.want || code != c.code {
			t.Errorf("recv %q: %q %v", c.in, got, err)
		}
	}
}
