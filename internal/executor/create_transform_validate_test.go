package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestResolveTransformFunc exercises the PostgreSQL CreateTransform +
// check_transform_function rules (functioncmds.c) ported for CREATE
// TRANSFORM's FROM/TO SQL function resolution. DU-002 (M0119-0004).
func TestResolveTransformFunc(t *testing.T) {
	// register creates a routine named "f" in a fresh registry with the given
	// volatility/kind/returnset and (arg, return) types, then returns the
	// executor for resolveTransformFunc to look up "f" with.
	register := func(mutate func(*catalog.Routine)) *ddlOp {
		rs := &ddlOp{ctx: routineTestContext(t)}
		r := &catalog.Routine{
			Name:       "f",
			Schema:     "public",
			ArgTypes:   []catalog.Type{{Name: "internal"}},
			ReturnType: catalog.Type{Name: "internal"},
			Volatile:   "i",
		}
		if mutate != nil {
			mutate(r)
		}
		if _, err := rs.ctx.Catalog.Routines().Create(r, false); err != nil {
			t.Fatalf("Routines.Create: %v", err)
		}
		return rs
	}
	fn := parser.ObjectName{Name: "f"}

	t.Run("from sql ok", func(t *testing.T) {
		rs := register(nil)
		oid, err := rs.resolveTransformFunc(fn, nil, true, "int")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if oid == 0 {
			t.Error("resolved OID = 0, want the routine's OID")
		}
	})

	t.Run("from sql wrong return type rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.ReturnType = catalog.Type{Name: "integer"} })
		_, err := rs.resolveTransformFunc(fn, nil, true, "int")
		assertTransformErr(t, err, "return data type of FROM SQL function must be internal")
	})

	t.Run("to sql ok", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.ReturnType = catalog.Type{Name: "int4"} })
		oid, err := rs.resolveTransformFunc(fn, nil, false, "integer")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if oid == 0 {
			t.Error("resolved OID = 0, want the routine's OID")
		}
	})

	t.Run("to sql wrong return type rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.ReturnType = catalog.Type{Name: "text"} })
		_, err := rs.resolveTransformFunc(fn, nil, false, "integer")
		assertTransformErr(t, err, "return data type of TO SQL function must be the transform data type")
	})

	t.Run("volatile rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.Volatile = "v" })
		_, err := rs.resolveTransformFunc(fn, nil, true, "int")
		assertTransformErr(t, err, "transform function must not be volatile")
	})

	t.Run("window function rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.IsWindow = true })
		_, err := rs.resolveTransformFunc(fn, nil, true, "int")
		assertTransformErr(t, err, "transform function must be a normal function")
	})

	t.Run("returns set rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.ReturnsSet = true })
		_, err := rs.resolveTransformFunc(fn, nil, true, "int")
		assertTransformErr(t, err, "transform function must not return a set")
	})

	t.Run("wrong arg count rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) {
			r.ArgTypes = []catalog.Type{{Name: "internal"}, {Name: "internal"}}
		})
		_, err := rs.resolveTransformFunc(fn, nil, true, "int")
		assertTransformErr(t, err, "transform function must take one argument")
	})

	t.Run("wrong arg type rejected", func(t *testing.T) {
		rs := register(func(r *catalog.Routine) { r.ArgTypes = []catalog.Type{{Name: "text"}} })
		_, err := rs.resolveTransformFunc(fn, nil, true, "int")
		assertTransformErr(t, err, "first argument of transform function must be type internal")
	})

	t.Run("missing function", func(t *testing.T) {
		rs := &ddlOp{ctx: routineTestContext(t)}
		_, err := rs.resolveTransformFunc(parser.ObjectName{Name: "nosuch"}, []string{"internal"}, false, "int")
		assertTransformErr(t, err, "function nosuch(internal) does not exist")
	})

	t.Run("curated builtin int4recv resolves TO SQL", func(t *testing.T) {
		rs := &ddlOp{ctx: routineTestContext(t)}
		oid, err := rs.resolveTransformFunc(parser.ObjectName{Name: "int4recv"}, []string{"internal"}, false, "int")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if oid != 2406 {
			t.Errorf("resolved OID = %d, want 2406 (int4recv)", oid)
		}
	})

	t.Run("curated builtin prsd_lextype resolves FROM SQL", func(t *testing.T) {
		rs := &ddlOp{ctx: routineTestContext(t)}
		oid, err := rs.resolveTransformFunc(parser.ObjectName{Name: "prsd_lextype"}, []string{"internal"}, true, "int")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if oid != 3721 {
			t.Errorf("resolved OID = %d, want 3721 (prsd_lextype)", oid)
		}
	})

	t.Run("curated builtin schema-qualified pg_catalog resolves", func(t *testing.T) {
		rs := &ddlOp{ctx: routineTestContext(t)}
		oid, err := rs.resolveTransformFunc(parser.ObjectName{Schema: "pg_catalog", Name: "int4recv"}, []string{"internal"}, false, "int")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if oid != 2406 {
			t.Errorf("resolved OID = %d, want 2406 (int4recv)", oid)
		}
	})

	t.Run("built-in function of another schema", func(t *testing.T) {
		rs := &ddlOp{ctx: routineTestContext(t)}
		_, err := rs.resolveTransformFunc(parser.ObjectName{Schema: "public", Name: "int4recv"}, []string{"internal"}, false, "int")
		assertTransformErr(t, err, "function public.int4recv(internal) does not exist")
	})

	t.Run("curated builtin wrong TO SQL return type rejected", func(t *testing.T) {
		rs := &ddlOp{ctx: routineTestContext(t)}
		_, err := rs.resolveTransformFunc(parser.ObjectName{Name: "int4recv"}, []string{"internal"}, false, "text")
		assertTransformErr(t, err, "return data type of TO SQL function must be the transform data type")
	})
}

func routineTestContext(t *testing.T) *Context {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	return ctx
}

func assertTransformErr(t *testing.T, err error, wantSubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", wantSubstr)
	}
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Errorf("error = %q, want substring %q", err.Error(), wantSubstr)
	}
}
