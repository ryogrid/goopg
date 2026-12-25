package optimizer

import (
	"reflect"
	"strconv"
	"testing"
	"unsafe"
)

// TestPlainPlan: the passes that planOnce leaves out for a plan on one table
// change nothing in it, and plans they are for are not taken for such ones.
func TestPlainPlan(t *testing.T) {
	cat := compositeIndexCatalog(t)
	plan := func(sql string) Node {
		n, err := PlanWithSettings(parseOne(t, sql), cat, DefaultPlannerSettings())
		if err != nil {
			t.Fatal(sql, err)
		}
		return n
	}
	for _, sql := range []string{
		"SELECT * FROM partsupp",
		"SELECT ps_suppkey + 1 FROM partsupp WHERE ps_partkey = 42 ORDER BY 1 LIMIT 3",
		"SELECT ps_partkey, count(*) FROM partsupp GROUP BY 1 HAVING count(*) > 1",
		"SELECT * FROM partsupp WHERE ps_partkey = 42 FOR UPDATE",
		"UPDATE partsupp SET ps_suppkey = ps_suppkey + 1 WHERE ps_partkey = 42 AND ps_suppkey > 3 RETURNING *",
		"UPDATE lineitem SET l_orderkey = 1",
		"DELETE FROM lineitem WHERE l_orderkey = 3 AND l_partkey < 9",
	} {
		node, same := plan(sql), plan(sql)
		if d := firstDifference(reflect.ValueOf(node), reflect.ValueOf(same), "plan", map[unsafe.Pointer]bool{}); d != "" {
			t.Fatalf("%s: two plans of it differ at %s", sql, d)
		}
		if !isPlainPlan(node) {
			t.Errorf("%s: not plain", sql)
		}
		pushQualsThroughSingleRefCTEs(node)
		pushAppendRelRestrictions(node)
		node = rewriteExistsToAny(node)
		var params paramAlloc
		node = lowerSubPlanParams(node, &params)
		attachPartitionPruning(node, cat)
		node = pushWindowRunConditions(node)
		node, wrapped := wrapInlinedCTEScans(node)
		flattenAppendRels(node)
		wrapAppendRelMembers(node)
		renumberRTIDsFlatRtableOrder(node, nil, nil)
		chargeInitPlans(node)
		node = stripTrivialSubqueryScans(node, nil, wrapped)
		stripSublinkBodies(node, nil, wrapped)
		node = gateAppendMembers(node)
		if d := firstDifference(reflect.ValueOf(node), reflect.ValueOf(same), "plan", map[unsafe.Pointer]bool{}); d != "" {
			t.Errorf("%s: a pass that was left out changes %s", sql, d)
		}
	}
	for _, sql := range []string{
		"SELECT * FROM partsupp, lineitem WHERE ps_partkey = l_partkey",
		"SELECT (SELECT max(l_orderkey) FROM lineitem) FROM partsupp",
		"SELECT * FROM partsupp WHERE ps_suppkey = (SELECT 1)",
		"SELECT * FROM partsupp UNION ALL SELECT l_partkey, l_suppkey FROM lineitem",
		"SELECT rank() OVER (ORDER BY ps_partkey) FROM partsupp",
		"DELETE FROM partsupp USING lineitem WHERE ps_partkey = l_partkey",
		"UPDATE partsupp SET ps_suppkey = (SELECT max(l_orderkey) FROM lineitem)",
	} {
		if isPlainPlan(plan(sql)) {
			t.Errorf("%s: plain", sql)
		}
	}
}

// firstDifference says where a and b differ, or "".
func firstDifference(a, b reflect.Value, path string, seen map[unsafe.Pointer]bool) string {
	if a.IsValid() != b.IsValid() || a.IsValid() && a.Type() != b.Type() {
		return path
	}
	if !a.IsValid() {
		return ""
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.UnsafePointer() == b.UnsafePointer() || seen[a.UnsafePointer()] {
			return ""
		}
		seen[a.UnsafePointer()] = true
		return firstDifference(a.Elem(), b.Elem(), path, seen)
	case reflect.Interface:
		return firstDifference(a.Elem(), b.Elem(), path, seen)
	case reflect.Struct:
		for i := range a.NumField() {
			if d := firstDifference(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name, seen); d != "" {
				return d
			}
		}
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return path
		}
		for i := range a.Len() {
			if d := firstDifference(a.Index(i), b.Index(i), path+"["+strconv.Itoa(i)+"]", seen); d != "" {
				return d
			}
		}
	case reflect.Func:
		if a.IsNil() != b.IsNil() {
			return path
		}
	case reflect.Map:
		if a.Len() != b.Len() {
			return path
		}
	default:
		if !a.Equal(b) {
			return path
		}
	}
	return ""
}
