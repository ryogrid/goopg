package tsearch

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
)

func testConfig(t *testing.T, language string) *Config {
	t.Helper()
	simple, err := NewDictionary("simple", nil)
	if err != nil {
		t.Fatal(err)
	}
	words := simple
	if language != "simple" {
		if words, err = NewDictionary("snowball", []Option{{Name: "language", Value: language}, {Name: "stopwords", Value: language}}); err != nil {
			t.Fatal(err)
		}
	}
	c := &Config{Dictionaries: map[int][]Dictionary{}}
	for kind := 1; kind <= 22; kind++ {
		switch kind {
		case 12, 13, 14:
		case 1, 2, 10, 11, 16, 17:
			c.Dictionaries[kind] = []Dictionary{words}
		default:
			c.Dictionaries[kind] = []Dictionary{simple}
		}
	}
	return c
}

// testdata/parser.tsv has, in base64, a text, its tokens (type:token), and to_tsvector of
// it with english and simple, all from PostgreSQL 18.3 (UTF8, C.UTF-8 or en_US.UTF-8).
func TestParserAndVectorAgainstPostgres(t *testing.T) {
	f, err := os.Open("testdata/parser.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	decode := func(s string) string {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	configs := []*Config{testConfig(t, "english"), testConfig(t, "simple")}
	n := 0
	for in := bufio.NewScanner(f); in.Scan(); n++ {
		c := strings.Split(in.Text(), "\t")
		text := decode(c[0])
		var want, got []string
		if c[1] != `\N` {
			for _, x := range strings.Fields(c[1]) {
				kind, token, _ := strings.Cut(x, ":")
				want = append(want, kind+":"+decode(token))
			}
		}
		for p := NewParser(text); ; {
			kind, token := p.Next()
			if kind == 0 {
				break
			}
			got = append(got, fmt.Sprintf("%d:%s", kind, token))
		}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("%q:\n got %q\nwant %q", text, got, want)
		}
		for i, config := range configs {
			want := decode(c[2+i])
			v, err := config.ToVector(text)
			if err != nil || v.String() != want {
				t.Errorf("%q: got %s, %v, want %s", text, v, err, want)
			}
			if v, err = ParseVector(want); err != nil || v.String() != want {
				t.Errorf("read %s: got %s, %v", want, v, err)
			}
		}
	}
	if n < 200 {
		t.Fatalf("only %d texts", n)
	}
}
