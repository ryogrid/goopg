package postmaster

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// extendedReply runs one statement through Parse, Describe, Bind and Execute
// and shows the parameter types, the rows and the command tag or error.
func extendedReply(t *testing.T, conn net.Conn, sql string, params []string, bin bool) string {
	t.Helper()
	var vals []bindParam
	for _, p := range params {
		if bin {
			b, err := hex.DecodeString(p)
			if err != nil {
				t.Fatal(err)
			}
			p = string(b)
		}
		vals = append(vals, bindParam{isNull: p == "NULL", value: p})
	}
	var formats []uint16
	if bin {
		formats = []uint16{1}
	}
	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", sql, nil))
	writeFrontendFrame(t, conn, libpq.MsgDescribe, describePayload('S', ""))
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "", formats, vals, nil))
	writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	var out []string
	for _, f := range readUntilReady(t, conn) {
		switch f.Type {
		case 't':
			if n := binary.BigEndian.Uint16(f.Payload); n > 0 {
				s := "types"
				for i := 0; i < int(n); i++ {
					oid := binary.BigEndian.Uint32(f.Payload[2+4*i:])
					if oid >= 16384 {
						s += " user"
						continue
					}
					s += fmt.Sprintf(" %d", oid)
				}
				out = append(out, s)
			}
		default:
			out = append(out, extendedFrame(t, f)...)
		}
	}
	return strings.Join(out, "\n")
}

// extendedFrame shows a DataRow, a CommandComplete or an ErrorResponse.
func extendedFrame(t *testing.T, f libpq.Frame) (out []string) {
	t.Helper()
	switch f.Type {
	case libpq.MsgDataRow:
		var cells []string
		b := f.Payload[2:]
		for range binary.BigEndian.Uint16(f.Payload) {
			n := int32(binary.BigEndian.Uint32(b))
			if b = b[4:]; n < 0 {
				cells = append(cells, "NULL")
				continue
			}
			cells = append(cells, string(b[:n]))
			b = b[n:]
		}
		out = append(out, "= "+strings.Join(cells, "|"))
	case libpq.MsgCommandComplete:
		out = append(out, strings.TrimRight(string(f.Payload), "\x00"))
	case libpq.MsgErrorResponse:
		e := parseErrorFields(t, f.Payload)
		out = append(out, e[libpq.FieldSeverity]+" "+e[libpq.FieldSQLState]+" "+e[libpq.FieldMessage])
		if e[libpq.FieldDetail] != "" {
			out = append(out, "DETAIL "+e[libpq.FieldDetail])
		}
	}
	return out
}

// runExtendedScript runs testdata/<name>.sql, "statement | parameter | ..." per
// line, against goopg and compares with testdata/<name>.txt. GOOPG_PGFDW_ORACLE
// records that file from PostgreSQL.
func runExtendedScript(t *testing.T, name string, differs map[string]string) {
	src, err := os.ReadFile("testdata/" + name + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
	var steps []fdwStep
	section := ""
	for _, step := range strings.Split(strings.TrimSpace(string(src)), "\n") {
		if strings.HasPrefix(step, "#") {
			section = step
			continue
		}
		if msgs, ok := strings.CutPrefix(step, `\msg `); ok {
			steps = append(steps, fdwStep{section, step, portalReply(t, conn, msgs)})
			continue
		}
		text, bin := strings.CutPrefix(step, `\bin `)
		_, port, _ := strings.Cut(addr, ":")
		parts := strings.Split(strings.ReplaceAll(text, ":port", port), " | ")
		steps = append(steps, fdwStep{section, step, extendedReply(t, conn, parts[0], parts[1:], bin)})
	}
	file := "testdata/" + name + ".txt"
	if oracle != "" {
		if err := os.WriteFile(file, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwSteps(t, steps, file, differs)
}

// extendedParamsDiffers lists the known differences and why.
var extendedParamsDiffers = map[string]string{
	"SELECT $1 IS NULL | 1": "goopg runs a statement that gives a parameter no type",
}

// TestExtendedParams: a parameter without a declared type gets the type
// PostgreSQL deduces, and its text goes through that type's input function.
func TestExtendedParams(t *testing.T) {
	runExtendedScript(t, "extended_params", extendedParamsDiffers)
}

// TestExtendedCursor: DECLARE, FETCH, MOVE and CLOSE as extended-protocol
// statements.
func TestExtendedCursor(t *testing.T) {
	runExtendedScript(t, "extended_cursor", nil)
}
