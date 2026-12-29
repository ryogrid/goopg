package similarto

import "testing"

// The patterns of strings.sql, and the regular expressions that EXPLAIN shows
// for them in strings.out.
func TestConvert(t *testing.T) {
	for _, c := range []struct {
		pattern, escape, want string
		err                   error
	}{
		{`_bcd%`, `\`, `^(?:.bcd.*)$`, nil},
		{`%bc_d%`, `\`, `^(?:.*bc.d.*)$`, nil},
		{`_bcd#%`, `#`, `^(?:.bcd\%)$`, nil},
		{`_bcd\%`, `\`, `^(?:.bcd\%)$`, nil},
		{`_[_[:alpha:]_]_`, `\`, `^(?:.[_[:alpha:]_].)$`, nil},
		{`%[%[:alnum:]%]%`, `\`, `^(?:.*[%[:alnum:]%].*)$`, nil},
		{`.[.[:alnum:].].`, `\`, `^(?:\.[.[:alnum:].]\.)$`, nil},
		{`$[$[:alnum:]$]$`, `\`, `^(?:\$[$[:alnum:]$]\$)$`, nil},
		{`()[([:alnum:](]()`, `\`, `^(?:(?:)[([:alnum:](](?:))$`, nil},
		{`^[^[:alnum:]^[^^][[^^]][\^][[\^]]\^]^`, `\`, `^(?:\^[^[:alnum:]^[^^][[^^]][\^][[\^]]\^]\^)$`, nil},
		{`[]%][^]%][^%]%`, `\`, `^(?:[]%][^]%][^%].*)$`, nil},
		{`[^^]^`, `\`, `^(?:[^^]\^)$`, nil},
		{`[|a]%`, `|`, `^(?:[\a].*)$`, nil},
		{`bcd%`, `\`, `^(?:bcd.*)$`, nil},
		{`_bcd\%`, ``, `^(?:.bcd\\.*)$`, nil},
		{`a#"(b_d)#"%`, `#`, `^(?:a){1,1}?((?:b.d)){1,1}(?:.*)$`, nil},
		{`#"(b_d)#"%`, `#`, `^(?:){1,1}?((?:b.d)){1,1}(?:.*)$`, nil},
		{`a#"%#"g`, `#`, `^(?:a){1,1}?(.*){1,1}(?:g)$`, nil},
		{`a*#"%#"g*`, `#`, `^(?:a*){1,1}?(.*){1,1}(?:g*)$`, nil},
		{`a|b#"%#"g`, `#`, `^(?:a|b){1,1}?(.*){1,1}(?:g)$`, nil},
		{`a#"%#"x|g`, `#`, `^(?:a){1,1}?(.*){1,1}(?:x|g)$`, nil},
		{`a#"%|ab#"g`, `#`, `^(?:a){1,1}?(.*|ab){1,1}(?:g)$`, nil},
		{`a#"%g`, `#`, `^(?:a){1,1}?(.*g)$`, nil},
		{`a%g`, `#`, `^(?:a.*g)$`, nil},
		{`_bcd#%`, `##`, "", ErrInvalidEscape},
		{`a*#"%#"g*#"x`, `#`, "", ErrTooManyQuoteSeparators},
		// Taken from PostgreSQL 18.3.
		{`é%é`, `é`, `^(?:\%)$`, nil},
		{`[]a]b.`, ``, `^(?:[]a]b\.)$`, nil},
	} {
		got, err := Convert(c.pattern, c.escape)
		if got != c.want || err != c.err {
			t.Errorf("Convert(%q, %q) = %q, %v; want %q, %v", c.pattern, c.escape, got, err, c.want, c.err)
		}
	}
}
