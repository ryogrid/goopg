package executor

// ts_token_type(oid) and ts_token_type(text): the token types of a parser, a row each.

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

type tsTokenTypeOp struct {
	plan      *optimizer.TSTokenType
	outerSlot SlotView
	rows      []catalog.TSTokenType
	idx       int
}

func newTSTokenTypeOp(p *optimizer.TSTokenType) *tsTokenTypeOp {
	return &tsTokenTypeOp{plan: p}
}

func (o *tsTokenTypeOp) Schema() optimizer.Schema { return o.plan.Output() }

// BindLateralOuter binds the outer row's slot for lateral arg evaluation
// (unused by pg_dump's own literal-argument call, but kept for parity with
// the other FROM-clause SRF operators in case a future caller correlates it).
func (o *tsTokenTypeOp) BindLateralOuter(slot SlotView) { o.outerSlot = slot }

func (o *tsTokenTypeOp) Open(ctx *Context) error {
	o.rows = nil
	o.idx = 0
	if o.plan.Arg == nil {
		return nil
	}
	argVal, err := evalExprSlot(o.plan.Arg, o.outerSlot, ctx)
	if err != nil {
		return err
	}
	if argVal.IsNull() {
		return nil
	}
	if err := checkTSParser(ctx, argVal); err != nil {
		return err
	}
	o.rows = catalog.DefaultParserTokenTypes
	return nil
}

func (o *tsTokenTypeOp) Next() (TupleSlot, error) {
	if o.idx >= len(o.rows) {
		return nil, EOF
	}
	tt := o.rows[o.idx]
	o.idx++
	row := Row{NewIntDatum(int64(tt.TokID)), NewStringDatum(tt.Alias), NewStringDatum(tt.Description)}
	return SlotFromRow(nil, row), nil
}

func (o *tsTokenTypeOp) Close() error { return nil }

// checkTSParser reports a parser that does not exist, by its OID or its name.
func checkTSParser(ctx *Context, v Datum) error {
	if v.Kind == KindInt {
		im, _ := underlyingInMemory(ctx.Catalog)
		if _, ok := catalog.TSParserByOID(uint32(v.Int)); !ok && (im == nil || !slices.ContainsFunc(im.ListUserTSParsers(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)), func(p *catalog.UserTSParser) bool { return p.OID == uint32(v.Int) })) {
			return &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for text search parser %d", v.Int)}
		}
		return nil
	}
	names, ok := splitRegIdentifiers(v.StringValue())
	if !ok {
		return &ExecError{Code: "42602", Message: "invalid name syntax"}
	}
	name := parser.ObjectName{Name: names[len(names)-1]}
	if len(names) == 2 {
		name.Schema = names[0]
	} else if len(names) > 2 {
		return &ExecError{Code: "42601", Message: "improper qualified name (too many dotted names): " + strings.Join(names, ".")}
	}
	_, _, _, err := lookupTSParser(ctx, name)
	return err
}
