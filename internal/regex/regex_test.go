package regex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// runCase does what the function test_regex() of PostgreSQL's module of that
// name does, with the option 0 (positions): the number of captures, then the
// bounds of every match and its captures.
func runCase(pattern, text, opts string) string {
	flags, glob := Advanced, false
	for _, o := range opts {
		switch o {
		case 'g':
			glob = true
		case 'i':
			flags |= ICase
		case 'n':
			flags |= Newline
		case 'p':
			flags = flags&^NLAnch | NLStop
		case 'w':
			flags = flags&^NLStop | NLAnch
		case 'x':
			flags |= Expanded
		case 'a':
			flags |= advF
		case 'b':
			flags &^= Advanced
		case 'e':
			flags = flags&^Advanced | Extended
		case 'q':
			flags = flags&^Advanced | Quote
		case 'o':
			flags |= NoSub
		}
	}
	re, err := Compile(pattern, flags, CtypeUnicode, nil)
	if err != nil {
		return "invalid regular expression: " + err.Error()
	}
	out := fmt.Sprintf("{%d}", re.NSub)
	t := NewText(text)
	pm := make([]Span, re.NSub+1)
	for start := 0; ; {
		ok, err := re.Exec(t, start, pm, nil)
		if err != nil {
			return "regular expression failed: " + err.Error()
		}
		if plain, _ := re.MatchString(text, nil); start == 0 && plain != ok {
			return "MatchString disagrees"
		}
		if !ok {
			return out
		}
		out += " {"
		for i, p := range pm {
			if i > 0 {
				out += ","
			}
			eo := p.Eo
			if p.So >= 0 {
				eo-- // the module follows Tcl, which gives the last character
			}
			out += fmt.Sprintf("%q", fmt.Sprintf("%d %d", p.So, eo))
		}
		out += "}"
		if !glob {
			return out
		}
		if start = pm[0].Eo; pm[0].So == pm[0].Eo {
			start++
		}
		if start > t.Len() {
			return out
		}
	}
}

// The cases are those of src/test/modules/test_regex and of random patterns,
// with the answers of PostgreSQL 18.3.
func TestEngine(t *testing.T) {
	files := []string{"testdata/engine.jsonl", "testdata/random.jsonl"}
	if f := os.Getenv("REGEX_CASES"); f != "" {
		files = []string{f}
	}
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		n, bad := 0, 0
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var c [4]string
			if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
				t.Fatalf("%s: %v: %s", name, err, sc.Text())
			}
			// Of the facts about the pattern only the number of captures.
			want := c[3]
			if strings.HasPrefix(want, "{") {
				end := strings.IndexByte(want, '}')
				if comma := strings.IndexByte(want[:end], ','); comma >= 0 {
					want = want[:comma] + want[end:]
				}
			}
			n++
			if got := runCase(c[0], c[1], c[2]); got != want {
				if bad++; bad <= 40 {
					t.Errorf("%s: %q on %q, options %q:\n got %s\nwant %s", name, c[0], c[1], c[2], got, want)
				}
			}
		}
		if n == 0 {
			t.Errorf("%s: no cases", name)
		}
		t.Logf("%s: %d cases, %d differ", name, n, bad)
	}
}

// Where PostgreSQL finds a pattern too complex, and next to it where it does not.
func TestLimits(t *testing.T) {
	r := strings.Repeat
	for _, c := range []struct {
		pattern string
		tooBig  bool
	}{
		{r("(", 2000) + "a" + r(")", 2000), false},
		{r("(", 10000) + "a" + r(")", 10000), true},
		{r("a", 30000), false},
		{r("a", 50000), true},
		{r("(a)", 2000), false},
		{r("a?", 1000), false},
		{r("a?", 2000), true},
		{r("(?=ab", 5000) + r(")", 5000), false},
	} {
		start := time.Now()
		_, err := Compile(c.pattern, Advanced, CtypeC, nil)
		if (err != nil) != c.tooBig || err != nil && err.Error() != errText[regETooBig] {
			t.Errorf("%.20s... (%d): %v", c.pattern, len(c.pattern), err)
		}
		t.Logf("%.10s... (%d): %v", c.pattern, len(c.pattern), time.Since(start))
	}
}
