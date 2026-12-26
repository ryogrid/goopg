package executor

import (
	"github.com/goopg/goopg/internal/catalog"
)

// outputTestContext is a session with these settings.
func outputTestContext(dateStyle, dateOrder, timeZone, byteaMode string, cat catalog.Catalog, qualify bool) *Context {
	path := "public"
	if qualify {
		path = ""
	}
	return ConstContext(cat, func(name string) (string, bool) {
		switch name {
		case "datestyle":
			return dateStyle + ", " + dateOrder, true
		case "timezone":
			return timeZone, timeZone != ""
		case "bytea_output":
			return byteaMode, true
		case "search_path":
			return path, true
		}
		return "", false
	})
}

func datumToCopyText(t catalog.Type, d Datum, dateStyle, dateOrder, timeZone, byteaMode string, cat catalog.Catalog, qualify bool, _ ...func(string) bool) (string, error) {
	line, err := EncodeCopyTextRow(nil, Row{d}, []catalog.Column{{Name: "v", Type: t}}, dateStyle, dateOrder, timeZone, byteaMode, cat, qualify)
	if err != nil {
		return "", err
	}
	f, err := unescapeCopyTextField(line[:len(line)-1])
	return string(f.bytes), err
}

func EncodeCopyTextRow(dst []byte, row Row, cols []catalog.Column, dateStyle, dateOrder, timeZone, byteaMode string, cat catalog.Catalog, qualify bool, _ ...func(string) bool) ([]byte, error) {
	return EncodeCopyTextRowDelim(dst, row, cols, '\t', `\N`, dateStyle, dateOrder, timeZone, byteaMode, cat, qualify)
}

func EncodeCopyTextRowDelim(dst []byte, row Row, cols []catalog.Column, delim byte, nullStr string, dateStyle, dateOrder, timeZone, byteaMode string, cat catalog.Catalog, qualify bool, _ ...func(string) bool) ([]byte, error) {
	out := NewRowOutput(outputTestContext(dateStyle, dateOrder, timeZone, byteaMode, cat, qualify), len(cols), func(i int) catalog.Type { return cols[i].Type })
	return appendCopyTextRow(dst, row, out, delim, nullStr)
}

func EncodeCopyCsvRow(dst []byte, row Row, cols []catalog.Column, f copyToFormat, dateStyle, dateOrder, timeZone, byteaMode string, cat catalog.Catalog, qualify bool, _ ...func(string) bool) ([]byte, error) {
	out := NewRowOutput(outputTestContext(dateStyle, dateOrder, timeZone, byteaMode, cat, qualify), len(cols), func(i int) catalog.Type { return cols[i].Type })
	return appendCopyCsvRow(dst, row, cols, f, out)
}
