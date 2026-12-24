package executor

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// seqOwner is the column a sequence belongs to: serial, identity, OWNED BY. The
// table goes by its OID, which a rename or another schema leaves alone.
type seqOwner struct {
	table  uint32
	column string
}

// SetSequenceOwner records the owner of a sequence. Table 0 is OWNED BY NONE.
func SetSequenceOwner(name string, table uint32, column string, dbOid ...uint32) {
	if s := loadSequence(name, resolveSeqDBOid(dbOid)); s != nil {
		s.mu.Lock()
		s.owner = seqOwner{table, column}
		s.mu.Unlock()
	}
}

func loadSequence(name string, dbOid uint32) *seqState {
	if v, ok := seqRegistry.Load(seqKey(name, dbOid)); ok {
		return v.(*seqState)
	}
	return nil
}

func (s *seqState) ownedBy(table uint32, column string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner.table == table && (column == "" || strings.EqualFold(s.owner.column, column))
}

func (s *seqState) ownedBySome() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner.table != 0
}

// ownedSequences returns the registered names of the sequences of a column, or
// with column "" of the whole table.
func ownedSequences(cat catalog.Catalog, table uint32, column string, dbOid uint32) []string {
	if table == 0 {
		return nil
	}
	var names []string
	seqRegistry.Range(func(_, v any) bool {
		s := v.(*seqState)
		if s.dbOid != dbOid || !s.ownedBy(table, column) {
			return true
		}
		if name := s.name(); sequenceRelation(cat, name, dbOid) != nil {
			names = append(names, name)
		}
		return true
	})
	slices.Sort(names)
	return names
}

func (s *seqState) name() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.schema == "" || s.schema == "public" {
		return s.seqName
	}
	return s.schema + "." + s.seqName
}

func sequenceRelation(cat catalog.Catalog, name string, dbOid uint32) *catalog.Table {
	if cat == nil {
		return nil
	}
	schema, bare := splitSeqName(name)
	if tbl, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: bare}, dbOid); ok && tbl.IsSequence {
		return tbl
	}
	return nil
}

// columnSequences remembers what columnSequence found: it runs for each row.
var columnSequences sync.Map // map[columnSequenceKey]string

type columnSequenceKey struct {
	dbOid uint32
	owner seqOwner
}

// columnSequence returns the registered name of the sequence a serial or
// identity column takes its values from, or "".
func columnSequence(cat catalog.Catalog, tbl *catalog.Table, column string, dbOid uint32) string {
	key := columnSequenceKey{dbOid, seqOwner{tbl.OID, column}}
	if v, ok := columnSequences.Load(key); ok {
		if s := loadSequence(v.(string), dbOid); s != nil && s.ownedBy(tbl.OID, column) && sequenceRelation(cat, v.(string), dbOid) != nil {
			return v.(string)
		}
		columnSequences.Delete(key)
	}
	names := ownedSequences(cat, tbl.OID, column, dbOid)
	if len(names) == 0 {
		// A partition has the identity columns of its parent.
		im, ok := underlyingInMemory(cat)
		if !ok {
			return ""
		}
		if parent, ok := im.PartitionParentOf(tbl.OID); ok {
			if p, ok := im.LookupTableByOID(parent, dbOid); ok {
				return columnSequence(cat, p, column, dbOid)
			}
		}
		return ""
	}
	// OWNED BY can give the column further sequences.
	name := names[0]
	for _, n := range names {
		s := loadSequence(n, dbOid)
		if s == nil {
			continue
		}
		s.mu.Lock()
		implicit := s.colSpelling != "" || s.identityKind != 0
		s.mu.Unlock()
		if implicit {
			name = n
			break
		}
	}
	columnSequences.Store(key, name)
	return name
}

// renameSequenceOwnerColumn follows RENAME COLUMN.
func renameSequenceOwnerColumn(ctx *Context, tbl *catalog.Table, old, column string) {
	dbOid := ctxSeqDBOid(ctx)
	for _, name := range ownedSequences(ctx.Catalog, tbl.OID, old, dbOid) {
		saveSequences(ctx, false, dbOid, name)
		SetSequenceOwner(name, tbl.OID, column, dbOid)
	}
}

// sequenceMoved follows a new name or schema of the relation seq, which the
// registry has under the name old. defaults come from sequenceDefaults, called
// before the change.
func (o *ddlOp) sequenceMoved(seq *catalog.Table, old string, defaults []sequenceDefault) error {
	dbOid := ctxSeqDBOid(o.ctx)
	name := sequenceName(seq)
	saveSequences(o.ctx, false, dbOid, old, name)
	if RenameSequence(old, name, dbOid) {
		if o.ctx.WAL != nil {
			dropSequenceCatalogHeapRow(o.ctx, foldSeqName(old), dbOid)
		}
		WALLogSequenceState(o.ctx, name)
	}
	written := map[uint32]bool{}
	for _, d := range defaults {
		value := d.name.Value
		recordCatalogUndo(o.ctx, func() { d.name.Value = value })
		d.name.Value = pgQuoteIdent(seq.Name)
		if d.qualified || seq.Schema != d.schema {
			d.name.Value = quoteQualifiedIdentifier(cmp.Or(seq.Schema, "public"), seq.Name)
		}
	}
	for _, d := range defaults {
		if written[d.table.OID] || !catalogHeapSyncAvailable(o.ctx) {
			continue
		}
		written[d.table.OID] = true
		if err := rewriteTableCatalogRows(o.ctx, d.table); err != nil {
			return err
		}
	}
	return nil
}


// sequenceDefault is the sequence name in a column default. PostgreSQL stores
// the OID, so the default follows the sequence.
type sequenceDefault struct {
	table     *catalog.Table
	column    string
	name      *parser.StringConst
	schema    string
	qualified bool
}

// sequenceDefaults returns the defaults that call nextval for the sequence.
func sequenceDefaults(ctx *Context, seq *catalog.Table) []sequenceDefault {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	dbOid := ctxSeqDBOid(ctx)
	var found []sequenceDefault
	for _, tbl := range im.UserTableHandles(dbOid) {
		for i := range tbl.Columns {
			if tbl.Columns[i].Dropped {
				continue
			}
			nextvalNames(tbl.Columns[i].DefaultExpr, func(name *parser.StringConst) {
				schema, bare, ok := splitRegQualifiedName(name.Value)
				if !ok || catalog.IsStoredName(schema) {
					return // follows by itself
				}
				rel, ok := lookupTableOnSearchPath(ctx, parser.ObjectName{Schema: schema, Name: bare}, dbOid)
				if !ok && schema == "" {
					rel, ok = im.LookupTable(catalog.ExplicitName(tbl.Schema, bare), dbOid)
				}
				if ok && rel.OID == seq.OID {
					found = append(found, sequenceDefault{tbl, tbl.Columns[i].Name, name, seq.Schema, schema != ""})
				}
			})
		}
	}
	return found
}

// serialDefaults returns the default of the serial column that owns the sequence.
func serialDefaults(ctx *Context, seq *catalog.Table) []sequenceDefault {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	dbOid := ctxSeqDBOid(ctx)
	name := sequenceName(seq)
	for _, tbl := range im.UserTableHandles(dbOid) {
		for _, c := range tbl.Columns {
			if !c.Dropped && c.DefaultExpr == nil && catalog.IsSerialTypeName(c.Type.Name) && columnSequence(im, tbl, c.Name, dbOid) == name {
				return []sequenceDefault{{table: tbl, column: c.Name}}
			}
		}
	}
	return nil
}

// nextvalNames calls f for the constant arguments of nextval in e. A cast to
// anything but regclass is no reference to the sequence.
func nextvalNames(e parser.Expr, f func(*parser.StringConst)) {
	switch x := e.(type) {
	case *parser.FuncCall:
		for _, a := range x.Args {
			if strings.EqualFold(x.Name.Name, "nextval") {
				if c, ok := a.(*parser.CastExpr); ok && strings.EqualFold(c.Type.Name, "regclass") {
					a = c.Operand
				}
				if name, ok := a.(*parser.StringConst); ok {
					f(name)
					continue
				}
			}
			nextvalNames(a, f)
		}
	case *parser.BinaryOp:
		nextvalNames(x.Left, f)
		nextvalNames(x.Right, f)
	case *parser.CastExpr:
		nextvalNames(x.Operand, f)
	}
}

// sharedSerialColumn is the column c of parent in a child: the child takes its
// values from the sequence of the parent.
func sharedSerialColumn(ctx *Context, parent *catalog.Table, c catalog.Column) catalog.Column {
	if !catalog.IsSerialTypeName(c.Type.Name) {
		return c
	}
	name := columnSequence(ctx.Catalog, parent, c.Name, ctxSeqDBOid(ctx))
	seq := sequenceRelation(ctx.Catalog, name, ctxSeqDBOid(ctx))
	if seq == nil {
		return c
	}
	c.Type.Name = serialBaseType(c.Type.Name)
	c.NotNull = true
	if c.DefaultExpr != nil {
		return c
	}
	c.DefaultExpr = &parser.FuncCall{
		Name: parser.ObjectName{Name: "nextval"},
		Args: []parser.Expr{&parser.CastExpr{Operand: &parser.StringConst{Value: sequenceReference(seq)}, Type: parser.ObjectName{Name: "regclass"}}},
	}
	return c
}

func serialBaseType(serial string) string {
	switch strings.ToLower(serial) {
	case "bigserial", "serial8":
		return "int8"
	case "smallserial", "serial2":
		return "int2"
	}
	return "int4"
}

// sequenceReference is the text regclassin reads as this sequence.
func sequenceReference(seq *catalog.Table) string {
	schema := cmp.Or(seq.Schema, "public")
	return quoteQualifiedIdentifier(schema, seq.Name)
}

// ownerColumn finds the owner in a sequence's payload.
func ownerColumn(cat catalog.Catalog, p xlog.SequenceStatePayload) (*catalog.Table, int) {
	im, ok := underlyingInMemory(cat)
	if !ok || p.OwnerTable == 0 {
		return nil, 0
	}
	tbl, ok := im.LookupTableByOID(p.OwnerTable, catalog.NamespaceDBOid(p.DBOid))
	if !ok {
		return nil, 0
	}
	for i := range tbl.Columns {
		if !tbl.Columns[i].Dropped && strings.EqualFold(tbl.Columns[i].Name, p.OwnerColumn) {
			return tbl, i
		}
	}
	return nil, 0
}

// releaseColumnSequence prepares ALTER SEQUENCE ... OWNED BY: a serial column
// that loses its sequence goes on taking values from it, by its default.
func (o *ddlOp) releaseColumnSequence(s *seqState, owner seqOwner) error {
	s.mu.Lock()
	old, serial, identity := s.owner, s.colSpelling != "", s.identityKind != 0
	s.mu.Unlock()
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || old == owner || !serial && !identity {
		return nil
	}
	tbl, ok := im.LookupTableByOID(old.table, ctxSeqDBOid(o.ctx))
	if !ok {
		return nil
	}
	if identity {
		return &ExecError{Code: "0A000", Message: "cannot change ownership of identity sequence",
			Detail: fmt.Sprintf("Sequence \"%s\" is linked to table \"%s\".", s.seqName, tbl.Name)}
	}
	cols := tbl.Columns
	recordCatalogUndo(o.ctx, func() { tbl.Columns = cols })
	tbl.Columns = slices.Clone(cols)
	for i := range tbl.Columns {
		if !tbl.Columns[i].Dropped && strings.EqualFold(tbl.Columns[i].Name, old.column) {
			tbl.Columns[i] = sharedSerialColumn(o.ctx, tbl, tbl.Columns[i])
		}
	}
	s.mu.Lock()
	s.colSpelling = ""
	s.mu.Unlock()
	if !catalogHeapSyncAvailable(o.ctx) {
		return nil
	}
	return rewriteTableCatalogRows(o.ctx, tbl)
}

// serialSequence is pg_get_serial_sequence.
func serialSequence(ctx *Context, table, column string) (Datum, error) {
	schema, bare, ok := splitRegQualifiedName(table)
	if !ok {
		return NullDatum, &ExecError{Code: "42602", Message: "invalid name syntax"}
	}
	name := parser.ObjectName{Schema: schema, Name: bare}
	if err := checkSchemaUsage(ctx, schema, 0); err != nil {
		return NullDatum, err
	}
	tbl, ok := lookupTableOnSearchPath(ctx, name, ctxSeqDBOid(ctx))
	if !ok {
		return NullDatum, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", name.String())}
	}
	if columnNumber(tbl, column) < 0 {
		return NullDatum, &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", column, bare)}
	}
	names := ownedSequences(ctx.Catalog, tbl.OID, column, ctxSeqDBOid(ctx))
	if len(names) == 0 {
		return NullDatum, nil
	}
	seq := sequenceRelation(ctx.Catalog, names[0], ctxSeqDBOid(ctx))
	if seq.Temp {
		return NewStringDatum(quoteQualifiedIdentifier("pg_temp", seq.Name)), nil // get_namespace_name_or_temp
	}
	return NewStringDatum(quoteQualifiedIdentifier(cmp.Or(seq.Schema, "public"), seq.Name)), nil
}

// AdoptColumnSequences registers the sequences of serial and identity columns
// that have a relation but no definition: an earlier version did not store it
// outside the schema public. It returns their names.
func AdoptColumnSequences(im *catalog.InMemory, dbOid uint32) []string {
	var names []string
	for _, tbl := range im.UserTableHandles(dbOid) {
		for i := range tbl.Columns {
			c := &tbl.Columns[i]
			if c.Dropped || !c.IdentityColumn && !c.LoadedHasDef {
				continue
			}
			obj := parser.ObjectName{Schema: tbl.Schema, Name: strings.ToLower(tbl.Name + "_" + c.Name + "_seq")}
			seq, ok := im.LookupTable(obj, dbOid)
			if !ok || !seq.IsSequence || loadSequence(sequenceName(seq), dbOid) != nil {
				continue
			}
			p := xlog.SequenceStatePayload{
				Name: sequenceName(seq), Start: 1, Increment: 1, Min: 1, Cache: 1, Current: 1,
				OwnerTable: tbl.OID, OwnerColumn: c.Name, DBOid: dbOid,
			}
			switch catalog.TypeNameToOID(c.Type.Name) {
			case catalog.OIDInt2:
				p.DataType, p.ColSpelling, p.Max = "smallint", "smallserial", math.MaxInt16
			case catalog.OIDInt4:
				p.DataType, p.ColSpelling, p.Max = "integer", "serial", math.MaxInt32
			case catalog.OIDInt8:
				p.DataType, p.ColSpelling, p.Max = "bigint", "bigserial", math.MaxInt64
			default:
				continue
			}
			if c.IdentityColumn {
				p.ColSpelling, p.IdentityKind = "", 1
				if c.IdentityAlways {
					p.IdentityKind = 2
				}
			} else {
				c.Type.Name = p.ColSpelling
			}
			RestoreSequenceFromWAL(p)
			CreateSequenceCatalogRelation(im, parser.ObjectName{Schema: seq.Schema, Name: seq.Name}, p.Name, dbOid)
			s := loadSequence(p.Name, dbOid)
			s.hasLogged = false
			s.fromColumn.Store(true)
			names = append(names, sequenceReference(seq))
		}
	}
	slices.Sort(names)
	return names
}

// startAfterColumn sets the counter of an adopted sequence, and stores its
// definition.
func (s *seqState) startAfterColumn(ctx *Context) error {
	if !s.fromColumn.Load() {
		return nil
	}
	s.adopt.Lock()
	defer s.adopt.Unlock()
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || !s.fromColumn.Load() {
		return nil
	}
	s.mu.Lock()
	owner := s.owner
	s.mu.Unlock()
	tbl, ok := im.LookupTableByOID(owner.table, s.dbOid)
	if !ok {
		return nil
	}
	last, found := int64(0), false
	for _, t := range append([]*catalog.Table{tbl}, allDescendants(im, tbl, 0)...) {
		at := tableColumnIndex(t, owner.column)
		if at < 0 || t.PartitionMethod != "" || t.ForeignServerName != "" {
			continue
		}
		if err := scanForRewrite(ctx, ctx.Catalog.RelFileNode(t), t.Columns, func(row Row) error {
			if v := row[at]; v.Kind == KindInt && (!found || v.Int > last) {
				last, found = v.Int, true
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if found && last >= s.start {
		s.current.Store(last)
		s.called.Store(true)
	}
	WALLogSequenceState(ctx, s.name())
	s.fromColumn.Store(false)
	return nil
}
