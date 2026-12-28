package executor

import "testing"

// TestJSONInputError checks the jsonapi.c port's DETAIL (json_errdetail)
// and CONTEXT (report_json_context) against PostgreSQL 18's output for
// representative malformed inputs. M0095-0004i4b.
func TestJSONInputError(t *testing.T) {
	for _, tc := range []struct {
		in, detail, ctx string
		jsonb           bool
	}{
		{"{ invalid ", `Token "invalid" is invalid.`, "JSON data, line 1: { invalid...", true},
		{"[1,2", "The input string ended unexpectedly.", "JSON data, line 1: [1,2", false},
		{`{"a" 1}`, `Expected ":", but found "1".`, `JSON data, line 1: {"a" 1...`, false},
		{`{"a":1,}`, `Expected string, but found "}".`, `JSON data, line 1: {"a":1,}`, true},
		{`[1 2]`, `Expected "," or "]", but found "2".`, "JSON data, line 1: [1 2...", false},
		{`{"a":1 "b"}`, `Expected "," or "}", but found ""b"".`, `JSON data, line 1: {"a":1 "b"...`, false},
		{`1 2`, `Expected end of input, but found "2".`, "JSON data, line 1: 1 2", false},
		{`"\u00zz"`, `"\u" must be followed by four hexadecimal digits.`, `JSON data, line 1: "\u00z...`, false},
		{`"\q"`, `Escape sequence "\q" is invalid.`, `JSON data, line 1: "\q...`, false},
		{"[\n1,\n2,\nx]", `Token "x" is invalid.`, "JSON data, line 4: x...", false},
		{`"\u0000"`, `\u0000 cannot be converted to text.`, `JSON data, line 1: "\u0000...`, true},
	} {
		e := jsonInputError(nil, tc.in, tc.jsonb)
		if e.Detail != tc.detail || e.Context != tc.ctx {
			t.Errorf("%q:\n got %q / %q\nwant %q / %q", tc.in, e.Detail, e.Context, tc.detail, tc.ctx)
		}
	}
	// Context keeps the last 50 bytes of a long line, with a "..." prefix.
	long := "[" + "1," + string(make([]byte, 0)) + "\"" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + "\" x]"
	if e := jsonInputError(nil, long, false); e.Context[:23] != "JSON data, line 1: ...a" {
		t.Errorf("long line context: %q", e.Context)
	}
}
