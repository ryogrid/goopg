package executor

// operators_pg_get_publication_tables.go — pg_get_publication_tables(VARIADIC text[]) SRF.
//
// Returns one row per (publication, table) pair in the supplied publication
// name set. The argument list accepts either a single text[] (the VARIADIC
// spread shape libpqrcv emits) or any number of plain text values; an empty
// argument list returns every (publication, table) pair the PubSub registry
// holds. The output schema is PG 18's (pubid oid, relid oid, attrs
// int2vector, qual pg_node_tree). attrs lists the published attnums
// (publicationPublishedAttnums); qual is the row filter (PublicationRowFilter); formerly NULL since goopg did not model
// row filters. M0103-0008 probe-survival, M0149-0048b.

import (
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
)

type pgGetPublicationTablesOp struct {
	plan *optimizer.PgGetPublicationTables
	ctx  *Context
	rows []Row
	pos  int

	// outerSlot carries the lateral outer row when the op sits on
	// the right of a `Join.Lateral == true` (M0103-0008 rung 6).
	// Bound by the parent joinOp via BindLateralOuter before each
	// per-outer-row Open. nil means "no lateral binding" — Args
	// must reduce to constants in that case (the original
	// non-lateral SRF entry path).
	outerSlot SlotView
}

func newPgGetPublicationTablesOp(p *optimizer.PgGetPublicationTables) *pgGetPublicationTablesOp {
	return &pgGetPublicationTablesOp{plan: p}
}

func (o *pgGetPublicationTablesOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *pgGetPublicationTablesOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.rows = nil
	o.pos = 0
	// Evaluate every argument expression to a Datum, then delegate to the
	// shared row-builder. ProjectSet (M0103-0008 final sub-step) reuses the
	// same builder once the publisher's libpqrcv probe has materialised the
	// aggregated text[] of publication names. The outerSlot is non-nil only
	// when a parent Join.Lateral has bound an outer row (M0103-0008 rung 6);
	// passing it through evalExprSlot lets ColumnRefs into the outer FROM
	// sibling resolve.
	args := make([]Datum, 0, len(o.plan.Args))
	for _, a := range o.plan.Args {
		d, err := evalExprSlot(a, o.outerSlot, ctx)
		if err != nil {
			return err
		}
		args = append(args, d)
	}
	rows, err := buildPgGetPublicationTablesRows(ctx, args)
	if err != nil {
		return err
	}
	o.rows = rows
	return nil
}

func (o *pgGetPublicationTablesOp) Close() error { return nil }

// BindLateralOuter binds the outer row's slot for lateral arg
// evaluation. Called by joinOp before each per-outer-row Open when
// `plan.Lateral == true`. Passing nil clears the binding.
func (o *pgGetPublicationTablesOp) BindLateralOuter(slot SlotView) {
	o.outerSlot = slot
}

func (o *pgGetPublicationTablesOp) Next() (TupleSlot, error) {
	if o.pos >= len(o.rows) {
		return nil, EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return SlotFromRow(nil, row), nil
}

// buildPgGetPublicationTablesRows is the shared row-builder reused by both
// the FROM-clause SRF operator and ProjectSet's per-input-row evaluator
// (M0103-0008). args carries the already-evaluated argument Datums; an
// empty list returns every (publication, table) pair the registry holds.
func buildPgGetPublicationTablesRows(ctx *Context, args []Datum) ([]Row, error) {
	want, all := resolvePublicationFilterFromDatums(args)
	if ctx.PubSub == nil {
		return nil, nil
	}
	pubs := ctx.PubSub.PublicationsForDBOid(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	var wanted []*catalog.Publication
	for _, pub := range pubs {
		if _, ok := want[pub.Name]; all || ok {
			wanted = append(wanted, pub)
		}
	}
	rows := make([]Row, 0)
	for _, r := range publishedRelations(ctx, wanted) {
		pub, t := r.pub, r.table
		// M0103-0008 rung 16: emit relid as a KindInt numeric OID so it
		// hash-joins against pg_class.oid (which TypedVirtualCell converts
		// from the virtual-row string to KindInt). NULL for t.OID==0.
		relidDatum := NullDatum
		if t.OID != 0 {
			relidDatum = NewIntDatum(int64(t.OID))
		}
		attrs := NullDatum
		if nums := publicationPublishedAttnums(pub, t); len(nums) > 0 {
			// As the virtual pg_index.indkey cell carries it.
			attrs = NewStringDatum(attnumsText(nums))
		}
		qual := NullDatum
		if q, ok := catalog.PublicationRowFilter(pub, t.Schema, t.Name); ok {
			qual = NewStringDatum(q)
		}
		rows = append(rows, Row{
			NewIntDatum(int64(pub.OID)),
			relidDatum,
			attrs,
			qual, // prqual (M0149-0059c)
		})
	}
	return rows, nil
}

// publishedRel is one (publication, table) pair of pg_get_publication_tables.
type publishedRel struct {
	pub   *catalog.Publication
	table *catalog.Table
}

// publishedRelations lists the tables pubs publish, in publication order.
func publishedRelations(ctx *Context, pubs []*catalog.Publication) []publishedRel {
	var rels []publishedRel
	viaroot := false
	for _, pub := range pubs {
		viaroot = viaroot || pub.PublishViaRoot
		for _, t := range publicationTablesForCtx(ctx, pub) {
			rels = append(rels, publishedRel{pub, t})
		}
	}
	// filter_partitions (pg_publication.c): once any of the publications
	// publishes via its partition root, a partition whose ancestor is also
	// listed is dropped, so its rows are not synchronized twice.
	// M0149-0059c.
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok && viaroot {
		listed := map[uint32]bool{}
		for _, r := range rels {
			listed[r.table.OID] = true
		}
		kept := rels[:0]
		for _, r := range rels {
			skip := false
			for _, anc := range catalog.PartitionAncestorOIDs(im, r.table) {
				if listed[anc] {
					skip = true
					break
				}
			}
			if !skip {
				kept = append(kept, r)
			}
		}
		rels = kept
	}
	return rels
}

// resolvePublicationFilterFromDatums flattens every argument Datum into a
// publication-name set. NULL Datums are skipped. An empty argument list
// signals "no filter, accept all". Datums whose StringValue is a
// brace-wrapped text-array are spread element-by-element.
func resolvePublicationFilterFromDatums(args []Datum) (map[string]struct{}, bool) {
	if len(args) == 0 {
		return nil, true
	}
	want := make(map[string]struct{})
	for _, d := range args {
		if d.IsNull() {
			continue
		}
		for _, name := range flattenTextArg(d) {
			name = strings.TrimSpace(name)
			if name != "" {
				want[name] = struct{}{}
			}
		}
	}
	return want, false
}

// flattenTextArg decodes a Datum produced by a publication-name argument into
// a list of strings. text[] payloads come through as a brace-wrapped string
// (goopg's StringValue format for array Datums) — split on commas with
// rudimentary escape handling. Plain text values pass through as-is.
func flattenTextArg(d Datum) []string {
	s := d.StringValue()
	if s == "" {
		return nil
	}
	if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
		return parseTextArray(s)
	}
	return []string{s}
}

// publicationTablesForCtx resolves the set of tables a Publication advertises.
// AllTables expands to every base table in the catalog; otherwise the
// per-publication Tables list (qualified names) is resolved against the
// catalog so the returned *Table carries the live OID. Schema-only entries
// that no longer exist are silently skipped to mirror upstream's behaviour
// against a dropped table.
func publicationTablesForCtx(ctx *Context, pub *catalog.Publication) []*catalog.Table {
	if ctx.Catalog == nil {
		return nil
	}
	if pub.AllTables {
		if in, ok := ctx.Catalog.(*catalog.InMemory); ok {
			// GetAllTablesPublicationRelations: the current database's
			// publishable tables only (is_publishable_class). M0149-0041b.
			out := catalog.AllTablesPublicationRelations(in, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), pub.PublishViaRoot)
			sort.Slice(out, func(i, j int) bool {
				if out[i].Schema != out[j].Schema {
					return out[i].Schema < out[j].Schema
				}
				return out[i].Name < out[j].Name
			})
			return out
		}
		return nil
	}
	out := make([]*catalog.Table, 0, len(pub.Tables))
	seen := map[uint32]bool{}
	for _, qname := range pub.Tables {
		schema, name := splitQualifiedTable(qname)
		// The current database's table (its sibling branches above and
		// below pass the database too): looked up in the default database, a
		// FOR TABLE publication in another database listed nothing, so a
		// subscription to it synced no table (100_bugs.pl bug #16643).
		// M0149-0073b.
		t, ok := ctx.Catalog.LookupTable(parser.ObjectName{Schema: schema, Name: name}, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		if !ok {
			continue
		}
		// A partitioned member is published as its leaf partitions
		// (GetPubPartitionOptionRelations, PUBLICATION_PART_LEAF: goopg does
		// not model publish_via_partition_root). M0149-0054b.
		if in, ok := ctx.Catalog.(*catalog.InMemory); ok && len(t.PartitionKey) > 0 && !pub.PublishViaRoot {
			for _, leaf := range catalog.PublicationLeafTables(in, t, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
				if !seen[leaf.OID] {
					seen[leaf.OID] = true
					out = append(out, leaf)
				}
			}
			continue
		}
		seen[t.OID] = true
		out = append(out, t)
	}
	// FOR TABLES IN SCHEMA members: the schemas' tables as of now
	// (GetSchemaPublicationRelations), deduplicated against the FOR TABLE
	// members as pg_get_publication_tables does. M0149-0053a.
	if in, ok := ctx.Catalog.(*catalog.InMemory); ok && len(pub.Schemas) > 0 {
		for _, t := range catalog.PublicationSchemaTablesMode(in, pub.Schemas, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), pub.PublishViaRoot) {
			if !seen[t.OID] {
				seen[t.OID] = true
				out = append(out, t)
			}
		}
	}
	return out
}

// splitQualifiedTable splits "schema.name" into ("schema", "name");
// returns ("", qname) if there is no dot.
func splitQualifiedTable(qname string) (string, string) {
	i := strings.IndexByte(qname, '.')
	if i < 0 {
		return "", qname
	}
	return qname[:i], qname[i+1:]
}

// publicationPublishedAttnums is pg_get_publication_tables' attrs when the
// publication has no column list: every non-dropped column except a
// virtual generated one, and a stored generated one only under
// publish_generated_columns = stored (pg_publication.c). A PG 18
// subscriber's tablesync copies exactly these columns
// (fetch_remote_table_info).
func publicationPublishedAttnums(pub *catalog.Publication, t *catalog.Table) []int16 {
	if cols, ok := pub.Columns[t.QualifiedName()]; ok {
		// A column list: exactly its columns (prattrs).
		return publicationColumnAttnums(t, cols)
	}
	nums := make([]int16, 0, len(t.Columns))
	for _, col := range t.Columns {
		if col.Dropped {
			continue
		}
		if col.GeneratedExpr != "" && (col.GeneratedVirtual || pub.GenColsType() != 's') {
			continue
		}
		nums = append(nums, int16(col.Ordinal+1))
	}
	return nums
}
