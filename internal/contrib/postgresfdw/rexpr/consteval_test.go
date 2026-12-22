package rexpr

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// TestFoldableFunctions compares goopg's evaluation of constant expressions,
// casts and literals with PostgreSQL's (testdata/consteval.out). To make the
// fixture and foldable.tsv anew:
//
//	cd internal/contrib/postgresfdw/rexpr/testdata
//	psql -XqAt -f consteval.sql >/tmp/consteval.full
//	CONSTEVAL_FULL=/tmp/consteval.full go test ./internal/contrib/postgresfdw/rexpr -run Foldable
func TestFoldableFunctions(t *testing.T) {
	file, full := "testdata/consteval.out", os.Getenv("CONSTEVAL_FULL")
	if full != "" {
		file = full
		allFoldable = true
		defer func() { allFoldable = false }()
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCatalog(catalog.NewInMemory())
	scope := &Scope{Catalog: c, Now: time.Now(), Settings: testSettings}

	type result struct {
		rows, folded []string
		bad          int
	}
	results := map[foldKey]*result{}
	var keys []foldKey
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		f := strings.Split(l, "\t")
		key := foldKey{f[0][0], parseOID(f[1])}
		n := constCall(c, key, f)
		if n == nil {
			continue
		}
		res := results[key]
		if res == nil {
			res = &result{}
			results[key] = res
			keys = append(keys, key)
		}
		got, _ := scope.run(func(r *resolver) Node {
			if key.kind == 'I' {
				return &Const{Base: constBase(c, key.oid), Value: r.input(key.oid, -1, f[5])}
			}
			return n
		})
		res.rows = append(res.rows, l)
		k, ok := got.(*Const)
		if !ok {
			continue // not folded, not sent
		}
		text := k.Value
		if k.IsNull {
			text = `\N`
		}
		if text == f[3] {
			res.folded = append(res.folded, l)
			continue
		}
		res.bad++
		if full == "" || key.kind == 'I' {
			t.Errorf("%s: got %q", l, text)
		}
	}
	if full == "" {
		for k := range foldable {
			if r := results[k]; r == nil || len(r.folded) == 0 {
				t.Errorf("no evidence for %c %d", k.kind, k.oid)
			}
		}
		return
	}

	slices.SortFunc(keys, func(a, b foldKey) int {
		return 1000000*(int(a.kind)-int(b.kind)) + int(a.oid) - int(b.oid)
	})
	var list, rows strings.Builder
	for _, k := range keys {
		r := results[k]
		if k.kind != 'I' {
			if r.bad > 0 || len(r.folded) == 0 {
				continue
			}
			fn := k.oid
			if k.kind == 'O' {
				fn = c.Oper(fn).Code
			}
			fmt.Fprintf(&list, "%c\t%d\t%s\n", k.kind, k.oid, c.Proc(fn).Name)
			if k.kind != 'T' && len(r.folded) > 8 {
				r.rows = nil
				for i := range 8 {
					r.rows = append(r.rows, r.folded[i*len(r.folded)/8])
				}
			}
		}
		rows.WriteString(strings.Join(r.rows, "\n") + "\n")
	}
	if err := os.WriteFile("foldable.tsv", []byte(list.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("testdata/consteval.out", []byte(rows.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testSettings(name string) (string, bool) {
	v, ok := map[string]string{"timezone": "America/New_York", "datestyle": "ISO, MDY"}[strings.ToLower(name)]
	return v, ok
}

func parseOID(s string) uint32 {
	n, _ := strconv.ParseUint(s, 10, 32)
	return uint32(n)
}

func constBase(c *Catalog, typ uint32) Base {
	return Base{TypeOID: typ, TypeMod: -1, Collation: c.Type(typ).Collation}
}

// constCall is the expression a line of the fixture describes; nil when it
// cannot be written like that (a cast function with more arguments).
func constCall(c *Catalog, key foldKey, f []string) Node {
	var args []Node
	for i := 4; i < len(f); i += 2 {
		args = append(args, &Const{Base: constBase(c, parseOID(f[i])), Value: f[i+1]})
	}
	ret := constBase(c, parseOID(f[2]))
	switch key.kind {
	case 'I':
		return args[0]
	case 'O':
		return &OpExpr{Base: ret, Op: key.oid, Func: c.Oper(key.oid).Code, Args: args}
	}
	call := &FuncExpr{Base: ret, Func: key.oid, Args: args}
	nargs := len(c.Proc(key.oid).ArgTypes)
	switch key.kind {
	case 'C':
		call.Format = ExplicitCast
	case 'T':
		call.Format = ExplicitCast
		mod, _ := strconv.Atoi(f[7])
		call.TypeMod = int32(mod)
		if nargs == 3 {
			call.Args = append(call.Args, boolConst(true))
		}
	}
	if len(call.Args) != nargs {
		return nil
	}
	return call
}
