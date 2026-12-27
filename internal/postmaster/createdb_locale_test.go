package postmaster

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestCreateDatabaseLocaleChecks pins dbcommands.c createdb's locale-provider
// checks (scripts/t/020_createdb.pl tests 14–25) against a libc template, as
// every goopg database is. M0095-0004m2.
func TestCreateDatabaseLocaleChecks(t *testing.T) {
	for _, c := range []struct {
		sql, enc, want string // want "" = accepted
	}{
		{`CREATE DATABASE foobar4 LOCALE_PROVIDER icu TEMPLATE template0;`, "UTF8", "LOCALE or ICU_LOCALE must be specified"},
		{`CREATE DATABASE f LOCALE_PROVIDER icu ICU_LOCALE 'en' TEMPLATE template0;`, "UTF8", "ICU is not supported in this build"},
		{`CREATE DATABASE f LOCALE_PROVIDER icu ICU_LOCALE 'en' TEMPLATE template0;`, "SQL_ASCII", `encoding "SQL_ASCII" is not supported with ICU provider`},
		{`CREATE DATABASE tbuiltin1 LOCALE_PROVIDER builtin TEMPLATE template0;`, "UTF8", "LOCALE or BUILTIN_LOCALE must be specified"},
		{`CREATE DATABASE tbuiltin2 LOCALE_PROVIDER builtin LOCALE 'C' TEMPLATE template0;`, "UTF8", ""},
		{`CREATE DATABASE tbuiltin5 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF8' TEMPLATE template0;`, "UTF8", ""},
		{`CREATE DATABASE tbuiltin6 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' TEMPLATE template0;`, "LATIN1", `encoding "LATIN1" does not match locale "C.UTF-8"`},
		{`CREATE DATABASE b LOCALE_PROVIDER builtin BUILTIN_LOCALE 'xx' TEMPLATE template0;`, "UTF8", `invalid locale name "xx" for builtin provider`},
		{`CREATE DATABASE tbuiltin7 LOCALE_PROVIDER builtin LOCALE 'C' ICU_LOCALE 'en' TEMPLATE template0;`, "UTF8", "ICU locale cannot be specified unless locale provider is ICU"},
		{`CREATE DATABASE tbuiltin8 LOCALE_PROVIDER builtin LOCALE 'C' ICU_RULES '""' TEMPLATE template0;`, "UTF8", "ICU rules cannot be specified unless locale provider is ICU"},
		{`CREATE DATABASE l BUILTIN_LOCALE 'C' TEMPLATE template0;`, "UTF8", "BUILTIN_LOCALE cannot be specified unless locale provider is builtin"},
		{`CREATE DATABASE tbuiltin9 LOCALE_PROVIDER builtin LOCALE 'C' TEMPLATE template1;`, "UTF8", "new locale provider (builtin) does not match locale provider of the template database (libc)"},
		{`CREATE DATABASE foobar2 LOCALE 'C' ENCODING 'LATIN1' TEMPLATE template0;`, "LATIN1", ""},
	} {
		tmpl := createDatabaseTemplateName(c.sql)
		prov, err := createDatabaseLocaleProvider(c.sql)
		if err == nil {
			_, err = checkCreateDatabaseLocale(c.sql, tmpl, catalog.DefaultLocale, prov, c.enc)
		}
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected %v", c.sql, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: err = %v, want %q", c.sql, err, c.want)
		}
	}
	if _, err := createDatabaseLocaleProvider(`CREATE DATABASE x LOCALE_PROVIDER xyz;`); err == nil || !strings.Contains(err.Error(), "unrecognized locale provider: xyz") {
		t.Errorf("invalid provider: %v", err)
	}
}

// TestCreateDatabaseLCNames pins createdb's check_locale of LC_COLLATE /
// LC_CTYPE, check_encoding_locale_matches and the template compatibility of
// the two settings (scripts/t/020_createdb.pl tests 34 and 37 send a quoted
// injection attempt as the locale name). M0095-0004m4.
func TestCreateDatabaseLCNames(t *testing.T) {
	for _, c := range []struct {
		sql, enc, want, hint string // want "" = accepted
	}{
		{`CREATE DATABASE foobar2 LC_COLLATE 'foo''; SELECT ''1';`, "UTF8", `invalid LC_COLLATE locale name: "foo'; SELECT '1"`, ""},
		{`CREATE DATABASE foobar2 LC_CTYPE 'foo''; SELECT ''1';`, "UTF8", `invalid LC_CTYPE locale name: "foo'; SELECT '1"`, ""},
		{`CREATE DATABASE b LOCALE_PROVIDER builtin LOCALE 'PG_UNICODE_FAST' TEMPLATE template0;`, "UTF8", `invalid LC_COLLATE locale name: "PG_UNICODE_FAST"`, "use BUILTIN_LOCALE"},
		{`CREATE DATABASE b LOCALE_PROVIDER builtin BUILTIN_LOCALE 'PG_UNICODE_FAST' TEMPLATE template0;`, "UTF8", "", ""},
		{`CREATE DATABASE c LC_COLLATE 'POSIX' LC_CTYPE 'C';`, "UTF8", "", ""},
		{`CREATE DATABASE c LOCALE 'C.UTF-8';`, "UTF8", "new collation (C.UTF-8) is incompatible with the collation of the template database (C)", "use template0"},
		{`CREATE DATABASE c LC_CTYPE 'C.UTF-8' TEMPLATE template1;`, "UTF8", "new LC_CTYPE (C.UTF-8) is incompatible with the LC_CTYPE of the template database (C)", ""},
		{`CREATE DATABASE c LOCALE 'C.UTF-8' TEMPLATE template0;`, "UTF8", "", ""},
		{`CREATE DATABASE c LOCALE 'C.UTF-8' ENCODING 'LATIN1' TEMPLATE template0;`, "LATIN1", `encoding "LATIN1" does not match locale "C.UTF-8"`, ""},
		{`CREATE DATABASE c LOCALE 'C.UTF-8' ENCODING 'SQL_ASCII' TEMPLATE template0;`, "SQL_ASCII", "", ""},
	} {
		tmpl := createDatabaseTemplateName(c.sql)
		prov, err := createDatabaseLocaleProvider(c.sql)
		if err == nil {
			_, err = checkCreateDatabaseLocale(c.sql, tmpl, catalog.DefaultLocale, prov, c.enc)
		}
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected %v", c.sql, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: err = %v, want %q", c.sql, err, c.want)
		case c.hint != "":
			if e, ok := err.(*databaseDDLError); !ok || !strings.Contains(e.hint, c.hint) {
				t.Errorf("%s: hint = %v, want %q", c.sql, err, c.hint)
			}
		}
	}
}
