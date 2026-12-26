package regex

import (
	"regexp"
	"strings"
	"testing"
)

func BenchmarkMatch(b *testing.B) {
	line := "carefully final deposits detect slyly against the furiously even packages"
	uni := "carefully final déposits detect slyly against the furiously even packages"
	for _, c := range []struct{ name, pat, text string }{
		{"literal", "furious", line},
		{"nomatch", "special.*requests", line},
		{"anchored", "^PROMO", line},
		{"class", "[0-9]+", line},
		{"alt", "MED BAG|MED BOX|even", line},
		{"unicode", "furious", uni},
		{"long", "xyz$", strings.Repeat(line, 20)},
	} {
		re, err := Compile(c.pat, Advanced|NoSub, CtypeUnicode, nil)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				re.MatchString(c.text, nil)
			}
		})
		g := regexp.MustCompile("(?s)" + c.pat)
		b.Run(c.name+"/go", func(b *testing.B) {
			for b.Loop() {
				g.MatchString(c.text)
			}
		})
	}
	b.Run("compile", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			Compile("^special.*(re|qu)ests[0-9]+$", Advanced|NoSub, CtypeUnicode, nil)
		}
	})
}
