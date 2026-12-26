package optimizer

// OverGroupKeys is e with references to the columns 0, 1, ... in the place of the
// parts that are the group keys. It is false when e reads other columns too.
//
// With grouping sets, the direct arguments of an ordered-set aggregate see NULL for
// the keys that the set does not have (prepare_projection_slot in nodeAgg.c).
func OverGroupKeys(e Expr, groupKeys []Expr) (Expr, bool) {
	ids := make([]string, len(groupKeys))
	for i, k := range groupKeys {
		ids[i], _ = exprIdentityKey(withoutRelabel(k), scopeVeto)
	}
	var replace func(Expr) (Expr, bool)
	replace = func(e Expr) (Expr, bool) {
		if id, ok := exprIdentityKey(withoutRelabel(e), scopeVeto); ok {
			for i, k := range ids {
				if k == id {
					return &ColumnRef{pos: e.Pos(), Index: i, Type: exprType(groupKeys[i])}, true
				}
			}
		}
		if _, isCol := e.(*ColumnRef); isCol {
			return nil, false
		}
		out, ok := shallowCloneExpr(e)
		if !ok {
			return nil, false
		}
		var buf [4]exprSlot
		slots, ok := exprChildSlots(buf[:0], out)
		if !ok {
			return nil, false
		}
		for _, s := range slots {
			if s.kind != slotSameScope {
				return nil, false
			}
			if *s.expr == nil {
				continue
			}
			if *s.expr, ok = replace(*s.expr); !ok {
				return nil, false
			}
		}
		return out, true
	}
	return replace(e)
}
