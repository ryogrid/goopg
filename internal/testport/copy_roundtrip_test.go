package testport

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// copyCase is a table with random values and random options for COPY.
type copyCase struct {
	rows     [][]string // SQL literals
	to, from string     // options
}

func randomCopyCase(r *rand.Rand) copyCase {
	pick := func(from ...string) string { return from[r.Intn(len(from))] }
	literal := func(s string) string {
		return "E'" + strings.NewReplacer(`\`, `\\`, "'", `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s) + "'"
	}
	null := pick(`\N`, "", "NULL", "a", "N", `"`, `\`, `|`, "a b")
	value := func() string {
		if r.Intn(5) == 0 {
			return "NULL"
		}
		if r.Intn(6) == 0 {
			return literal(null)
		}
		var b strings.Builder
		for range r.Intn(6) {
			b.WriteString(pick(`"`, "'", `\`, ",", "|", ";", "\t", "\n", "\r", "a", "b", "N", "n", "x", "0", "1", ".", " ", "é", `\.`, `\N`))
		}
		return literal(b.String())
	}
	var c copyCase
	for range 1 + r.Intn(4) {
		c.rows = append(c.rows, []string{value(), value(), value()})
	}
	var both, to, from []string
	csv := r.Intn(3) > 0
	if csv {
		both = append(both, "format csv")
	}
	maybe := func(list *[]string, option string) {
		if r.Intn(3) == 0 {
			*list = append(*list, option)
		}
	}
	columns := func() string { return pick("(a)", "(b, c)", "(c)", "*") }
	maybe(&both, "delimiter "+literal(pick(",", "|", ";", "\t", ":", " ", `"`, "é", "a")))
	if r.Intn(2) == 0 {
		both = append(both, "null "+literal(null))
	}
	if csv {
		maybe(&both, "quote "+literal(pick(`"`, "'", "|", "a", `\`)))
		maybe(&both, "escape "+literal(pick(`"`, "'", "|", `\`, "b")))
		maybe(&to, "force_quote "+columns())
		maybe(&from, "force_null "+columns())
		maybe(&from, "force_not_null "+columns())
	}
	if r.Intn(5) == 0 {
		to, from = append(to, "header"), append(from, "header "+pick("true", "match"))
	}
	options := func(own []string) string {
		if all := append(both[:len(both):len(both)], own...); len(all) > 0 {
			return " (" + strings.Join(all, ", ") + ")"
		}
		return ""
	}
	c.to, c.from = options(to), options(from)
	return c
}

var copyNoise = regexp.MustCompile(`(?m)^(psql:[^ ]*: |LINE .*\n *\^\n)`)

// COPY TO writes what PostgreSQL writes, and COPY FROM reads the same rows from it, for
// random values and options: from a file of the server and from the client.
func TestPort_CopyRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	seed, cases := int64(1), 400
	if s, err := strconv.ParseInt(os.Getenv("GOOPG_COPY_SEED"), 10, 64); err == nil {
		seed = s
	}
	r := rand.New(rand.NewSource(seed))
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	var all []copyCase
	for range cases {
		all = append(all, randomCopyCase(r))
	}
	type result struct {
		file []byte
		read string
	}
	run := func(n *tapnode.Node) []result {
		n.Start()
		dir := t.TempDir()
		var script strings.Builder
		script.WriteString("set client_min_messages = error;\n")
		for i, c := range all {
			fmt.Fprintf(&script, "create table t%d (a text, b text, c text);\n", i)
			for _, row := range c.rows {
				fmt.Fprintf(&script, "insert into t%d values (%s);\n", i, strings.Join(row, ", "))
			}
			copyFrom := "copy"
			if i%2 == 1 {
				copyFrom = `\copy`
			}
			fmt.Fprintf(&script, "\\echo case %d\n%s t%d to '%s/%d'%s;\ndelete from t%d;\n%s t%d from '%s/%d'%s;\n", i, copyFrom, i, dir, i, c.to, i, copyFrom, i, dir, i, c.from)
			fmt.Fprintf(&script, "select a, a is null, b, b is null, c, c is null from t%d;\n", i)
		}
		path := filepath.Join(dir, "script")
		if err := os.WriteFile(path, []byte(script.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := n.PSQLCommandsCmd(n.ConnStr())
		cmd.Args = append(cmd.Args, "-q", "-At", "-f", path)
		out, _ := cmd.CombinedOutput()
		text := strings.ReplaceAll(copyNoise.ReplaceAllString(string(out), ""), dir, "")
		parts := strings.Split(text, "case ")
		if len(parts) != len(all)+1 {
			t.Fatalf("%d of %d cases ran:\n%s", len(parts)-1, len(all), text[max(0, len(text)-2000):])
		}
		results := make([]result, len(all))
		for i := range all {
			results[i].file, _ = os.ReadFile(filepath.Join(dir, strconv.Itoa(i)))
			results[i].read = parts[i+1]
		}
		return results
	}
	pg, goopg := run(tapnode.NewPG(t, repo, "pg")), run(tapnode.NewGoopg(t, repo, "goopg"))
	for i, c := range all {
		if !bytes.Equal(pg[i].file, goopg[i].file) {
			t.Errorf("%q\nto%s: %q, PostgreSQL %q", c.rows, c.to, goopg[i].file, pg[i].file)
		}
		if pg[i].read != goopg[i].read {
			t.Errorf("%q\nto%s\nfrom%s\nof %q: %q, PostgreSQL %q", c.rows, c.to, c.from, pg[i].file, goopg[i].read, pg[i].read)
		}
	}
}
