package executor

import (
	"strconv"
	"strings"
)

// vectorIn is int2vectorin or oidvectorin.
func vectorIn(typeName, s string, pos int) (string, error) {
	elem, bits := "smallint", 16
	if strings.EqualFold(typeName, "oidvector") {
		elem, bits = "oid", 0
	}
	var out []string
	for _, f := range strings.Fields(s) {
		var n int64
		var err error
		if bits == 0 {
			var d Datum
			d, err = evalCast(NewStringDatum(f), "oid", pos, nil)
			n = d.Int
		} else {
			n, err = parseIntegerInput(f, elem, bits)
		}
		if err != nil {
			if ee, ok := err.(*ExecError); ok {
				located := *ee
				located.Pos = pos
				err = &located
			}
			return "", err
		}
		out = append(out, strconv.FormatInt(n, 10))
	}
	return strings.Join(out, " "), nil
}
