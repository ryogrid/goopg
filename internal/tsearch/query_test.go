package tsearch

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// testdata/query.tsv has a tsvector and a tsquery, and of PostgreSQL 18.3 what tsqueryin,
// to_tsquery, plainto_, phraseto_ and websearch_to_tsquery (english) make of the query, or
// their error, then @@, querytree and tsquerysend. Text is in base64.
func TestQueryAgainstPostgres(t *testing.T) {
	data, err := os.ReadFile("testdata/query.tsv")
	if err != nil {
		t.Fatal(err)
	}
	decode := func(s string) string {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	text := func(q *Query, err error) string {
		var e *Error
		if errors.As(err, &e) {
			return e.Code + " " + e.Message
		}
		return q.String()
	}
	english, matches := testConfig(t, "english"), 0
	for line := range strings.Lines(string(data)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		vector, query := decode(f[0]), decode(f[1])
		check := func(what, got, want string) {
			if got != want {
				t.Errorf("%s of %q, %q: %s, want %s", what, vector, query, got, want)
			}
		}
		q, err := ParseQuery(query, nil)
		check("tsqueryin", text(q, err), decode(f[2]))
		for i, function := range []string{"to_tsquery", "plainto_tsquery", "phraseto_tsquery", "websearch_to_tsquery"} {
			check(function, text(english.ToQuery(function, query, nil)), decode(f[3+i]))
		}
		if err != nil {
			continue
		}
		v, err := ParseVector(vector)
		if err != nil {
			t.Fatal(err)
		}
		match := fmt.Sprint(v.Match(q))
		check("@@", match, f[7])
		check("querytree", q.Tree(), decode(f[8]))
		check("tsquerysend", hex.EncodeToString(q.Send()), f[9])
		check("tsqueryrecv", text(ReceiveQuery(q.Send())), q.String())
		check("the output", text(ParseQuery(q.String(), nil)), q.String())
		if match == "true" {
			matches++
		}
	}
	if matches < 100 {
		t.Fatalf("only %d matches", matches)
	}
}
