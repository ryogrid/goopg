package executor

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
)

// TestJSONTokensMatchDecoder: jsonTokens gives encoding/json's Decoder
// (UseNumber) token stream, with More answered before each Token, and fails
// where the Decoder fails, for input within the Decoder's nesting limit; past
// it jsonTokens goes on (M0150-0153).
func TestJSONTokensMatchDecoder(t *testing.T) {
	inputs := []string{
		`{}`, `[]`, `1`, `-0`, `0.5e-3`, `1E+2`, `"a"`, `true`, `null`, ` [1, "x", {"k": [true, false, null]}] `,
		`{"a":1,"b":{"c":[1,2,{}]}}`, `"\u00e9\n\t\"\\\/"`, `"\ud83d\ude00"`, `"\ud800"`, "\"\xff\"", `{"a" : 1 , "b":2}`,
		`[1 2]`, `[1,]`, `{"a":1,}`, `{"a"}`, `{1:2}`, `[`, `{"a":`, `01`, `1.`, `.5`, `-`, `1e`, `truex`, `nul`, `"abc`,
		"\"a\x01\"", `"\x"`, `[]]`, `}`, `{"a":1}}`, `{} {}`, `1 2`, `[true false]`, `{"a":1 "b":2}`, `"\u12"`,
	}
	type result struct {
		toks []string
		bad  bool
	}
	drain := func(next func() (json.Token, error), more func() bool) result {
		var r result
		for i := 0; i < 100; i++ {
			m := more()
			tok, err := next()
			if err == io.EOF {
				return r
			}
			if err != nil {
				r.bad = true
				return r
			}
			r.toks = append(r.toks, fmt.Sprintf("%v:%T:%v", m, tok, tok))
		}
		return r
	}
	for _, in := range inputs {
		dec := json.NewDecoder(strings.NewReader(in))
		dec.UseNumber()
		want := drain(dec.Token, dec.More)
		jt := newJSONTokens(in)
		got := drain(jt.Token, jt.More)
		if got.bad != want.bad || strings.Join(got.toks, " ") != strings.Join(want.toks, " ") {
			t.Errorf("%q:\n got  %v bad=%v\n want %v bad=%v", in, got.toks, got.bad, want.toks, want.bad)
		}
	}
	deep := strings.Repeat("[", 14000) + strings.Repeat("]", 14000)
	if _, err := parseJSONBText(deep); err != nil {
		t.Errorf("14000-deep array: %v", err)
	}
}
