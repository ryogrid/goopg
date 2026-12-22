package catalog

import "sync/atomic"

// expressionIndexTupleKeys is the cluster capability "btree indexes with an
// expression key column are kept in the tuple key format", as PostgreSQL
// stores every index (index_form_tuple over the computed key values, NULL
// results included). goopg used to keep expression indexes in its blob
// format, which stores no NULL-keyed entries, so the planner could not use
// them for full ordered scans. An index built before the capability existed
// is blob-format on disk and nothing durable records which format each index
// has, so the unit is the cluster, as for null_keyed_index_entries: initdb of
// a binary that writes expression keys in the tuple format records the
// capability in goopg_features (formerly global/pg_goopg_features), and open sets this flag from it.
// Older clusters keep their expression indexes in the blob format.
// M0148-0001c3a8.
var expressionIndexTupleKeys atomic.Bool

// ExpressionIndexTupleKeysFeature is the capability's name in the marker file.
const ExpressionIndexTupleKeysFeature = "expression_index_tuple_keys"

// SetExpressionIndexTupleKeys records whether the open cluster has the
// capability. Set once at open; tests set it explicitly.
func SetExpressionIndexTupleKeys(on bool) { expressionIndexTupleKeys.Store(on) }

// ExpressionIndexTupleKeys reports whether expression indexes in the open
// cluster are kept in the tuple key format.
func ExpressionIndexTupleKeys() bool { return expressionIndexTupleKeys.Load() }
