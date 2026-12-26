package snowball

import (
	"os"
	"strings"
	"testing"
)

// words.tsv has the stems of ts_lexize of PostgreSQL 18.3: language, word, stem.
func TestStems(t *testing.T) {
	text, err := os.ReadFile("testdata/words.tsv")
	if err != nil {
		t.Fatal(err)
	}
	languages := map[string]bool{}
	for line := range strings.Lines(string(text)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		languages[f[0]] = true
		if got := Stem(f[0], f[1]); got != f[2] {
			t.Errorf("%s: %q is %q, want %q", f[0], f[1], got, f[2])
		}
	}
	if len(languages) != 29 {
		t.Errorf("%d languages", len(languages))
	}
}
