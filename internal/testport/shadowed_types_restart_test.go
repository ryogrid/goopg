package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ShadowedTypesRestart: types and a table of a user with names of built-in types
// are the same ones after a restart, in columns, domains, functions and defaults.
func TestPort_ShadowedTypesRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `
		CREATE SCHEMA s2;
		CREATE TYPE s2.box AS ENUM ('q', 'a', 'z');
		CREATE TYPE public.int4 AS (a int, b text);
		CREATE DOMAIN s2.date AS int CHECK (value > 0);
		CREATE DOMAIN s2.text AS int4[];
		CREATE TYPE s2.numrange AS RANGE (subtype = text);
		CREATE TABLE s2.path (p int, q s2.date);
		CREATE DOMAIN public.name AS s2.box DEFAULT 'a';
		CREATE TYPE s2.json AS (a s2.date, b public.name, c s2.path, d s2.numrange);
		CREATE TABLE t (id int, a public.int4, b s2.box DEFAULT 'z', c s2.date, d s2.text, e s2.numrange, f s2.path, g public.name,
			h s2.json, i s2.box[], j s2.date[], k public.int4[], l json, m date, n box);
		INSERT INTO t VALUES (1, '(1,x)', 'a', 3, '{1,2}', '[a,c)', '(1,2)', 'z', '(4,a,"(1,2)","[a,b)")', '{a,q}', '{1,2}', '{"(1,y)"}',
			'{"a":1}', '2020-01-02', '(1,1),(0,0)');
		CREATE FUNCTION f(x s2.json, y public.name DEFAULT 'z', z s2.date DEFAULT 7) RETURNS TABLE (r s2.box, u public.int4) LANGUAGE plpgsql
			AS $$ DECLARE v s2.path := x.c; BEGIN r := y; u := row(v.p + z, 'k'); RETURN NEXT; END $$;
		CREATE FUNCTION g(x json, y name, z date) RETURNS text LANGUAGE sql AS $$ SELECT 'built-in'::text $$;
		CREATE CAST (s2.path AS s2.box) WITH INOUT;
		CREATE VIEW v AS SELECT b, h, 'a'::s2.box q, f FROM t WHERE c = 3::s2.date`)
	const state = `
		SELECT string_agg(format_type(atttypid, atttypmod), ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 't'::regclass AND attnum > 0;
		SELECT * FROM t;
		SELECT * FROM v;
		SELECT (h).a, (h).c, (f).p, (a).b, b > 'q' FROM t;
		SELECT * FROM f('(4,a,"(1,2)","[a,b)")');
		SELECT g('{}', 'a', '2020-01-01');
		SELECT castsource::regtype, casttarget::regtype FROM pg_cast WHERE oid >= 16384 ORDER BY oid;
		SELECT typbasetype::regtype FROM pg_type WHERE oid IN ('public.name'::regtype, 's2.text'::regtype) ORDER BY 1;
		BEGIN;
		INSERT INTO t (id) VALUES (2);
		SELECT b, g, pg_typeof(b) FROM t ORDER BY b;
		ROLLBACK`
	const want = `integer,public.int4,s2.box,s2.date,s2.text,s2.numrange,s2.path,public.name,s2."json",s2.box[],s2.date[],public.int4[],json,date,box
1|(1,x)|a|3|{1,2}|[a,c)|(1,2)|z|(4,a,"(1,2)","[a,b)")|{a,q}|{1,2}|{"(1,y)"}|{"a":1}|2020-01-02|(1,1),(0,0)
a|(4,a,"(1,2)","[a,b)")|a|(1,2)
4|(1,2)|1|x|t
z|(8,k)
built-in
s2.numrange|s2.nummultirange
s2.path|s2.box
integer[]
s2.box
a|z|s2.box
z|a|s2.box`
	for _, when := range []string{"created", "after a restart", "after two restarts"} {
		if got := n.SafePSQL("postgres", state); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
		if _, err := n.PSQL("postgres", "INSERT INTO t (c) VALUES (-1)"); err == nil {
			t.Errorf("%s: the constraint of the domain is not checked", when)
		}
		n.Restart()
	}
}
