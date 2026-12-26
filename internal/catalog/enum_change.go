package catalog

import (
	"fmt"
	"slices"
)

const maxEnumLabel = 63 // NAMEDATALEN - 1

// ChangeEnum applies change to a copy of the enum type that name means and
// registers that in its place. change may use the catalog; it runs again if the
// type changed meanwhile.
func (c *InMemory) ChangeEnum(name string, change func(et *EnumType) error, dbOid ...uint32) (*EnumType, error) {
	db := resolveDBOid(dbOid)
	for {
		c.mu.RLock()
		old := c.enumTypes[c.callerEnumKeyLocked(db, name)]
		c.mu.RUnlock()
		if old == nil {
			return nil, fmt.Errorf("type %q does not exist", name)
		}
		et := *old
		if err := change(&et); err != nil {
			return nil, err
		}
		c.mu.Lock()
		var changed *EnumType
		var err error
		same := c.enumTypes[c.callerEnumKeyLocked(db, name)] == old
		if same {
			changed, err = c.changeEnumLocked(db, name, func(at *EnumType) error { *at = et; return nil })
		}
		c.mu.Unlock()
		if same {
			return changed, err
		}
	}
}

func (c *InMemory) changeEnumLocked(db uint32, name string, change func(et *EnumType) error) (*EnumType, error) {
	k := c.callerEnumKeyLocked(db, name)
	old, ok := c.enumTypes[k]
	if !ok {
		return nil, fmt.Errorf("type %q does not exist", name)
	}
	et := *old
	if err := change(&et); err != nil {
		return nil, err
	}
	nk := k
	if et.Name != old.Name {
		if nk = enumKey(db, et.Name); et.TempOwner != "" {
			nk = tempEnumKey(db, et.TempOwner, et.Name)
		}
		if _, exists := c.enumTypes[nk]; exists {
			return nil, fmt.Errorf("type %q already exists", et.Name)
		}
		delete(c.enumTypes, k)
	}
	c.enumTypes[nk] = &et
	return &et, nil
}

// RenameEnum renames an enum type from oldName to newName.
func (c *InMemory) RenameEnum(oldName, newName string, dbOid ...uint32) error {
	_, err := c.ChangeEnum(oldName, func(et *EnumType) error {
		if et.Name == newName {
			return fmt.Errorf("type %q already exists", newName)
		}
		et.Name = newName
		return nil
	}, dbOid...)
	return err
}

// SetEnumOwner records the owner of an existing enum type. It returns false if
// there is no such enum.
func (c *InMemory) SetEnumOwner(name string, ownerOID uint32, dbOid ...uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.changeEnumLocked(resolveDBOid(dbOid), name, func(et *EnumType) error {
		c.changeACLOwnerLocked(ObjectACLKey(et.DBOid, et.OID), et.OwnerOrDefault(), ownerOID)
		et.Owner = ownerOID
		return nil
	})
	return err == nil
}

// RenameEnumValue renames a label. It returns EnumLabelNotFound or
// EnumLabelAlreadyExists.
func (c *InMemory) RenameEnumValue(typeName, oldLabel, newLabel string, dbOid ...uint32) error {
	if len(newLabel) > maxEnumLabel {
		return &EnumLabelTooLong{Label: newLabel}
	}
	_, err := c.ChangeEnum(typeName, func(et *EnumType) error {
		i := et.labelIndex(oldLabel)
		if i < 0 {
			return &EnumLabelNotFound{Label: oldLabel}
		}
		if et.labelIndex(newLabel) >= 0 {
			return &EnumLabelAlreadyExists{Label: newLabel}
		}
		et.Values = slices.Clone(et.Values)
		et.Values[i].Label = newLabel
		return nil
	}, dbOid...)
	return err
}

func (et *EnumType) labelIndex(label string) int {
	return slices.IndexFunc(et.Values, func(v EnumValue) bool { return v.Label == label })
}

// AddEnumValue is AddEnumValueResult without the first result.
func (c *InMemory) AddEnumValue(name, value string, ifNotExists bool, before, after string, dbOid ...uint32) error {
	_, err := c.AddEnumValueResult(name, value, ifNotExists, before, after, dbOid...)
	return err
}

// AddEnumValueResult is AddEnumLabel (pg_enum.c): it adds a label before or after
// another one, or at the end if both are empty. skipped says that ifNotExists is
// set and the label exists.
func (c *InMemory) AddEnumValueResult(name, value string, ifNotExists bool, before, after string, dbOid ...uint32) (skipped bool, err error) {
	if len(value) > maxEnumLabel {
		return false, &EnumLabelTooLong{Label: value}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if et, ok := c.enumTypes[c.callerEnumKeyLocked(resolveDBOid(dbOid), name)]; ok && ifNotExists && et.labelIndex(value) >= 0 {
		return true, nil
	}
	_, err = c.changeEnumLocked(resolveDBOid(dbOid), name, func(et *EnumType) error {
		if et.labelIndex(value) >= 0 {
			return &EnumLabelAlreadyExists{Label: value}
		}
		at := len(et.Values) // the place of the new label
		if neighbor := before + after; neighbor != "" {
			if at = et.labelIndex(neighbor); at < 0 {
				return &EnumLabelNotFound{Label: neighbor}
			}
			if after != "" {
				at++
			}
		}
		vals := slices.Clone(et.Values)
		order, ok := enumOrderAt(vals, at)
		if !ok { // RenumberEnumType
			for i := range vals {
				vals[i].SortOrder = float64(i + 1)
			}
			order, _ = enumOrderAt(vals, at)
		}
		et.Values = slices.Insert(vals, at, EnumValue{Label: value, SortOrder: order, OID: c.newEnumLabelOIDLocked(vals, order)})
		return nil
	})
	return false, err
}

// enumOrderAt is the sort order for a label at place at; ok is false if float4
// has no number between those of the neighbors.
func enumOrderAt(vals []EnumValue, at int) (order float64, ok bool) {
	switch {
	case len(vals) == 0:
		return 1, true
	case at == 0:
		return float64(float32(vals[0].SortOrder) - 1), true
	case at == len(vals):
		return float64(float32(vals[at-1].SortOrder) + 1), true
	}
	prev, next := float32(vals[at-1].SortOrder), float32(vals[at].SortOrder)
	mid := (prev + next) / 2
	return float64(mid), prev < mid && mid < next
}

// newEnumLabelsLocked makes the labels of a new type as EnumValuesCreate does:
// even OIDs in ascending order, which can be compared instead of the sort orders.
func (c *InMemory) newEnumLabelsLocked(typeOID uint32, labels []string) ([]EnumValue, error) {
	vals := make([]EnumValue, len(labels))
	for i, label := range labels {
		if len(label) > maxEnumLabel {
			return nil, &EnumLabelTooLong{Label: label}
		}
		if slices.Contains(labels[:i], label) {
			return nil, &EnumLabelTwice{TypeOID: typeOID, Label: label}
		}
		oid := c.allocOIDLocked()
		if oid%2 != 0 {
			oid = c.allocOIDLocked()
		}
		vals[i] = EnumValue{Label: label, SortOrder: float64(i + 1), OID: oid}
	}
	return vals, nil
}

// newEnumLabelOIDLocked is the OID for a label added with sort order order: even
// only if it is in the right order with all even ones of vals.
func (c *InMemory) newEnumLabelOIDLocked(vals []EnumValue, order float64) uint32 {
	for {
		oid := c.allocOIDLocked()
		sorted := !slices.ContainsFunc(vals, func(v EnumValue) bool {
			return v.OID%2 == 0 && (v.SortOrder < order) != (v.OID < oid)
		})
		if sorted == (oid%2 == 0) {
			return oid
		}
	}
}
