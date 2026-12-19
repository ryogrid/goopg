package postmaster

import (
	"strings"
	"testing"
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
		{`CREATE DATABASE b LOCALE_PROVIDER builtin LOCALE 'xx' TEMPLATE template0;`, "UTF8", `invalid locale name "xx" for builtin provider`},
		{`CREATE DATABASE tbuiltin7 LOCALE_PROVIDER builtin LOCALE 'C' ICU_LOCALE 'en' TEMPLATE template0;`, "UTF8", "ICU locale cannot be specified unless locale provider is ICU"},
		{`CREATE DATABASE tbuiltin8 LOCALE_PROVIDER builtin LOCALE 'C' ICU_RULES '""' TEMPLATE template0;`, "UTF8", "ICU rules cannot be specified unless locale provider is ICU"},
		{`CREATE DATABASE l BUILTIN_LOCALE 'C' TEMPLATE template0;`, "UTF8", "BUILTIN_LOCALE cannot be specified unless locale provider is builtin"},
		{`CREATE DATABASE tbuiltin9 LOCALE_PROVIDER builtin LOCALE 'C' TEMPLATE template1;`, "UTF8", "new locale provider (builtin) does not match locale provider of the template database (libc)"},
		{`CREATE DATABASE foobar2 LOCALE 'C' ENCODING 'LATIN1' TEMPLATE template0;`, "LATIN1", ""},
	} {
		tmpl := createDatabaseTemplateName(c.sql)
		prov, err := createDatabaseLocaleProvider(c.sql)
		if err == nil {
			err = checkCreateDatabaseLocale(c.sql, tmpl, prov, c.enc)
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
