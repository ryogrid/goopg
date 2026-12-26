package catalog

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

// The text of an expression is parsed again at the next start. What it lost
// there, a NULL or another value took its place.
func TestFormatExprForAttrdefParsesBack(t *testing.T) {
	for in, want := range map[string]string{
		`"S x"."Fn"(1, b)`:                     `"S x"."Fn"(1, b)`,
		`coalesce(a, 'x')`:                     `coalesce(a, 'x')`,
		`pg_catalog.abs(a)`:                    `pg_catalog.abs(a)`,
		`"Fn"()`:                               `"Fn"()`,
		`'ab'::varchar(3)`:                     `'ab'::varchar(3)`,
		`'1'::numeric(4,1)`:                    `'1'::numeric(4,1)`,
		`'ok'::"S x"."Mood"`:                   `'ok'::"S x"."Mood"`,
		`'{1}'::int[]`:                         ``,
		`a in (1, 2)`:                          `(a IN (1, 2))`,
		`a not in (1, 2)`:                      `(a NOT IN (1, 2))`,
		`a = any (b)`:                          `(a = ANY (b))`,
		`a <> all (array[1, 2])`:               `(a <> ALL (ARRAY[1, 2]))`,
		`a < any (array[1, 2])`:                `(a < ANY (ARRAY[1, 2]))`,
		`a ilike 'x'`:                          `(a ILIKE 'x')`,
		`a like 'x!_' escape '!'`:              `(a LIKE 'x!_' ESCAPE '!')`,
		`a ^ 2`:                                `(a ^ 2)`,
		`a -> 'k'`:                             `(a -> 'k')`,
		`~ a`:                                  `(~ a)`,
		`(array[1, 2])[2]`:                     `(ARRAY[1, 2])[2]`,
		`a[1:2]`:                               `a[1:2]`,
		`extract(year from a)`:                 `EXTRACT(year FROM a)`,
		`interval '1 day 2 hours'`:             `INTERVAL '1 day 7200000000 microsecond'`,
		`interval '1.5 hours'`:                 ``,
		`interval '90' day`:                    `INTERVAL '90' day`,
		`B'101'`:                               `B'101'`,
		`(a is null)::text`:                    `(a IS NULL)::text`,
		`(not a)::text`:                        `(NOT a)::text`,
		`concat(variadic a)`:                   `concat(VARIADIC a)`,
		`case when a in (1) then 1 else 2 end`: ``,
	} {
		e, err := parser.ParseExpr(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		text := FormatExprForAttrdef(e)
		if want != "" && text != want {
			t.Errorf("%s: %s, want %s", in, text, want)
		}
		back, err := parser.ParseExpr(text)
		if err != nil {
			t.Errorf("%s: %s does not parse: %v", in, text, err)
		} else if again := FormatExprForAttrdef(back); !strings.EqualFold(again, text) {
			t.Errorf("%s: %s reads as %s", in, text, again)
		}
	}
}
