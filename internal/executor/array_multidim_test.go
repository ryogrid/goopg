package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

func TestReadArrayShapes(t *testing.T) {
	for in, want := range map[string]string{
		`{ {a , "b c"},{NULL,"NULL"} }`: `{{a,"b c"},{NULL,"NULL"}}`,
		`[0:1]={1,2}`:                   `[0:1]={1,2}`,
		`[1:2]={1,2}`:                   `{1,2}`,
		`[2]={1,2}`:                     `{1,2}`,
		`[-1:0][3:4]={{1,2},{3,4}}`:     `[-1:0][3:4]={{1,2},{3,4}}`,
		`{{},{}}`:                       `{}`,
		`{{a,b},{c}}`:                   "22P02",
		`{a,{b}}`:                       "22P02",
		`[2:1]={}`:                      "2202E",
		`[1:3]={1,2}`:                   "22P02",
		`{{{{{{{1}}}}}}}`:               "54000",
		`{a,}`:                          "22P02",
		`{a} b`:                         "22P02",
	} {
		a, err := readArray(in, ',')
		got := ""
		if err != nil {
			got = err.(*ExecError).Code
		} else {
			got = a.text(',')
		}
		if got != want {
			t.Errorf("readArray(%s) = %s, want %s", in, got, want)
		}
	}
}

// The binary form and the stored form keep dimensions and lower bounds.
func TestArrayFormsKeepShape(t *testing.T) {
	typ := catalog.Type{Name: "int4", IsArray: true}
	for _, in := range []string{`{{1,2},{3,NULL}}`, `[0:1]={7,8}`, `{}`} {
		sent, err := arraySendBinary(typ, NewStringDatum(in))
		if err != nil {
			t.Fatal(err)
		}
		d, err := arrayRecvBinary(typ, sent)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.StringValue(); got != in {
			t.Errorf("binary form of %s gives %s", in, got)
		}
	}
}
