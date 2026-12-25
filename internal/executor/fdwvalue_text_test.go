package executor

import (
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// The short way from a server's text to a value gives what the way through the
// input function and a tuple gives, and it is taken for the usual texts.
func TestForeignInputServerText(t *testing.T) {
	typ := func(name string, args ...int64) catalog.Type { return catalog.Type{Name: name, Args: args} }
	usual := map[string][]string{
		"int2":        {"0", "-32768", "32767"},
		"int4":        {"0", "-2147483648", "2147483647"},
		"int8":        {"0", "-99999999999999999", "123456789012345678"},
		"numeric":     {"0", "0.00", "1.50", "-12.345", "100000", "0.000000000000000001", "999999999999999999"},
		"numeric(6)":  {"1.50", "-9999.99", "0.00"},
		"float8":      {"0", "-0", "1.5", "0.1", "1e+100", "-1.7976931348623157e+308", "5e-324", "1e-05"},
		"float4":      {"0", "-0", "1.5", "0.1", "3.4028235e+38", "1e-45", "16777216"},
		"date":        {"2000-01-01", "1999-12-31", "2024-02-29", "0001-01-01", "9999-12-31", "1900-02-28"},
		"timestamp":   {"2000-01-01 00:00:00", "1999-12-31 23:59:59.999999", "2024-02-29 12:34:56.7", "0001-01-01 00:00:00.000001"},
		"timestamptz": {"2000-01-01 00:00:00+00", "1969-12-31 23:59:59.5+00", "9999-12-31 23:59:59.999999+00"},
		"varchar":     {"", "x", "日本語"},
		"varchar(3)":  {"", "abc", "日本語"},
		"char(3)":     {"a  ", "日本語"},
		"uuid":        {"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"},
		"bool":        {"t", "f"},
	}
	unusual := map[string][]string{
		"int2":        {"32768", "", "x", "1.5"},
		"int4":        {"2147483648", "-"},
		"int8":        {"9223372036854775807", "-9223372036854775808", "9223372036854775808"},
		"numeric":     {"NaN", "Infinity", "1e5", "1234567890123456789.123", ".", "1.2.3"},
		"numeric(6)":  {"1.555", "10000.00", "9999.995", "1"},
		"float8":      {"NaN", "Infinity", "-Infinity", "1e400", "0x10", "1_0", "--1", "e"},
		"float4":      {"NaN", "1e39", "1e-50"},
		"date":        {"infinity", "-infinity", "0044-03-15 BC", "10000-01-01", "2023-02-29", "1900-02-29", "2023-13-01", "2023-04-31", "0000-01-01", "2023-1-1"},
		"timestamp":   {"infinity", "0044-03-15 00:00:00 BC", "2023-02-29 00:00:00", "2023-01-01 24:00:00", "2023-01-01 23:59:60", "2023-01-01 00:00:00.", "2023-01-01"},
		"timestamptz": {"infinity", "2023-01-01 00:00:00+09", "2023-01-01 00:00:00", "2023-01-01 00:00:00+0030"},
		"varchar(3)":  {"abcd", "abc "},
		"char(3)":     {"a", "abcd", "abc "},
		"uuid":        {"A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11", "a0eebc999c0b4ef8bb6d6bb9bd380a11", "x"},
		"bool":        {"true", "x"},
	}
	types := map[string]catalog.Type{"numeric(6)": typ("numeric", 6, 2), "varchar(3)": typ("varchar", 3), "char(3)": typ("bpchar", 3)}
	rnd := rand.New(rand.NewSource(1))
	for range 3000 {
		at := time.Unix(rnd.Int63n(253402300800+62135596800)-62135596800, 0).UTC()
		usual["date"] = append(usual["date"], at.Format("2006-01-02"))
		usual["timestamp"] = append(usual["timestamp"], at.Format("2006-01-02 15:04:05")+fmt.Sprintf(".%0*d1", rnd.Intn(5), 0))
		usual["timestamptz"] = append(usual["timestamptz"], at.Format("2006-01-02 15:04:05+00"))
		usual["float8"] = append(usual["float8"], PGFloatOut(math.Float64frombits(rnd.Uint64()&^(1<<62)), 64), strconv.Itoa(rnd.Intn(1e9)))
		usual["float4"] = append(usual["float4"], PGFloatOut(float64(rnd.Float32()*1e6), 32))
		usual["numeric"] = append(usual["numeric"], strconv.FormatFloat(rnd.NormFloat64()*1e6, 'f', rnd.Intn(8), 64))
		usual["numeric(6)"] = append(usual["numeric(6)"], strconv.FormatFloat(rnd.Float64()*9999, 'f', 2, 64))
	}
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	for name, texts := range usual {
		ct, ok := types[name]
		if !ok {
			ct = typ(name)
		}
		in := NewForeignInput(ctx, []catalog.Column{{Name: "c", Type: ct}})
		// assigned compares Datum, for a value of the session, with store.
		assigned := func(d Datum) {
			short, err := in.Datum(0, d)
			long, longErr := in.store(0, d)
			if !reflect.DeepEqual(short, long) || !reflect.DeepEqual(err, longErr) {
				t.Errorf("%s: %#v is assigned as %#v %v, the long way %#v %v", name, d, short, err, long, longErr)
			}
		}
		check := func(text string, must bool) {
			if ct.Name == "varchar" || ct.Name == "bpchar" || ct.Name == "text" {
				assigned(NewStringDatum(text))
			} else if d, err := evalCast(NewStringDatum(text), ct.Name, 0, ctx); err == nil {
				assigned(d)
			}
			var short Datum
			ok := in.serverText(&short, 0, []byte(text))
			if !ok {
				if must {
					t.Errorf("%s %q goes the long way", name, text)
				}
				return
			}
			long, err := in.store(0, NewStringDatum(text))
			if err != nil || !reflect.DeepEqual(short, long) {
				t.Errorf("%s %q: %#v, the long way %#v, %v", name, text, short, long, err)
			}
		}
		for _, text := range texts {
			check(text, true)
		}
		for _, text := range unusual[name] {
			check(text, false)
		}
	}
}
