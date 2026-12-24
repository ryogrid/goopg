package executor

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// partitionKeyDatums is FormPartitionKeyDatum: the key of a row that is in the
// column order of parent.
func partitionKeyDatums(ctx *Context, parent *catalog.Table, key *partition.Key, row Row) ([]Datum, error) {
	ds := make([]Datum, len(key.Cols))
	for i := range key.Cols {
		c := &key.Cols[i]
		if c.AttNum >= 0 {
			ds[i] = NullDatum
			if c.AttNum < len(row) {
				ds[i] = row[c.AttNum]
			}
			continue
		}
		d, err := partitionKeyExprValue(ctx, parent, c.Expr, row)
		if err != nil {
			return nil, err
		}
		ds[i] = d
	}
	return ds, nil
}

func partitionKeyValues(ctx *Context, key *partition.Key, ds []Datum) ([]partition.Value, error) {
	vals := make([]partition.Value, len(ds))
	for i, d := range ds {
		v, err := partitionValue(ctx, key, i, d)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	return vals, nil
}

func partitionView(ctx *Context) catalog.PartitionView {
	return catalog.PartitionView{Epoch: ctx.Snap.PartitionDetachEpoch, Session: sessionTempOwner(ctx)}
}

// findLeafPartition is ExecFindPartition: the leaf that takes a row in the
// column order of parent.
func findLeafPartition(ctx *Context, parent *catalog.Table, row Row) (*catalog.Table, error) {
	if parent.PartitionParentOID != 0 {
		if err := checkPartitionConstraint(ctx, parent, parent.Columns, row, nil); err != nil {
			return nil, err
		}
	}
	for {
		d, err := describePartitions(ctx, parent)
		if err != nil {
			return nil, err
		}
		if len(d.Broken) > 0 {
			warnBrokenPartitions(ctx, d)
		}
		ds, err := partitionKeyDatums(ctx, parent, d.Key, row)
		if err != nil {
			return nil, err
		}
		vals, err := partitionKeyValues(ctx, d.Key, ds)
		if err != nil {
			return nil, err
		}
		i, err := d.Route(ctx, vals)
		if err != nil {
			return nil, partitionError(err)
		}
		view := partitionView(ctx)
		if i >= 0 && !view.Sees(d.Parts[i]) {
			// Who does not see that a partition was attached uses the default one.
			if i != d.Bounds.DefaultIndex && d.Parts[i].AttachingSession != "" {
				i = d.Bounds.DefaultIndex
			} else {
				i = -1
			}
		}
		if i < 0 || !view.Sees(d.Parts[i]) {
			return nil, (&ExecError{Code: "23514", noPartition: true, Message: fmt.Sprintf("no partition of relation \"%s\" found for row", parent.Name),
				Detail: partitionKeyDetail(ctx, parent, d.Key, ds)}).aboutTable(parent)
		}
		child := d.Parts[i]
		if child.PartitionMethod == "" {
			return child, nil
		}
		row = remapRowForPartition(parent.Columns, child.Columns, row)
		parent = child
	}
}

// isNoPartition reports whether err says that no partition takes the row.
func isNoPartition(err error) bool {
	e, ok := err.(*ExecError)
	return ok && e.noPartition
}

// partitionKeyDetail is the DETAIL made of ExecBuildSlotPartitionKeyDescription,
// empty when the user may not see the key.
func partitionKeyDetail(ctx *Context, parent *catalog.Table, key *partition.Key, ds []Datum) string {
	if parent.RowSecurity && ctx.NonSuperuserRole != "" {
		return ""
	}
	if !dmlPrivilegePermitted(ctx, parent, "SELECT") {
		for i := range key.Cols {
			if key.Cols[i].AttNum < 0 {
				return ""
			}
			ok, err := evalHasColumnPrivilege([]Datum{NewIntDatum(int64(parent.OID)),
				NewIntDatum(int64(parent.Columns[key.Cols[i].AttNum].Ordinal + 1)), NewStringDatum("SELECT")}, ctx, 0)
			if err != nil || ok.IsNull() || !ok.BoolValue() {
				return ""
			}
		}
	}
	names := make([]string, len(ds))
	vals := make([]string, len(ds))
	for i, c := range key.Cols {
		names[i] = pgQuoteIdent(c.Name)
		if c.Expr != nil {
			names[i] = c.Name
			if s, ok := stripTopLevelSelfWrapParen(c.Expr, c.Name); ok {
				names[i] = s
			}
			names[i] = displayNames(ctx, names[i])
			if _, isFunc := c.Expr.(*parser.FuncCall); !isFunc {
				names[i] = "(" + names[i] + ")"
			}
		}
	}
	for i, d := range ds {
		vals[i] = "null"
		if d.IsNull() {
			continue
		}
		const maxLen = 64
		s := detailValueText(ctx, key.Cols[i].Type, d)
		if len(s) > maxLen {
			n := maxLen
			for !utf8.RuneStart(s[n]) {
				n--
			}
			s = s[:n] + "..."
		}
		vals[i] = s
	}
	return "Partition key of the failing row contains (" + strings.Join(names, ", ") + ") = (" + strings.Join(vals, ", ") + ")."
}

// checkPartitionConstraint is ExecPartitionCheck: row, in the column order cols,
// must belong into the partition tbl and into each of its ancestors that is a
// partition. For a row that was routed from root, the table the statement named,
// only the default partitions below root count: another session can have attached
// a partition for the row since (ExecFindPartition checks them for that reason).
func checkPartitionConstraint(ctx *Context, tbl *catalog.Table, cols []catalog.Column, row Row, root *catalog.Table) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	routed := root != nil && root.OID != tbl.OID
	for cur := tbl; cur.PartitionParentOID != 0; {
		if routed && cur.OID == root.OID {
			return nil // findLeafPartition has checked it
		}
		parent, ok := im.LookupTableByOID(cur.PartitionParentOID, ctxSeqDBOid(ctx))
		if !ok {
			return nil
		}
		if b := partition.OwnBound(cur); routed && (b == nil || !b.IsDefault) {
			cur = parent
			continue
		}
		d, err := describePartitions(ctx, parent)
		if err != nil {
			return err
		}
		i := d.Index(cur.OID)
		if i < 0 {
			return nil // detached meanwhile
		}
		ds, err := partitionKeyDatums(ctx, parent, d.Key, remapRowForPartition(cols, parent.Columns, row))
		if err != nil {
			return err
		}
		vals, err := partitionKeyValues(ctx, d.Key, ds)
		if err != nil {
			return err
		}
		in, err := d.Accepts(ctx, i, vals)
		if err != nil {
			return partitionError(err)
		}
		if !in {
			at := tbl
			if routed {
				at = cur
			}
			return (&ExecError{Code: "23514", Message: fmt.Sprintf("new row for relation \"%s\" violates partition constraint", at.Name),
				Detail: formatRowForDetail(ctx, cols, row)}).aboutTable(at)
		}
		cur = parent
	}
	return nil
}

