package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// domainOf says of which domain, or array of a domain, e is. exprType gives the base type.
func domainOf(cat catalog.Catalog, e Expr) catalog.DomainOIDs {
	if x, ok := e.(*ColumnRef); ok {
		return catalog.DomainOIDs{Type: x.DomainTypeOID, Elem: x.DomainElemOID}
	}
	if x, ok := e.(*OuterColumnRef); ok {
		return catalog.DomainOIDs{Type: x.DomainTypeOID, Elem: x.DomainElemOID}
	}
	c := domainCatalog(cat)
	if c == nil || e == nil {
		return catalog.DomainOIDs{}
	}
	return domainOIDs(c, typeOrZero(c, e))
}

// domainCatalog is the resolver of cat, nil if there is no domain.
func domainCatalog(cat catalog.Catalog) *parsefunc.Catalog {
	if im := catalog.BaseInMemory(cat); im == nil || !im.HasDomains() {
		return nil
	}
	return parsefunc.NewCatalog(cat)
}

func domainOIDs(c *parsefunc.Catalog, oid uint32) catalog.DomainOIDs {
	if _, ok := c.IsDomain(oid); ok {
		return catalog.DomainOIDs{Type: oid}
	}
	if elem := c.GetElementType(oid); elem != 0 {
		if _, ok := c.IsDomain(elem); ok {
			return catalog.DomainOIDs{Type: oid, Elem: elem}
		}
	}
	return catalog.DomainOIDs{}
}

// aggregateDomain is domainOf for the result of the aggregate call.
func aggregateDomain(cat catalog.Catalog, fc *parser.FuncCall, call *AggregateCall) catalog.DomainOIDs {
	c := domainCatalog(cat)
	if c == nil || call.Arg == nil {
		return catalog.DomainOIDs{}
	}
	args := []Expr{call.Arg}
	if call.Arg2 != nil {
		args = append(append(args, call.Arg2), call.ExtraArgs...)
	}
	return domainOIDs(c, typeOrZero(c, &FuncCall{Name: fc.Name.String(), Args: args}))
}

// oneTypeValuesColumn gives column i of a VALUES list one type, of a domain only if every row
// is of it (select_common_type).
func oneTypeValuesColumn(cat catalog.Catalog, rows [][]Expr, i int) (t catalog.Type, d catalog.DomainOIDs, err error) {
	for r, row := range rows {
		if of := domainOf(cat, row[i]); r == 0 {
			d = of
		} else if of != d {
			d = catalog.DomainOIDs{}
			break
		}
	}
	if err = castValuesColumn(cat, rows, i); err != nil {
		return t, d, err
	}
	if t, err = coerceValuesColumn(rows, i, resolveValuesColumnType(rows, i)); err == nil && d.Type == 0 {
		t = baseType(cat, t)
	}
	return t, d, err
}

func withDomain(c *ColumnRef, d catalog.DomainOIDs) *ColumnRef {
	c.DomainTypeOID, c.DomainElemOID = d.Type, d.Elem
	return c
}

// outputRef is a reference to column idx of the aggregation.
func (agg *aggregateSurface) outputRef(idx, pos int) *ColumnRef {
	sc := agg.output.schema[idx]
	return withDomain(&ColumnRef{pos: pos, Index: idx, Name: sc.Name, Type: sc.Type}, sc.Domain)
}

// elementDomain is the domain that the elements of the array e are of.
func elementDomain(cat catalog.Catalog, e Expr) catalog.DomainOIDs {
	c := domainCatalog(cat)
	if c == nil {
		return catalog.DomainOIDs{}
	}
	return domainOIDs(c, c.GetElementType(c.GetBaseType(typeOrZero(c, e))))
}

// baseType is getBaseType for t, if t names a domain.
func baseType(cat catalog.Catalog, t catalog.Type) catalog.Type {
	c := domainCatalog(cat)
	if c == nil || t.Name == UnknownTypeName {
		return t
	}
	if base, ok := c.IsDomain(c.TypeOID(t)); ok {
		return catalog.Type{Name: c.GoopgTypeName(base)}.SplitArray()
	}
	return t
}

// columnDomains is what stampDomains needs of the target list s, nil if it has no domain.
func columnDomains(s Schema) []catalog.DomainOIDs {
	if !slices.ContainsFunc(s, func(c SchemaColumn) bool { return c.Domain.Type != 0 }) {
		return nil
	}
	out := make([]catalog.DomainOIDs, len(s))
	for i, c := range s {
		out[i] = c.Domain
	}
	return out
}

// stampDomains gives the columns of a finished plan the domains of the target list: a
// scan that computes it has the schema of its table.
func stampDomains(n Node, domains []catalog.DomainOIDs) {
	if n == nil {
		return
	}
	for i, c := range n.Output() {
		if i < len(domains) && c.Domain != domains[i] {
			n.Output()[i].Domain = domains[i]
		}
	}
}

// WireOverride is WireTypeOID; a column that is of an array of a domain is reported so,
// while a domain is replaced by its base type (SendRowDescriptionMessage).
func (c SchemaColumn) WireOverride() uint32 {
	if c.WireTypeOID == 0 && c.Domain.Elem != 0 {
		return c.Domain.Type
	}
	return c.WireTypeOID
}
