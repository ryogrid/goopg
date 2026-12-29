package executor

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// UnreadableStrategy stands for the method of a partitioned table whose key is
// not known, so that nothing takes it for a plain table and stores rows in it.
const UnreadableStrategy = "UNREADABLE"

// SetUnreadablePartitionKey marks tbl as partitioned by an unknown key.
func SetUnreadablePartitionKey(tbl *catalog.Table) {
	tbl.PartitionMethod = UnreadableStrategy
	tbl.PartitionKey = []string{""}
	tbl.PartitionKeyExprs, tbl.PartitionKeyOpClasses, tbl.PartitionKeyCollations = nil, nil, nil
}

// StoredPartitionKey is what a row of pg_partitioned_table says about a key.
type StoredPartitionKey struct {
	Strategy         string
	Attnums          []int16
	Class, Collation []uint32
	Exprs            string // "" for NULL
}

// LoadPartitionKey sets tbl's partition key from its pg_partitioned_table row.
// Older versions stored the text of the key in partexprs and nothing in
// partclass and partcollation. The columns come from partattrs, since such a
// text has the names they had when the table was made.
func LoadPartitionKey(im *catalog.InMemory, tbl *catalog.Table, k StoredPartitionKey) {
	SetUnreadablePartitionKey(tbl)
	method := map[string]string{"l": "LIST", "r": "RANGE", "h": "HASH"}[k.Strategy]
	n := len(k.Attnums)
	if method == "" || n == 0 {
		return
	}
	names := make([]string, n)
	nExprs := 0
	for i, a := range k.Attnums {
		if a == 0 {
			nExprs++
			continue
		}
		for _, c := range tbl.Columns {
			if !c.Dropped && c.Ordinal == int(a)-1 {
				names[i] = c.Name
			}
		}
		if names[i] == "" {
			return
		}
	}
	if k.Exprs != "" && !strings.HasPrefix(k.Exprs, "(") {
		stmts, err := parser.Parse("CREATE TABLE goopg_partkey (goopg_k int) PARTITION BY " + k.Exprs)
		if err != nil {
			return
		}
		ct, ok := stmts[0].(*parser.CreateTableStmt)
		if !ok || ct.PartitionBy == nil || len(ct.PartitionBy.KeyCols) != n {
			return
		}
		by := ct.PartitionBy
		for i, a := range k.Attnums {
			if a == 0 && (i >= len(by.KeyExprs) || by.KeyExprs[i] == nil) {
				// A renamed column, see repairRenamedColumns.
				names[i] = by.KeyCols[i]
			}
		}
		tbl.PartitionMethod, tbl.PartitionKey = method, names
		tbl.PartitionKeyOpClasses, tbl.PartitionKeyExprs, tbl.PartitionKeyCollations = by.OpClasses, by.KeyExprs, by.Collations
		return
	}
	list, err := []parser.Expr(nil), error(nil)
	if k.Exprs != "" {
		list, err = nodes.DecodeKeyExprs(k.Exprs, attributeNames(tbl))
	}
	if err != nil || len(list) != nExprs || len(k.Class) != n || len(k.Collation) != n {
		return
	}
	tbl.PartitionMethod, tbl.PartitionKey = method, names
	if nExprs > 0 {
		tbl.PartitionKeyExprs = make([]parser.Expr, n)
		for i, a := range k.Attnums {
			if a == 0 {
				tbl.PartitionKeyExprs[i], list = list[0], list[1:]
			}
		}
	}
	key, err := partition.ResolveKey(im, tbl, false)
	if err != nil {
		SetUnreadablePartitionKey(tbl)
		return
	}
	am := uint32(403)
	if method == "HASH" {
		am = 405
	}
	classes, collations := make([]string, n), make([]string, n)
	for i := range key.Cols {
		t, err := partitionKeyTypeOf(im, tbl, key, i)
		if err != nil {
			SetUnreadablePartitionKey(tbl)
			return
		}
		classes[i] = partitionOpclassName(im, k.Class[i], am, t, key.Cols[i].Type.IsArray)
		if k.Collation[i] != t.collation {
			collations[i] = im.ResolveIndexColumnCollationName(k.Collation[i])
		}
	}
	tbl.PartitionKeyOpClasses, tbl.PartitionKeyCollations = classes, collations
}

// LoadPartitionBounds reads the stored bound of every partition once the
// catalogs, with the types of the keys, are loaded. A text of an older version
// that names no time zone is read in that of the server. What cannot be used is
// logged, one line for each table.
func LoadPartitionBounds(im *catalog.InMemory, timeZone string) {
	ctx := NewContext()
	ctx.Catalog = im
	ctx.GetSetting = func(name string) (string, bool) { return timeZone, name == "timezone" }
	var tables []*catalog.Table
	seen := map[uint32]bool{}
	dbs := []uint32{catalog.DefaultDBOid}
	for _, name := range im.ListDatabases() {
		dbs = append(dbs, catalog.NamespaceDBOid(im.DatabaseOid(name)))
	}
	for _, db := range dbs {
		if db != 0 && !seen[db] {
			seen[db] = true
			tables = append(tables, im.AllTables(db)...)
		}
	}
	for _, t := range tables {
		repairRenamedColumns(im, t)
	}
	var old []string // the tables in the old form
	for _, parent := range tables {
		// The copies in tables are older than the repairs.
		parent, ok := im.LookupTableByOID(parent.OID, catalog.NamespaceDBOid(parent.DBOid))
		if !ok {
			continue
		}
		if parent.PartitionMethod == "" {
			continue
		}
		// Another database may have a type of the same name.
		im := im.InDatabase(catalog.NamespaceDBOid(parent.DBOid))
		ctx.Catalog, ctx.CurrentDatabaseOid = im, parent.DBOid
		key, err := partition.ResolveKey(im, parent, false)
		if err != nil {
			slog.Warn(fmt.Sprintf("%v: rows cannot be added to it", err))
			continue
		}
		for _, t := range im.PartitionChildren(parent.OID, catalog.NamespaceDBOid(parent.DBOid)) {
			own := partition.OwnBound(t)
			if own == nil {
				continue
			}
			b, err := partition.ReadBound(ctx, im, parent, key, own)
			if err != nil {
				continue // Describe says why
			}
			pb := catalogPartitionBound(key, b, t.Name)
			if partition.NewForm(own) {
				pb.Stored = own.Stored
			}
			t.PartitionBounds = []catalog.PartitionBound{pb}
		}
		d, err := partition.Describe(ctx, im, parent)
		if err != nil {
			slog.Warn(fmt.Sprintf("partitioned table \"%s\": %v", parent.Name, err))
			continue
		}
		if len(d.Broken) > 0 {
			slog.Warn(brokenPartitionsMessage(d))
		}
		if d.OldForm {
			old = append(old, fmt.Sprintf("\"%s\"", parent.Name))
		}
	}
	if len(old) > 0 {
		slog.Warn("the partitions of " + strings.Join(old, ", ") + " were made by an older version and are not pruned; \"goopg check-partitions --convert\" changes that")
	}
}

// repairRenamedColumns undoes in memory what RENAME COLUMN of older versions did
// to a table with children: it changed the name in the named table only, so that
// a scan of the parent read NULL for the column in every child, and a partition
// key kept the old name. The catalogs get the names with the next change of the
// child, or from "goopg check-partitions --convert".
func repairRenamedColumns(im *catalog.InMemory, table *catalog.Table) {
	db := catalog.NamespaceDBOid(table.DBOid)
	if table.PartitionParentOID != 0 || len(table.InheritsParentOIDs) > 0 {
		return // done from the top
	}
	ctx := NewContext()
	ctx.Catalog, ctx.CurrentDatabaseOid = im, db
	o := &ddlOp{ctx: ctx}
	tree, _ := o.inheritanceTree(table)
	for _, listed := range tree {
		parent, ok := im.LookupTableByOID(listed.OID, db)
		if !ok {
			continue
		}
		parts := im.PartitionChildren(parent.OID, db)
		for i, child := range append(parts[:len(parts):len(parts)], im.InheritanceChildren(parent.OID, db)...) {
			for {
				p, c := renamedColumn(parent, child, i < len(parts))
				if p < 0 {
					break
				}
				name := parent.Columns[p].Name
				if c < 0 {
					slog.Warn(fmt.Sprintf("table \"%s\" has no column \"%s\" of its parent \"%s\"", child.Name, name, parent.Name))
					break
				}
				old := child.Columns[c].Name
				if err := o.renameOneColumn(child, c, name); err != nil {
					slog.Warn(err.Error())
					break
				}
				renamedChildren[child.OID] = true
				if i < len(parts) {
					renamePartitionKeyColumn(parent, old, name)
				}
				slog.Warn(fmt.Sprintf("column \"%s\" of table \"%s\" is taken for column \"%s\" of its parent \"%s\", which was renamed without it", old, child.Name, name, parent.Name))
			}
		}
	}
}

// renamedColumn finds a column of parent that child does not have, -1 when
// there is none, and the one of child that must be it, -1 when that is not
// certain. All columns of a partition are its parent's.
func renamedColumn(parent, child *catalog.Table, isPartition bool) (int, int) {
	unmatched := func(t, other *catalog.Table) (at []int) {
		for i, c := range t.Columns {
			if !c.Dropped && columnNumber(other, c.Name) < 0 {
				at = append(at, i)
			}
		}
		return at
	}
	inParent, inChild := unmatched(parent, child), unmatched(child, parent)
	for _, p := range inParent {
		for _, c := range inChild {
			a, b := parent.Columns[p], child.Columns[c]
			if a.Type.Name == b.Type.Name && a.Type.IsArray == b.Type.IsArray &&
				(a.Ordinal == b.Ordinal || isPartition && len(inParent) == 1 && len(inChild) == 1) {
				return p, c
			}
		}
	}
	if len(inParent) == 0 {
		return -1, -1
	}
	return inParent[0], -1
}

func brokenPartitionsMessage(d *partition.Desc) string {
	msg := fmt.Sprintf("partitioned table \"%s\" has unusable partition bounds", d.Parent.Name)
	for i, p := range d.Broken {
		sep := "; "
		if i == 0 {
			sep = ": "
		}
		msg += sep + p.String()
	}
	return msg
}

// warnBrokenPartitions tells a session once about a table it inserts into.
func warnBrokenPartitions(ctx *Context, d *partition.Desc) {
	if _, told := d.Warned.LoadOrStore(sessionTempOwner(ctx), true); !told {
		ctx.AddWarningFields("01000", brokenPartitionsMessage(d), "",
			"Rows for which the bounds do not name one partition are refused. Run \"goopg check-partitions\" with the server stopped.", "")
	}
}
