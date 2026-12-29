// Package parsefunc decides which operator or function a call means and which
// coercions its arguments need, after parse_oper.c, parse_func.c and
// parse_coerce.c (docs/design/postgres-fdw/11 §2). It works on type OIDs only,
// so that the planner can import it.
//
// The entry points return errors. The functions below them call Fail for what
// goopg's catalog cannot answer with certainty; a caller of these recovers
// Unresolved.
package parsefunc

import (
	"cmp"
	_ "embed"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// Unresolved is the panic of Fail.
type Unresolved struct{ Reason string }

// Fail gives up on a resolution.
func Fail(reason string) { panic(Unresolved{reason}) }

// FirstGenbkiObjectID is transam.h's: OIDs below it are assigned by hand in
// the .dat files and are the same on every server.
const FirstGenbkiObjectID = 10000

// TypeInfo is the part of a pg_type row resolution reads.
type TypeInfo struct {
	OID       uint32
	Name      string
	Schema    string // "" = pg_catalog
	Len       int
	Category  byte
	Preferred bool
	TypType   byte
	Elem      uint32
	Array     uint32
	BaseType  uint32
	Typmod    int32
	Collation uint32
	Subscript byte // 'a' array, 'r' raw array, 'h' hstore, 'o' other handler, '-' none
	HasTypmod bool // typmodin
	Shell     bool // not typisdefined
}

// ProcInfo is the part of a pg_proc row resolution reads.
type ProcInfo struct {
	OID      uint32
	Name     string
	Schema   string // "" = pg_catalog
	Kind     byte
	Volatile byte
	Strict   bool
	RetSet   bool
	Variadic uint32 // element type, 0 = not variadic
	Defaults int
	RetType  uint32
	SQL      bool // LANGUAGE sql: the planner may inline it
	ArgTypes []uint32
	ArgNames []string // parallel to ArgTypes, or nil
	Cost     float64
	// DefaultSQL holds the default expressions of the last Defaults
	// parameters; of a built-in function in one text.
	DefaultSQL []string
	// OutTypes and OutNames are proallargtypes and proargnames of a
	// procedure, which CALL matches.
	OutTypes []uint32
	OutNames []string
}

// OperInfo is the part of a pg_operator row resolution reads.
type OperInfo struct {
	OID        uint32
	Name       string
	Schema     string // "" = pg_catalog
	Kind       byte   // 'b' or 'l'
	Left       uint32
	Right      uint32
	Result     uint32
	Commutator uint32
	Negator    uint32
	Code       uint32
	CanMerge   bool
	Restrict   uint32 // oprrest
}

type castInfo struct {
	fn      uint32
	context byte // 'i', 'a', 'e'
	method  byte // 'f', 'i', 'b'
}

// AggInfo is the part of a pg_aggregate row resolution reads.
type AggInfo struct {
	Kind   byte // 'n', 'o', 'h'
	Direct int
}

type rangeInfo struct {
	oid, sub, multi, coll uint32
}

// btreeOps are the members of a type's default btree operator class.
type btreeOps struct{ lt, eq, gt uint32 }

type syscat struct {
	types      map[uint32]*TypeInfo
	typeByName map[string]*TypeInfo
	procs      map[uint32]*ProcInfo
	procByName map[string][]*ProcInfo
	opers      map[uint32]*OperInfo
	operByName map[string][]*OperInfo
	operByCode map[uint32][]*OperInfo
	casts      map[[2]uint32]castInfo
	aggs       map[uint32]AggInfo
	ranges     []rangeInfo
	colls      map[uint32]string
	collByName map[string]uint32
	btree      map[uint32]btreeOps
}

//go:embed syscat.tsv
var syscatTSV string

var builtins = sync.OnceValue(loadSyscat)

// loadSyscat parses syscat.tsv; gen-syscat.sh documents the columns.
func loadSyscat() *syscat {
	s := &syscat{
		types: map[uint32]*TypeInfo{}, typeByName: map[string]*TypeInfo{},
		procs: map[uint32]*ProcInfo{}, procByName: map[string][]*ProcInfo{},
		opers: map[uint32]*OperInfo{}, operByName: map[string][]*OperInfo{}, operByCode: map[uint32][]*OperInfo{},
		casts: map[[2]uint32]castInfo{}, aggs: map[uint32]AggInfo{},
		colls: map[uint32]string{}, collByName: map[string]uint32{},
		btree: map[uint32]btreeOps{},
	}
	for _, line := range strings.Split(strings.TrimRight(syscatTSV, "\n"), "\n") {
		f := strings.Split(line, "\t")
		oid := func(i int) uint32 {
			n, err := strconv.ParseUint(f[i], 10, 32)
			if err != nil {
				panic("syscat.tsv: " + line)
			}
			return uint32(n)
		}
		num := func(i int) int {
			n, err := strconv.Atoi(f[i])
			if err != nil {
				panic("syscat.tsv: " + line)
			}
			return n
		}
		switch f[0] {
		case "T":
			t := &TypeInfo{OID: oid(1), Name: f[2], Len: num(3), Category: f[4][0], Preferred: f[5] == "t", TypType: f[6][0],
				Elem: oid(7), Array: oid(8), BaseType: oid(9), Typmod: int32(num(10)), Collation: oid(11), Subscript: f[12][0], HasTypmod: f[13] == "t"}
			s.types[t.OID] = t
			s.typeByName[t.Name] = t
		case "P":
			p := &ProcInfo{OID: oid(1), Name: f[2], Kind: f[3][0], Volatile: f[4][0], Strict: f[5] == "t", RetSet: f[6] == "t",
				Variadic: oid(7), Defaults: num(8), RetType: oid(9), SQL: f[10] == "t"}
			if f[11] != "" {
				for _, a := range strings.Split(f[11], ",") {
					n, _ := strconv.ParseUint(a, 10, 32)
					p.ArgTypes = append(p.ArgTypes, uint32(n))
				}
			}
			p.Cost, _ = strconv.ParseFloat(f[12], 64)
			if f[13] != "" {
				p.ArgNames = strings.Split(f[13], ",")
			}
			if f[14] != "" {
				p.DefaultSQL = f[14:15:15]
			}
			s.procs[p.OID] = p
			s.procByName[p.Name] = append(s.procByName[p.Name], p)
		case "O":
			o := &OperInfo{OID: oid(1), Name: f[2], Kind: f[3][0], Left: oid(4), Right: oid(5), Result: oid(6),
				Commutator: oid(7), Negator: oid(8), Code: oid(9), CanMerge: f[10] == "t"}
			s.opers[o.OID] = o
			s.operByName[o.Name] = append(s.operByName[o.Name], o)
			s.operByCode[o.Code] = append(s.operByCode[o.Code], o)
		case "C":
			s.casts[[2]uint32{oid(1), oid(2)}] = castInfo{fn: oid(3), context: f[4][0], method: f[5][0]}
		case "A":
			s.aggs[oid(1)] = AggInfo{Kind: f[2][0], Direct: num(3)}
		case "R":
			s.ranges = append(s.ranges, rangeInfo{oid: oid(1), sub: oid(2), multi: oid(3), coll: oid(4)})
		case "L":
			s.colls[oid(1)] = f[2]
			s.collByName[f[2]] = oid(1)
		case "B":
			s.btree[oid(1)] = btreeOps{lt: oid(2), eq: oid(3), gt: oid(4)}
		}
	}
	for _, e := range catalog.PGOperatorAllEntries() {
		if o := s.opers[e.OID]; o != nil {
			o.Restrict = e.Restrict
		}
	}
	return s
}

// Catalog answers resolution's catalog lookups: the built-in rows from
// PostgreSQL's own catalogs, user objects from goopg's.
type Catalog struct {
	*syscat
	cat  catalog.Catalog
	mem  *catalog.InMemory
	db   uint32
	path []string // schemas searched for unqualified names

	userCasts map[[2]uint32]castInfo
	// castsUnknown: a CREATE CAST names a type that cannot be identified, so
	// no coercion decision is certain.
	castsUnknown bool
	session      *catalog.SearchPathCatalog // nil without a session
}

// Source is the catalog that c reads, nil if it knows only built-in objects.
func (c *Catalog) Source() catalog.Catalog { return c.cat }

// NewCatalog wraps a session's catalog. A nil cat knows only built-in objects.
func NewCatalog(cat catalog.Catalog) *Catalog {
	c := &Catalog{syscat: builtins(), cat: cat, db: catalog.DefaultDBOid, path: []string{"public"}}
	for cur := cat; cur != nil; {
		switch x := cur.(type) {
		case *catalog.InMemory:
			c.mem = x
			c.loadUserCasts()
			return c
		case *catalog.SearchPathCatalog:
			c.db, c.session = catalog.NamespaceDBOid(x.DBOid), x
			if x.OperatorSchemas != nil || x.GetSchemas != nil {
				// Functions and operators are not looked for in a temporary schema.
				c.path = slices.DeleteFunc(slices.Clone(x.OperatorPath()), catalog.IsTempSchemaName)
			}
		}
		u, ok := cur.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return c
		}
		cur = u.Unwrap()
	}
	return c
}

func (c *Catalog) loadUserCasts() {
	for _, uc := range c.mem.ListCasts(c.db) {
		src, dst := uc.SourceOID, uc.TargetOID
		if src == 0 || dst == 0 {
			src, dst = c.TypeOID(catalog.Type{Name: uc.SourceType}), c.TypeOID(catalog.Type{Name: uc.TargetType})
		}
		if src == 0 || dst == 0 || uc.Method == "" {
			c.castsUnknown = true
			continue
		}
		ci := castInfo{fn: uc.FuncOID, context: 'e', method: uc.Method[0]}
		if uc.Context != "" {
			ci.context = uc.Context[0]
		}
		if c.userCasts == nil {
			c.userCasts = map[[2]uint32]castInfo{}
		}
		c.userCasts[[2]uint32{src, dst}] = ci
	}
}

func (c *Catalog) cast(src, dst uint32) (castInfo, bool) {
	if ci, ok := c.casts[[2]uint32{src, dst}]; ok {
		return ci, true
	}
	ci, ok := c.userCasts[[2]uint32{src, dst}]
	if !ok && dst >= FirstGenbkiObjectID {
		// CREATE TYPE AS RANGE makes a cast to the multirange type.
		if r, multi := c.rangeByMultirange(dst); multi && r.oid == src {
			return castInfo{context: 'e', method: 'b'}, true
		}
	}
	return ci, ok
}

func (c *Catalog) schemaName(oid uint32) string {
	if oid == 0 {
		return "public"
	}
	if c.mem != nil {
		if n := c.mem.SchemaNameForOID(oid); n != "" {
			return n
		}
	}
	return "public"
}

// informationSchemaDomains are the domains of information_schema.sql.
var informationSchemaDomains = map[string]struct {
	base      uint32
	typmod    int32
	collation uint32
}{
	"cardinal_number": {base: Int4OID, typmod: -1},
	"character_data":  {base: VarcharOID, typmod: -1, collation: CCollationOID},
	"sql_identifier":  {base: NameOID, typmod: -1, collation: CCollationOID},
	"time_stamp":      {base: TimestamptzOID, typmod: 2},
	"yes_or_no":       {base: VarcharOID, typmod: 3 + 4, collation: CCollationOID},
}

// Type returns the type's row, or nil.
func (c *Catalog) Type(oid uint32) *TypeInfo {
	if t := c.types[oid]; t != nil {
		return t
	}
	if c.mem == nil || oid < FirstGenbkiObjectID {
		return nil
	}
	arrayOf := func(elem uint32, name, schema string, coll uint32) *TypeInfo {
		return &TypeInfo{OID: oid, Name: "_" + name, Schema: schema, Len: -1, Category: 'A', TypType: 'b', Elem: elem, Typmod: -1, Collation: coll, Subscript: 'a'}
	}
	if name, ok := catalog.InformationSchemaTypeName(oid); ok {
		name, isArray := strings.CutSuffix(name, "[]")
		d := informationSchemaDomains[name]
		if isArray {
			elem, _ := catalog.InformationSchemaTypeOID(name)
			return arrayOf(elem, name, "information_schema", d.collation)
		}
		b := c.types[d.base]
		array, _ := catalog.InformationSchemaTypeOID(name + "[]")
		return &TypeInfo{OID: oid, Name: name, Schema: "information_schema", Len: b.Len, Category: b.Category, TypType: 'd', Array: array,
			BaseType: d.base, Typmod: d.typmod, Collation: d.collation, Subscript: '-'}
	}
	if e, ok := c.mem.LookupEnumByOID(oid); ok {
		return &TypeInfo{OID: oid, Name: e.Name, Schema: c.schemaName(e.NamespaceOID), Len: 4, Category: 'E', TypType: 'e', Array: e.ArrayOID, Typmod: -1, Subscript: '-'}
	}
	if e, ok := c.mem.LookupEnumByArrayOID(oid); ok {
		return arrayOf(e.OID, e.Name, c.schemaName(e.NamespaceOID), 0)
	}
	if r, ok := c.mem.LookupCompositeTypeByOID(oid); ok {
		if r.Base != nil { // CREATE TYPE (input = ...)
			return &TypeInfo{OID: oid, Name: r.Name, Schema: c.compositeSchema(r, ""), Len: -1, Category: 'U', TypType: 'b', Array: r.ArrayOID, Typmod: -1, Subscript: c.subscriptHandler(r.Base), Shell: !r.Base.Defined}
		}
		return &TypeInfo{OID: oid, Name: r.Name, Schema: c.compositeSchema(r, ""), Len: -1, Category: 'C', TypType: 'c', Array: r.ArrayOID, Typmod: -1, Subscript: '-'}
	}
	if r, ok := c.mem.LookupCompositeTypeByArrayOID(oid); ok {
		return arrayOf(r.OID, r.Name, c.compositeSchema(r, ""), 0)
	}
	if r, ok := c.mem.LookupRangeTypeByOID(oid); ok {
		return &TypeInfo{OID: oid, Name: r.Name, Schema: c.schemaName(r.NamespaceOID), Len: -1, Category: 'R', TypType: 'r', Array: r.ArrayOID, Typmod: -1, Subscript: '-'}
	}
	if r, ok := c.mem.LookupRangeTypeByArrayOID(oid); ok {
		return arrayOf(r.OID, r.Name, c.schemaName(r.NamespaceOID), 0)
	}
	if r, ok := c.mem.LookupRangeTypeByMultirangeOID(oid); ok {
		return &TypeInfo{OID: oid, Name: r.MultirangeName, Schema: c.schemaName(r.MultirangeNamespaceOID), Len: -1, Category: 'R', TypType: 'm', Array: r.MultirangeArrayOID, Typmod: -1, Subscript: '-'}
	}
	if d, ok := c.mem.LookupDomainByOID(oid); ok {
		base := d.BaseOID
		if base == 0 {
			base = c.TypeOID(d.Base)
		}
		b := c.Type(base)
		if b == nil {
			return nil
		}
		coll := b.Collation
		if d.Collation != 0 {
			coll = d.Collation
		}
		return &TypeInfo{OID: oid, Name: d.Name, Schema: c.schemaName(d.EffectiveTypeNamespace()), Len: b.Len, Category: b.Category, TypType: 'd', Array: d.ArrayOID,
			BaseType: base, Typmod: c.ColumnTypmod(base, d.Base.Args), Collation: coll, Subscript: '-'}
	}
	if d, ok := c.mem.LookupDomainByArrayOID(oid); ok {
		if t := c.Type(d.OID); t != nil {
			return arrayOf(d.OID, d.Name, t.Schema, t.Collation)
		}
	}
	if t, isArray, ok := c.mem.LookupTableByRowTypeOID(oid); ok {
		if isArray {
			return arrayOf(t.RowTypeOID, t.Name, relSchema(t), 0)
		}
		return &TypeInfo{OID: oid, Name: t.Name, Schema: relSchema(t), Len: -1, Category: 'C', TypType: 'c', Array: t.RowTypeOID - 1, Typmod: -1, Subscript: '-'}
	}
	if t, ok := c.mem.LookupTableByOID(oid, c.db); ok && t.RowTypeOID == 0 {
		return &TypeInfo{OID: oid, Name: t.Name, Schema: relSchema(t), Len: -1, Category: 'C', TypType: 'c', Typmod: -1, Subscript: '-'}
	}
	return nil
}

// rowType is the type of a relation's rows. Relations that an old version of
// goopg made have none in the catalog; the relation's OID stands for it.
func (c *Catalog) rowType(t *catalog.Table) (oid, array uint32) {
	if t.RowTypeOID != 0 {
		return t.RowTypeOID, t.RowTypeOID - 1
	}
	if b := catalog.BuiltinRelType(t.OID); b != 0 {
		return b, 0
	}
	return t.OID, 0
}

// HasField reports whether a value of the row type can have a column of this
// name; the columns of a RECORD are not known.
func (c *Catalog) HasField(oid uint32, name string) bool {
	if oid == RecordOID || c.mem == nil {
		return true
	}
	oid = c.GetBaseType(oid)
	if t, _, ok := c.mem.LookupTableByRowTypeOID(oid); ok {
		return slices.ContainsFunc(t.Columns, func(col catalog.Column) bool { return col.Name == name })
	}
	if t, ok := c.mem.LookupCompositeTypeByOID(oid); ok {
		return slices.ContainsFunc(t.Visible(), func(f catalog.CompositeField) bool { return f.Name == name })
	}
	return true
}

// RowFunction reports whether `relation.name` can be the call name(relation.*),
// which ParseFuncOrColumn makes of the name of no column.
func (c *Catalog) RowFunction(t *catalog.Table, name string) bool {
	row := uint32(RecordOID)
	if t.OID != 0 || t.RowTypeOID != 0 {
		row, _ = c.rowType(t)
	}
	return c.RowTypeFunction(row, name)
}

// RowTypeFunction is RowFunction for a value of the row type.
func (c *Catalog) RowTypeFunction(row uint32, name string) bool {
	if len(builtins().procByName[name]) == 0 && !c.HasUserRoutine("", name) {
		return false
	}
	fn, err := c.ResolveFunction(FuncName{Name: name}, []Arg{{Type: row}})
	return err == nil && fn.Coercion == nil && fn.Kind != 'w'
}

// inherits is typeInheritsFrom.
func (c *Catalog) inherits(sub, super uint32) bool {
	if c.mem == nil || !c.IsComplex(sub) || !c.IsComplex(super) {
		return false
	}
	t, _, ok := c.mem.LookupTableByRowTypeOID(c.GetBaseType(sub))
	seen := map[uint32]bool{}
	var find func(t *catalog.Table) bool
	find = func(t *catalog.Table) bool {
		parents := t.InheritsParentOIDs
		if t.PartitionParentOID != 0 {
			parents = append(parents[:len(parents):len(parents)], t.PartitionParentOID)
		}
		for _, oid := range parents {
			if p, ok := c.mem.LookupTableByOID(oid, c.db); ok && !seen[oid] {
				seen[oid] = true
				if p.RowTypeOID == super || find(p) {
					return true
				}
			}
		}
		return false
	}
	return ok && find(t)
}

// typeAliases are the spellings goopg stores for built-in types besides
// pg_type.typname.
var typeAliases = map[string]string{
	"boolean": "bool", "integer": "int4", "int": "int4", "smallint": "int2", "bigint": "int8",
	"serial": "int4", "serial4": "int4", "smallserial": "int2", "serial2": "int2", "bigserial": "int8", "serial8": "int8",
	"real": "float4", "double precision": "float8", "float": "float8", "decimal": "numeric", "dec": "numeric",
	"character varying": "varchar", "character": "bpchar", "bit varying": "varbit", `"char"`: "char",
	"timestamp without time zone": "timestamp", "timestamp with time zone": "timestamptz",
	"time without time zone": "time", "time with time zone": "timetz",
}

// TypeOID is the OID of a goopg type, 0 when it is not certain which
// type the name means.
func (c *Catalog) TypeOID(t catalog.Type) uint32 {
	name, isArray := t.Name, t.IsArray
	for strings.HasSuffix(name, "[]") {
		name, isArray = strings.TrimSpace(strings.TrimSuffix(name, "[]")), true
	}
	name = strings.TrimPrefix(name, "pg_catalog.")
	if a, ok := typeAliases[name]; ok {
		name = a
	}
	if name == "char" && len(t.Args) > 0 {
		name = "bpchar" // char(n); "char" alone is the type of one byte
	}
	oid := uint32(0)
	if b := c.typeByName[name]; b != nil && !strings.HasPrefix(name, "_") {
		if isArray {
			return b.Array
		}
		return b.OID
	} else if b != nil {
		oid = b.OID // an array type by its own name
	} else {
		if t.RowTypeOID != 0 { // a column has the OID of its table type
			if isArray {
				return t.RowTypeOID - 1
			}
			return t.RowTypeOID
		}
		return c.userType(name, isArray)
	}
	if isArray {
		return 0
	}
	return oid
}

// compositeSchema is the schema of a composite type. One that stands for the
// types of several schemas is in asked, or else in the first of them on the path.
func (c *Catalog) compositeSchema(r *catalog.CompositeType, asked string) string {
	if len(r.SameIn) == 0 {
		return c.schemaName(r.NamespaceOID)
	}
	best, at := "", 0
	for _, ns := range r.Schemas() {
		name := cmp.Or(c.schemaName(ns), "public")
		if name == asked {
			return name
		}
		p := c.schemaPosition(name)
		if p < 0 {
			p = len(c.path) + 1
		}
		if best == "" || p < at {
			best, at = name, p
		}
	}
	return best
}

// userType finds a user-defined type by goopg's name for it. goopg's registries
// answer by name alone: of several the one that search_path finds first counts.
func (c *Catalog) userType(name string, isArray bool) uint32 {
	if c.mem == nil || name == "" {
		return 0
	}
	schema := ""
	if i := strings.IndexByte(name, '.'); i >= 0 {
		schema, name = c.realSchema(name[:i]), name[i+1:]
	}
	mem := c.mem
	if schema != "" && !catalog.IsTempSchemaName(schema) {
		mem = mem.ForSession("") // a temporary type of the name hides the one asked for
	}
	if schema != "" && sqlkeywords.IsBuiltinTypeName(name) {
		mem = mem.ByBareTypeName()
	}
	found, pos, ambiguous := uint32(0), 0, false
	add := func(oid, array uint32, in string) {
		if isArray {
			oid = array
		}
		if in == "" {
			in = "public"
		}
		p := c.schemaPosition(in)
		if schema != "" {
			if p = 1; in != schema {
				return
			}
		} else if catalog.IsTempSchemaName(in) {
			p = -1
		} else if p < 0 {
			p = len(c.path) + 1
		}
		switch {
		case found == 0 || p < pos:
			found, pos, ambiguous = oid, p, false
		case p == pos:
			ambiguous = true
		}
	}
	if e, ok := mem.LookupEnum(name, c.db); ok && e != nil {
		add(e.OID, e.ArrayOID, c.schemaName(e.NamespaceOID))
	}
	// Several schemas may have a domain of the name.
	spellings := []string{schema + "." + name}
	if schema == "" {
		spellings = spellings[:0]
		for _, in := range c.path {
			spellings = append(spellings, in+"."+name)
		}
		spellings = append(spellings, name)
	}
	for _, s := range spellings {
		if d, ok := mem.LookupDomain(s, c.db); ok && d != nil {
			add(d.OID, d.ArrayOID, c.schemaName(d.EffectiveTypeNamespace()))
			break
		}
	}
	if r := mem.LookupCompositeType(name, c.db); r != nil {
		add(r.OID, r.ArrayOID, c.compositeSchema(r, schema))
	}
	if r, ok := mem.LookupRangeType(name, c.db); ok && r != nil {
		add(r.OID, r.ArrayOID, c.schemaName(r.NamespaceOID))
	}
	if r, ok := mem.LookupRangeTypeByMultirangeName(name, c.db); ok && r != nil {
		add(r.MultirangeOID, r.MultirangeArrayOID, c.schemaName(r.MultirangeNamespaceOID))
	}
	if t, ok := c.cat.LookupTable(parser.ObjectName{Schema: schema, Name: name}, c.db); ok && t != nil && (!t.Virtual || t.OID >= catalog.FirstUserOID) {
		oid, array := c.rowType(t)
		add(oid, array, t.Schema)
	}
	if ambiguous {
		return 0
	}
	if found == 0 {
		if isArray {
			name += "[]"
		}
		found, _ = catalog.InformationSchemaTypeOID(name)
	}
	return found
}

// subscriptHandler is TypeInfo.Subscript of a base type of the user.
func (c *Catalog) subscriptHandler(b *catalog.BaseType) byte {
	if b == nil || b.Subscript == 0 {
		return '-'
	}
	if c.cat != nil {
		if rs := c.cat.Routines(); rs != nil {
			if r := rs.LookupByOID(b.Subscript); r != nil && r.Symbol() == "hstore_subscript_handler" {
				return 'h'
			}
		}
	}
	return 'o'
}

// Proc returns the function's row, or nil.
func (c *Catalog) Proc(oid uint32) *ProcInfo {
	if p := c.procs[oid]; p != nil {
		return p
	}
	if c.cat == nil || oid < FirstGenbkiObjectID {
		return nil
	}
	if a, ok := c.cat.LookupUserAggregateByOID(oid); ok && a != nil {
		return c.userAggregate(a)
	}
	if rs := c.cat.Routines(); rs != nil {
		if r := rs.LookupByOID(oid); r != nil {
			return c.routine(r)
		}
	}
	return nil
}

// paramType is the type of parameter i, or of the result, of a function; 0 when it
// is not certain.
func (c *Catalog) paramType(t catalog.Type, oids []uint32, i int, schemas []string) uint32 {
	if i < len(oids) && oids[i] != 0 {
		return oids[i]
	}
	if i < len(schemas) && schemas[i] != "" && !strings.Contains(t.Name, ".") {
		if o := c.TypeOID(catalog.Type{Name: schemas[i] + "." + t.Name, IsArray: t.IsArray}); o != 0 {
			return o
		}
	}
	if o := pseudoTypes[t.Name]; o != 0 && !t.IsArray {
		return o
	}
	return c.TypeOID(t)
}

// routine converts a CREATE FUNCTION entry; nil when one of its types is not
// certain or it has features resolution does not model.
func (c *Catalog) routine(r *catalog.Routine) *ProcInfo {
	if r.OID == 0 || r.Aggregate != nil || r.KindChar == "a" {
		return nil
	}
	p := &ProcInfo{OID: r.OID, Name: r.Name, Schema: r.Schema, Kind: 'f', Volatile: 'v', Strict: r.Strict, RetSet: r.ReturnsSet, SQL: r.Language == "sql"}
	if r.IsWindow {
		p.Kind = 'w'
	} else if r.IsProcedure {
		p.Kind = 'p'
	}
	if p.Cost = 100; r.Language == "c" || r.Language == "internal" {
		p.Cost = 1
	}
	if v, err := strconv.ParseFloat(r.Cost, 64); err == nil {
		p.Cost = v
	}
	if r.Volatile != "" {
		p.Volatile = r.Volatile[0]
	}
	if p.Schema == "" {
		p.Schema = "public"
	}
	typ := c.paramType
	for i, t := range r.ArgTypes {
		mode := "i"
		if i < len(r.ArgModes) && r.ArgModes[i] != "" {
			mode = r.ArgModes[i]
		}
		name := ""
		if i < len(r.ArgNames) {
			name = r.ArgNames[i]
		}
		if mode == "o" && p.Kind != 'p' {
			continue
		}
		oid := typ(t, r.ArgTypeOIDs, i, r.ArgTypeSchemas)
		if oid == 0 {
			return nil
		}
		if p.Kind == 'p' {
			p.OutTypes = append(p.OutTypes, oid)
			p.OutNames = append(p.OutNames, name)
			if mode == "o" {
				continue
			}
		}
		if mode == "v" {
			at := c.Type(oid)
			switch {
			case oid == AnyArrayOID:
				p.Variadic = AnyElementOID
			case oid == AnyCompatibleArrayOID:
				p.Variadic = AnyCompatibleOID
			case oid == AnyOID:
				p.Variadic = AnyOID
			case at == nil || at.Elem == 0:
				return nil
			default:
				p.Variadic = at.Elem
			}
		}
		if i < len(r.ArgDefaults) && r.ArgDefaults[i] != "" {
			p.Defaults++
			p.DefaultSQL = append(p.DefaultSQL, r.ArgDefaults[i])
		}
		p.ArgTypes = append(p.ArgTypes, oid)
		p.ArgNames = append(p.ArgNames, name)
	}
	if p.Kind == 'p' || r.ReturnsTable && outColumns(r) != 1 {
		p.RetType = RecordOID
	} else if p.RetType = typ(r.ReturnType, []uint32{r.ReturnTypeOID}, 0, nil); p.RetType == 0 {
		return nil
	}
	return p
}

func outColumns(r *catalog.Routine) int {
	return len(r.ArgTypes) - r.NumInputArgs()
}

var pseudoTypes = map[string]uint32{
	"record": 2249, "cstring": 2275, "any": AnyOID, `"any"`: AnyOID, "anyarray": AnyArrayOID, "void": 2278, "trigger": 2279,
	"anyelement": AnyElementOID, "anynonarray": AnyNonArrayOID, "anyenum": AnyEnumOID, "anyrange": AnyRangeOID,
	"anymultirange": AnyMultirangeOID, "anycompatible": AnyCompatibleOID, "anycompatiblearray": AnyCompatibleArrayOID,
	"anycompatiblenonarray": AnyCompatibleNonArrayOID, "anycompatiblerange": AnyCompatibleRangeOID,
	"anycompatiblemultirange": AnyCompatibleMultirangeOID, "internal": InternalOID, "event_trigger": 3838,
	"language_handler": 2280, "fdw_handler": 3115, "index_am_handler": 325, "table_am_handler": 269, "tsm_handler": 3310,
}

// Oper returns the operator's row, or nil.
func (c *Catalog) Oper(oid uint32) *OperInfo {
	if o := c.opers[oid]; o != nil {
		return o
	}
	if c.mem == nil || oid < FirstGenbkiObjectID {
		return nil
	}
	if u := c.mem.LookupUserOperatorByOID(oid); u != nil {
		return c.userOper(u)
	}
	return nil
}

func (c *Catalog) userOper(u *catalog.UserOperator) *OperInfo {
	o := &OperInfo{OID: u.OID, Name: u.Name, Schema: c.schemaName(u.NamespaceOID), Kind: 'b', Commutator: u.CommutatorOID, Negator: u.NegatorOID, Code: u.FuncOID, Restrict: u.RestrictOID}
	if u.LeftType == "" {
		o.Kind = 'l'
	}
	o.Left, o.Right = u.OperandOIDs()
	if o.Left == 0 && o.Kind == 'b' || o.Right == 0 {
		return nil
	}
	p := c.Proc(o.Code)
	if p == nil {
		return nil
	}
	o.Result = p.RetType
	return o
}

// Coll returns the collation's schema ("" = pg_catalog) and name.
func (c *Catalog) Coll(oid uint32) (schema, name string, ok bool) {
	if n, ok := c.colls[oid]; ok {
		return "", n, true
	}
	if c.mem == nil {
		return "", "", false
	}
	for _, u := range c.mem.ListUserCollations() {
		if u.OID == oid {
			return c.schemaName(u.NamespaceOID), u.Name, true
		}
	}
	return "", "", false
}

// CollByGoopgName is the OID of a bare collation name, 0 when unknown. The
// parser drops a COLLATE clause's schema, so a name that both a built-in and a
// user collation carry stays unresolved.
func (c *Catalog) CollByGoopgName(name string) uint32 {
	oid := c.collByName[name]
	if c.mem == nil {
		return oid
	}
	for _, u := range c.mem.ListUserCollationsForDBOid(c.db) {
		if u.Name == name {
			if oid != 0 {
				return 0
			}
			oid = u.OID
		}
	}
	return oid
}

// realSchema is schema, or for pg_temp the session's temporary schema.
func (c *Catalog) realSchema(schema string) string {
	if schema == "pg_temp" && c.mem != nil {
		return c.mem.RealSchemaName(schema)
	}
	return schema
}

// schemaPosition is the search path position of schema, -1 when it is not on
// the path. pg_catalog comes first unless the path names it.
func (c *Catalog) schemaPosition(schema string) int {
	if schema == "" || schema == "pg_catalog" {
		schema = "pg_catalog"
	}
	hasCatalog := false
	for i, s := range c.path {
		if s == schema {
			return i + 1
		}
		hasCatalog = hasCatalog || s == "pg_catalog"
	}
	if schema == "pg_catalog" && !hasCatalog {
		return 0
	}
	return -1
}

// GetBaseTypeAndTypmod is lsyscache.c's: the type below any domains.
func (c *Catalog) GetBaseTypeAndTypmod(oid uint32, typmod *int32) uint32 {
	for {
		t := c.Type(oid)
		if t == nil || t.TypType != 'd' {
			return oid
		}
		oid = t.BaseType
		*typmod = t.Typmod
	}
}

func (c *Catalog) GetBaseType(oid uint32) uint32 {
	typmod := int32(-1)
	return c.GetBaseTypeAndTypmod(oid, &typmod)
}

// GetElementType is get_element_type: 0 unless oid is a true array type.
func (c *Catalog) GetElementType(oid uint32) uint32 {
	if t := c.Type(oid); t != nil && t.Subscript == 'a' {
		return t.Elem
	}
	return 0
}

func (c *Catalog) GetBaseElementType(oid uint32) uint32 { return c.GetElementType(c.GetBaseType(oid)) }

func (c *Catalog) IsArray(oid uint32) bool { return c.GetElementType(oid) != 0 }

func (c *Catalog) TypType(oid uint32) byte {
	if t := c.Type(oid); t != nil {
		return t.TypType
	}
	return 0
}

func (c *Catalog) TypCollation(oid uint32) uint32 {
	if t := c.Type(oid); t != nil {
		return t.Collation
	}
	return 0
}

func (c *Catalog) Category(oid uint32) (cat byte, preferred bool) {
	if t := c.Type(oid); t != nil {
		return t.Category, t.Preferred
	}
	return 0, false
}

func (c *Catalog) isPreferred(category byte, oid uint32) bool {
	cat, pref := c.Category(oid)
	return pref && (category == cat || category == 0)
}

// RangeSubtype is the type of the bounds of a range or multirange type, or 0.
func (c *Catalog) RangeSubtype(oid uint32) uint32 {
	if r, ok := c.rangeByOID(oid); ok {
		return r.sub
	}
	r, _ := c.rangeByMultirange(oid)
	return r.sub
}

func (c *Catalog) rangeByOID(oid uint32) (rangeInfo, bool) {
	for _, r := range c.ranges {
		if r.oid == oid {
			return r, true
		}
	}
	if c.mem != nil && oid >= FirstGenbkiObjectID {
		if r, ok := c.mem.LookupRangeTypeByOID(oid); ok {
			return c.userRange(r)
		}
	}
	return rangeInfo{}, false
}

func (c *Catalog) rangeByMultirange(oid uint32) (rangeInfo, bool) {
	for _, r := range c.ranges {
		if r.multi == oid {
			return r, true
		}
	}
	if c.mem != nil && oid >= FirstGenbkiObjectID {
		if r, ok := c.mem.LookupRangeTypeByMultirangeOID(oid); ok {
			return c.userRange(r)
		}
	}
	return rangeInfo{}, false
}

func (c *Catalog) userRange(r *catalog.RangeType) (rangeInfo, bool) {
	sub := r.SubtypeOID
	return rangeInfo{oid: r.OID, sub: sub, multi: r.MultirangeOID, coll: r.CollationOID}, sub != 0
}

// defaultBtreeOps is lookup_type_cache's TYPECACHE_LT/EQ/GT_OPR: the default
// btree operator class of the type or of what it is binary-coercible to
// (GetDefaultOpClass).
func (c *Catalog) defaultBtreeOps(typeOID uint32) (btreeOps, bool) {
	in, ok := c.defaultBtreeInput(typeOID)
	return c.btree[in], ok
}

// defaultBtreeInput is the input type of the default btree operator class of a type.
func (c *Catalog) defaultBtreeInput(typeOID uint32) (uint32, bool) {
	typeOID = c.GetBaseType(typeOID)
	if _, ok := c.btree[typeOID]; ok {
		return typeOID, true
	}
	cat, _ := c.Category(typeOID)
	var found uint32
	n, preferred := 0, 0
	for in := range c.btree {
		if !c.IsBinaryCoercible(typeOID, in) {
			continue
		}
		if c.isPreferred(cat, in) {
			if preferred++; preferred == 1 {
				found, n = in, 1
			}
		} else if preferred == 0 {
			if n++; n == 1 {
				found = in
			}
		}
	}
	if preferred > 1 || preferred == 0 && n != 1 {
		return 0, false
	}
	return found, true
}

// SortOperators returns the type's default `<`, `=` and `>` operators, the
// ones ORDER BY ... ASC and DESC stand for.
func (c *Catalog) SortOperators(typeOID uint32) (lt, eq, gt uint32, ok bool) {
	b, ok := c.defaultBtreeOps(typeOID)
	return b.lt, b.eq, b.gt, ok
}

// userRoutines returns the routines of this name in schema, or in those of the
// search path for "". In a stored text a name that is nowhere on the path finds the
// routines of other schemas (FindsAnywhere).
func (c *Catalog) userRoutines(schema, name string) []*catalog.Routine {
	if c.cat == nil {
		return nil
	}
	rs := c.cat.Routines()
	if rs == nil {
		return nil
	}
	rs = rs.InDB(c.db)
	var out []*catalog.Routine
	add := func(schema string) {
		for _, r := range rs.LookupByName(parser.ObjectName{Schema: schema, Name: name}) {
			if (r.Name == name || catalog.IsStoredName(schema)) && (schema != "" || c.session == nil || !c.session.Hides(cmp.Or(r.Schema, "public"), name)) {
				out = append(out, r)
			}
		}
	}
	if schema != "" {
		add(schema)
		return out
	}
	if !slices.Contains(c.path, "pg_catalog") {
		add("pg_catalog")
	}
	for i, s := range c.path {
		if !slices.Contains(c.path[:i], s) {
			add(s)
		}
	}
	if out == nil && !IsBuiltinFunction(name) && (c.session == nil || c.session.FindsAnywhere()) {
		add("")
	}
	return out
}

// Routine returns the catalog entry of a function that a user made, or nil.
func (c *Catalog) Routine(oid uint32) *catalog.Routine {
	if rs := c.cat.Routines(); rs != nil {
		return rs.LookupByOID(oid)
	}
	return nil
}

// InternalInputFunctions returns the C names (prosrc) of the LANGUAGE internal
// functions that make a value of type t from a cstring.
func (c *Catalog) InternalInputFunctions(t uint32) (out []string) {
	rs := c.cat.Routines()
	if rs == nil {
		return nil
	}
	for _, r := range rs.ListInDB(c.db) {
		if r.Language == "internal" && len(r.ArgTypes) > 0 && r.ArgTypes[0].Name == "cstring" && c.TypeOID(r.ReturnType) == t {
			out = append(out, r.Body)
		}
	}
	return out
}

// commonOverload is one of the built-in functions of a name that take nargs arguments, if
// all return the same type.
func commonOverload(name string, nargs int) (found *ProcInfo) {
	for _, p := range builtins().procByName[name] {
		if p.Kind == 'p' || p.RetSet || p.Variadic != 0 || nargs > len(p.ArgTypes) || nargs < len(p.ArgTypes)-p.Defaults {
			continue
		}
		if found != nil && p.RetType != found.RetType {
			return nil
		}
		found = p
	}
	return found
}

// BuiltinResult is the type that all built-in functions of a name with nargs arguments
// return, or 0.
func BuiltinResult(name string, nargs int) uint32 {
	if p := commonOverload(name, nargs); p != nil && !IsPolymorphic(p.RetType) {
		return p.RetType
	}
	return 0
}

// BuiltinArrayResult is for the built-in functions of a name with nargs arguments, if
// all return the same array type: its element type, or poly if that is polymorphic.
// args tells which arguments then decide it.
func BuiltinArrayResult(name string, nargs int) (elem uint32, poly bool, args []bool) {
	found := commonOverload(name, nargs)
	if found == nil {
		return 0, false, nil
	}
	if found.RetType == AnyArrayOID || found.RetType == AnyCompatibleArrayOID {
		for _, t := range found.ArgTypes[:nargs] {
			args = append(args, IsPolymorphic(t))
		}
		return 0, true, args
	}
	if t := builtins().types[found.RetType]; t != nil && t.Name[0] == '_' {
		return t.Elem, false, nil
	}
	return 0, false, nil
}

// BuiltinNameResult is the type that all built-in functions of the name return, 0 if they
// differ or it is polymorphic.
func BuiltinNameResult(name string) (typ uint32) {
	for _, p := range builtins().procByName[strings.TrimPrefix(name, "pg_catalog.")] {
		if typ != 0 && p.RetType != typ || IsPolymorphic(p.RetType) {
			return 0
		}
		typ = p.RetType
	}
	return typ
}

// BuiltinTypeName is the typname behind goopg's name for a built-in type that
// can have values; "" for the others.
func BuiltinTypeName(name string) string {
	name = strings.TrimPrefix(name, "pg_catalog.")
	if a, ok := typeAliases[name]; ok {
		name = a
	}
	if t := builtins().typeByName[name]; t != nil && t.TypType != 'p' && t.Name[0] != '_' {
		return name
	}
	return ""
}

// RoutineByArity returns a function of a user that can be called with this
// number of arguments, whatever their types.
func (c *Catalog) RoutineByArity(f FuncName) *catalog.Routine {
	if rs := c.RoutinesByArity(f); len(rs) > 0 {
		return rs[0]
	}
	return nil
}

// RoutinesByArity returns all functions that RoutineByArity chooses from.
func (c *Catalog) RoutinesByArity(f FuncName) (out []*catalog.Routine) {
	for _, cd := range c.functions(f) {
		if r := c.Routine(cd.OID); r != nil {
			out = append(out, r)
		}
	}
	return out
}

// IsBuiltinFunction reports whether pg_catalog has a function of this name.
func IsBuiltinFunction(name string) bool { return len(builtins().procByName[name]) > 0 }

// IsBuiltinType reports whether pg_catalog has a type of this name.
func IsBuiltinType(name string) bool { return builtins().typeByName[name] != nil }

// HasUserRoutine reports whether a function or procedure that a user made may
// be meant by the name.
func (c *Catalog) HasUserRoutine(schema, name string) bool {
	return len(c.userRoutines(schema, name)) > 0
}

// StoredTypeOID is the type that a name of StoredTypeName means.
func (c *Catalog) StoredTypeOID(name string) uint32 {
	if t := c.TypeOID(catalog.Type{Name: strings.TrimSuffix(name, "[]"), IsArray: strings.HasSuffix(name, "[]")}); t != 0 {
		return t
	}
	return pseudoTypes[name]
}

// userAggregate converts a CREATE AGGREGATE entry; nil when a type is not
// certain.
func (c *Catalog) userAggregate(a *catalog.UserAggregate) *ProcInfo {
	if a.OID == 0 || a.Variadic && len(a.ArgTypes) == 0 {
		return nil
	}
	typ := c.StoredTypeOID
	p := &ProcInfo{OID: a.OID, Name: a.Name, Schema: c.schemaName(a.NamespaceOID), Kind: 'a', Volatile: 'i'}
	for _, n := range a.ArgTypes {
		t := typ(n)
		if t == 0 {
			return nil
		}
		p.ArgTypes = append(p.ArgTypes, t)
	}
	if a.Variadic {
		last := p.ArgTypes[len(p.ArgTypes)-1]
		switch at := c.Type(last); {
		case last == AnyArrayOID:
			p.Variadic = AnyElementOID
		case last == AnyCompatibleArrayOID:
			p.Variadic = AnyCompatibleOID
		case last == AnyOID:
			p.Variadic = AnyOID
		case at != nil && at.Elem != 0:
			p.Variadic = at.Elem
		default:
			return nil // the entry does not always say that it is an array
		}
	}
	if p.RetType = typ(a.ResultType); p.RetType == 0 {
		return nil
	}
	return p
}

// IsDomain reports whether oid is a domain, and its base type.
func (c *Catalog) IsDomain(oid uint32) (base uint32, ok bool) {
	return c.GetBaseType(oid), c.TypType(oid) == 'd'
}

// IsEnumOrRow says that t is an enum or a composite type made by CREATE TYPE or a table.
func (c *Catalog) IsEnumOrRow(t catalog.Type) bool {
	if t.IsArray || t.Name == "" {
		return false
	}
	k := c.TypType(c.TypeOID(t))
	return k == 'e' || k == 'c'
}

// ColumnTypmod is atttypmod for a goopg type's arguments.
func (c *Catalog) ColumnTypmod(oid uint32, args []int64) int32 {
	if len(args) == 0 {
		return -1
	}
	if e := c.GetElementType(oid); e != 0 {
		oid = e
	}
	return catalog.AttTypmodForOID(oid, args)
}

// Aggregate returns the pg_aggregate row of a built-in aggregate.
func (c *Catalog) Aggregate(oid uint32) (AggInfo, bool) {
	a, ok := c.aggs[oid]
	return a, ok
}

// BuiltinType is the type of pg_catalog with this typname, or nil.
func (c *Catalog) BuiltinType(name string) *TypeInfo { return c.typeByName[name] }

// CastsUncertain reports that a CREATE CAST names a type that cannot be
// identified, so that no decision about a coercion is certain.
func (c *Catalog) CastsUncertain() bool { return c.castsUnknown }

// EnumLabel reports whether label is one of the values of the enum type oid.
func (c *Catalog) EnumLabel(oid uint32, label string) bool {
	if e, ok := c.mem.LookupEnumByOID(oid); ok {
		for _, v := range e.Values {
			if v.Label == label {
				return true
			}
		}
	}
	return false
}

func relSchema(t *catalog.Table) string {
	if t.Schema == "" {
		return "public"
	}
	return t.Schema
}

// BtreeOpclass is findRangeSubOpclass (typecmds.c): the btree operator class for a
// range over a type, the default one if name is empty.
func (c *Catalog) BtreeOpclass(name string, typeOID uint32) (uint32, error) {
	const btree = 403
	var user []*catalog.UserOperatorClass
	if c.mem != nil {
		user = c.mem.ListUserOperatorClasses()
	}
	if name == "" {
		base := c.GetBaseType(typeOID)
		for _, u := range user {
			if u.Method == btree && u.IsDefault && u.InTypeOID == base {
				return u.OID, nil
			}
		}
		if in, ok := c.defaultBtreeInput(base); ok {
			if oid := catalog.DefaultOpclassOID(btree, in); oid != 0 {
				return oid, nil
			}
		}
		return 0, &Error{Code: "42704", Message: `data type ` + c.FormatTypeBE(typeOID) + ` has no default operator class for access method "btree"`,
			Hint: "You must specify an operator class for the range type or define a default operator class for the subtype."}
	}
	oid, in := catalog.BuiltinOpclass(name, btree)
	for _, u := range user {
		if oid == 0 && u.Method == btree && u.Name == name {
			oid, in = u.OID, u.InTypeOID
		}
	}
	switch {
	case oid == 0:
		return 0, &Error{Code: "42704", Message: `operator class "` + name + `" does not exist for access method "btree"`}
	case !c.IsBinaryCoercible(typeOID, in):
		return 0, &Error{Code: "42804", Message: `operator class "` + name + `" does not accept data type ` + c.FormatTypeBE(typeOID)}
	}
	return oid, nil
}

// TypeFunction is the typoutput ("out") or typsend ("send") of a built-in type that has
// functions of its own, or 0.
func TypeFunction(oid uint32, kind string) uint32 {
	b := builtins()
	t := b.types[oid]
	if t == nil {
		return 0
	}
	for _, name := range []string{t.Name + kind, t.Name + "_" + kind} {
		for _, p := range b.procByName[name] {
			if len(p.ArgTypes) == 1 && p.ArgTypes[0] == oid {
				return p.OID
			}
		}
	}
	return 0
}
