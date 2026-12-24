package executor

import (
	"fmt"
	"strings"
	"testing"
)

// A binary COPY can be cut anywhere, as psql does every 8 kB. The numbers look like the
// start of a row (2 columns) or like the trailer (-1) if a row is read from its middle.
func TestCopyBinaryInPieces(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	if err := runDDL(t, ctx, "CREATE TABLE cp (a int, b text)"); err != nil {
		t.Fatal(err)
	}
	start := func() *CopyFromExecutor {
		return newBinaryCopyExecutor(t, ctx, "COPY cp FROM STDIN WITH (FORMAT BINARY)")
	}
	stream := binaryCopyStream(t, start().listedColumns(), []Row{
		{{Kind: KindInt, Int: -1}, NewStringDatum("one")},
		{{Kind: KindInt, Int: 2}, NewStringDatum("\x00\x02\xff\xff")},
		{{Kind: KindInt, Int: 65538}, NullDatum},
		{NullDatum, NewStringDatum("")},
		{{Kind: KindInt, Int: 5}, NewStringDatum(strings.Repeat("x", 300))},
	})
	run := func(pieces ...[]byte) (string, error) {
		runSQL(t, ctx, "DELETE FROM cp")
		fe := start()
		for _, p := range pieces {
			if _, err := fe.PushBinaryData(p); err != nil {
				return "", err
			}
		}
		if err := fe.Finish(); err != nil {
			return "", err
		}
		if fe.RowsInserted() != int64(len(runQuery(t, ctx, "SELECT 1 FROM cp"))) {
			t.Errorf("%d rows reported", fe.RowsInserted())
		}
		return fmt.Sprintf("%q", renderRows(runQuery(t, ctx, "SELECT a, b FROM cp"))), nil
	}
	want, err := run(stream)
	if err != nil || strings.Count(want, "|") != 5 {
		t.Fatalf("in one piece: %s, %v", want, err)
	}
	check := func(how string, pieces ...[]byte) {
		if got, err := run(pieces...); err != nil || got != want {
			t.Errorf("%s: %s, %v", how, got, err)
		}
	}
	single := make([][]byte, len(stream))
	for i := range stream {
		single[i] = stream[i : i+1]
		check(fmt.Sprintf("cut at %d", i), stream[:i], stream[i:])
	}
	check("byte by byte", single...)

	// Without the trailer, and with one byte of it, the data is complete.
	for _, n := range []int{len(stream) - 2, len(stream) - 1} {
		check(fmt.Sprintf("the first %d bytes", n), stream[:n])
	}
	for _, tc := range []struct {
		data []byte
		want string
	}{
		{nil, "COPY file signature not recognized"},
		{[]byte("PGCOPX"), "COPY file signature not recognized"},
		{stream[:14], "invalid COPY file header (missing flags)"},
		{stream[:18], "invalid COPY file header (missing length)"},
		{stream[:21], "unexpected EOF in COPY data"},
		{stream[:len(stream)-3], "unexpected EOF in COPY data"},
		{append(stream[:len(stream):len(stream)], 0), "received copy data after EOF marker"},
		{append(stream[:19:19], 0, 3), "row field count is 3, expected 2"},
		{append(stream[:19:19], 0, 2, 0xff, 0xff, 0xff, 0xfe), "invalid field size"},
	} {
		if got, err := run(tc.data); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %s, %v, want %s", tc.data, got, err, tc.want)
		}
	}
}
