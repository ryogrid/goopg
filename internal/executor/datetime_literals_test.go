package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestCanonicalDateTimeLiteral pins literal texts measured with EXPLAIN on
// PG 18.3: the value is read under the given zone and DateStyle and printed
// by the output function.
func TestCanonicalDateTimeLiteral(t *testing.T) {
	cases := []struct {
		typ, value, zone, style, want string
		fixed                         bool // no session reads the text as another value
	}{
		{"timestamptz", "2020-01-01", "America/New_York", "ISO, MDY", "2020-01-01 00:00:00-05", true},
		{"timestamptz", "2020-06-01 12:00", "America/New_York", "ISO, MDY", "2020-06-01 12:00:00-04", true},
		{"timestamp", "2020-01-01 10:00", "America/New_York", "ISO, MDY", "2020-01-01 10:00:00", true},
		{"date", "2020-1-1", "UTC", "ISO, MDY", "2020-01-01", true},
		{"date", "01/02/2020", "UTC", "Postgres, MDY", "01-02-2020", false},
		{"date", "02/01/2020", "UTC", "SQL, DMY", "02/01/2020", false},
		{"timetz", "10:00", "America/New_York", "ISO, MDY", "10:00:00-05", false},
		{"timestamptz", "infinity", "UTC", "ISO, MDY", "infinity", false},
		{"date", "0044-03-15 BC", "UTC", "ISO, MDY", "0044-03-15 BC", true},
	}
	for _, c := range cases {
		got, _, fixed, ok := canonicalDateTimeLiteral(c.typ, c.value, optimizer.PlannerSettings{TimeZone: c.zone, DateStyle: c.style})
		if !ok || got != c.want || fixed != c.fixed {
			t.Errorf("%s %q under %s/%s = %q, fixed %v, %v; want %q, fixed %v", c.typ, c.value, c.zone, c.style, got, fixed, ok, c.want, c.fixed)
		}
	}
	if _, _, _, ok := canonicalDateTimeLiteral("date", "not a date", optimizer.PlannerSettings{TimeZone: "UTC", DateStyle: "ISO, MDY"}); ok {
		t.Error("an invalid literal is left for run time to report")
	}
}

// A date literal was read again for each row by a Filter above an index scan.
func TestFixedDateTimeLiteralIsCompiled(t *testing.T) {
	compile := func(typ, value string) ExprKind {
		l := &optimizer.TypedStringLit{Type: typ, Value: value}
		optimizer.CanonicalizeExprLiterals(l, optimizer.PlannerSettings{TimeZone: "Asia/Tokyo", DateStyle: "ISO, MDY"})
		var s exprTreeSlab
		return s[:0].kindOf(l)
	}
	for _, c := range [][2]string{{"date", "1995-03-15"}, {"timestamp", "1995-03-15 10:00"}, {"timestamptz", "1995-03-15"}} {
		if k := compile(c[0], c[1]); k != ExprConstVal {
			t.Errorf("%s %q is node kind %d", c[0], c[1], k)
		}
	}
	if k := compile("date", "today"); k == ExprConstVal {
		t.Error("today is frozen in a plan that is used again")
	}
}

func (s exprTreeSlab) kindOf(e optimizer.Expr) ExprKind {
	return s[s.buildExpr(e)].Kind
}
