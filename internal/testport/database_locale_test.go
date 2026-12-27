package testport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// The character types come from the locale of the database, in plans and in PL/pgSQL.
const databaseLocaleScript = `select datname, datcollate, datctype, datlocprovider, datlocale from pg_database order by 1;
select upper('ä'), initcap('ärger'), 'ä' ilike 'Ä', 'ä' ~* 'Ä', 'ä' ~ '\w', upper('ä' collate "C"), upper('ä' collate pg_c_utf8), casefold('Ä');
create table t(a text);
insert into t values ('äÖ'), ('Ab');
select upper(a), lower(a), initcap(a), a ilike 'äö', a ~* 'ÄÖ', regexp_replace(a, '\W', '.', 'g'), (select upper(a)) from t;
create index on t (lower(a));
set enable_seqscan = off;
select a from t where lower(a) = 'ab';
do $$ begin raise notice '% % %', upper('äa'), 'Ä' ilike 'ä', initcap('äa'); end $$;
create database d1 template template0 locale 'C';
create database d2 template template0 locale 'C.UTF-8';
create database d3 template template0 locale_provider builtin builtin_locale 'C.UTF8' locale 'C';
create database d4 template d3;
create database d5 template template0 locale_provider builtin locale 'C';
create database d6 template d5 locale_provider libc;
select datname, datcollate, datctype, datlocprovider, datlocale from pg_database order by 1;
\c d1
select upper('ä'), 'ä' ilike 'Ä';
\c d2
select upper('ä'), 'ä' ilike 'Ä';
\c d4
select upper('ä'), 'ä' ilike 'Ä';
\c d5
select upper('ä'), 'ä' ilike 'Ä';
`

func TestPort_DatabaseLocale(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	script := filepath.Join(t.TempDir(), "script.sql")
	if err := os.WriteFile(script, []byte(databaseLocaleScript), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, locale := range []string{"C", "C.UTF-8"} {
		t.Run(locale, func(t *testing.T) {
			var got [2]string
			for i, kind := range pgAndGoopg {
				n := kind.new(t, repo, kind.name, "--encoding=UTF8", "--locale="+locale)
				n.Start()
				cmd := n.PSQLCommandsCmd(n.ConnStr())
				cmd.Args = append(cmd.Args, "-q", "-a", "-c", "\\encoding utf8", "-f", script)
				out, _ := cmd.CombinedOutput()
				got[i] = psqlNoise.ReplaceAllString(string(out), "")
				n.Stop("fast")
			}
			if got[0] != got[1] {
				t.Errorf("output differs from PostgreSQL's:\n%s", scriptDiff(t, got[0], got[1]))
			}
		})
	}
}
