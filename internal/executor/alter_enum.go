package executor

import (
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// alteredEnum is the enum type of an ALTER TYPE ... VALUE (AlterEnum, typecmds.c).
func (o *ddlOp) alteredEnum(cat *catalog.InMemory, s *parser.AlterTypeStmt) (*catalog.EnumType, error) {
	if s.Schema == "" || isTempSchemaName(s.Schema) {
		if et, ok := cat.LookupEnum(s.Name, o.ctx.CurrentDatabaseOid); ok && (et.TempOwner != "" || s.Schema == "") {
			return et, nil
		}
	}
	c := functionCatalog(o.ctx)
	name := parser.ColumnType{Schema: s.Schema, Name: s.Name}
	if err := lookupTypeName(c, name, 0); err != nil {
		return nil, err
	}
	oid, err := c.NamedType(splitTypeName(name))
	if err != nil {
		return nil, err
	}
	et, ok := cat.LookupEnumByOID(oid)
	if !ok {
		return nil, &ExecError{Code: "42809", Message: c.FormatTypeBE(oid) + " is not an enum"}
	}
	return et, nil
}

// enumLabelError gives an error of the catalog its SQLSTATE.
func enumLabelError(err error) error {
	var (
		tooLong  *catalog.EnumLabelTooLong
		notFound *catalog.EnumLabelNotFound
		exists   *catalog.EnumLabelAlreadyExists
		twice    *catalog.EnumLabelTwice
	)
	e := &ExecError{Code: "42710", Message: err.Error()}
	switch {
	case errors.As(err, &tooLong):
		e.Code, e.Detail = "42602", "Labels must be 63 bytes or less."
	case errors.As(err, &notFound):
		e.Code = "22023"
	case errors.As(err, &exists):
	case errors.As(err, &twice):
		e.Code = "23505"
		e.Detail = fmt.Sprintf("Key (enumtypid, enumlabel)=(%d, %s) already exists.", twice.TypeOID, twice.Label)
		e.Schema, e.Table, e.Constraint = "pg_catalog", "pg_enum", "pg_enum_typid_label_index"
	}
	return e
}

func (o *ddlOp) addEnumLabel(cat *catalog.InMemory, s *parser.AlterTypeStmt) error {
	old, err := o.alteredEnum(cat, s)
	if err != nil {
		return err
	}
	skipped, err := cat.AddEnumValueResult(old.Name, s.AddValue, s.IfNotExists, s.Before, s.After, o.ctx.CurrentDatabaseOid)
	if err != nil {
		return enumLabelError(err)
	}
	if skipped {
		o.ctx.AddNoticeFields("42710", fmt.Sprintf("enum label \"%s\" already exists, skipping", s.AddValue), "", "")
		return nil
	}
	return o.storeEnumLabels(cat, old)
}

func (o *ddlOp) renameEnumLabel(cat *catalog.InMemory, s *parser.AlterTypeStmt) error {
	old, err := o.alteredEnum(cat, s)
	if err != nil {
		return err
	}
	follow := o.storedLabels(cat, old, s.RenameOldValue, s.RenameNewValue)
	if err := cat.RenameEnumValue(old.Name, s.RenameOldValue, s.RenameNewValue, o.ctx.CurrentDatabaseOid); err != nil {
		return enumLabelError(err)
	}
	// The descriptors of partitioned tables have the labels in their bounds.
	forgetBounds := func() { cat.PartitionDescCache().Clear() }
	forgetBounds()
	recordCatalogUndo(o.ctx, func() { forgetEnums(o.ctx); forgetBounds() })
	if err := o.storeEnumLabels(cat, old); err != nil {
		return err
	}
	if et, ok := cat.LookupEnumByOID(old.OID); ok {
		inArray := func(text string) string {
			renamed, ok := mapArrayElems(text, func(label string) (string, bool) {
				if label == s.RenameOldValue {
					return s.RenameNewValue, true
				}
				return label, true
			})
			if !ok {
				return text
			}
			return renamed
		}
		cat.RenameLabelInStats(et, s.RenameOldValue, s.RenameNewValue, inArray, func(undo func()) { recordCatalogUndo(o.ctx, undo) })
	}
	for _, change := range follow {
		if err := change(); err != nil {
			return err
		}
	}
	return nil
}

// storeEnumLabels writes the rows of pg_enum that changed since old.
func (o *ddlOp) storeEnumLabels(cat *catalog.InMemory, old *catalog.EnumType) error {
	et, ok := cat.LookupEnumByOID(old.OID)
	if !ok {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for type %d", old.OID)}
	}
	before := make(map[uint32]catalog.EnumValue, len(old.Values))
	for _, v := range old.Values {
		before[v.OID] = v
	}
	inHeap := catalogHeapSyncAvailable(o.ctx) && et.TempOwner == ""
	for _, v := range et.Values {
		was, known := before[v.OID]
		if !known {
			o.ctx.noteEnumLabel(et.OID, v.OID)
		}
		if was == v || !inHeap {
			continue
		}
		if known {
			if err := o.ctx.MaterializeWriterXID(); err != nil {
				return err
			}
			deleteEnumLabelRowByOID(o.ctx, v.OID, o.ctx.Tx.XID)
		}
		if err := writeEnumLabelRow(o.ctx, et, v); err != nil {
			return err
		}
	}
	if inHeap {
		mirrorEnumCatalogFiles(o.ctx)
	}
	return nil
}
