package catalog

import (
	"strings"
	"sync"
)

// BuiltinSRFColumns is what pg_proc says about the result of a built-in table
// function. The planner and the analyzer share it, so that the two cannot drift
// apart. Without Names there is one column, named after the alias of the item.
type BuiltinSRFColumns struct {
	Names  []string
	Types  []string
	Rows   string // prorows
	Cost   string // procost, "" for 1
	Single bool   // one row and not a set

	NotStrict bool
	Volatile  string // "" for immutable
	Parallel  string // "" for safe
}

// LookupBuiltinSRFColumns returns name's result columns, if it is a function that
// returns a set or has OUT parameters.
func LookupBuiltinSRFColumns(name string) (BuiltinSRFColumns, bool) {
	c, ok := builtinSRFColumns[strings.ToLower(name)]
	return c, ok
}

// ColumnType is the type of column i.
func (s BuiltinSRFColumns) ColumnType(i int) Type {
	name, array := strings.CutSuffix(s.Types[i], "[]")
	return Type{Name: name, IsArray: array}
}

// Columns builds the range's columns for alias with the given column
// aliases (a shorter alias list renames a prefix, as in PG).
func (s BuiltinSRFColumns) Columns(alias string, colAliases []string) []Column {
	names := s.Names
	if names == nil {
		names = []string{alias}
	}
	cols := make([]Column, len(names))
	for i, n := range names {
		if i < len(colAliases) && colAliases[i] != "" {
			n = colAliases[i]
		}
		cols[i] = Column{Name: n, Type: s.ColumnType(i), Ordinal: i}
	}
	return cols
}

func init() {
	// unnest(tsvector), under its prosrc: the name is that of the function of arrays too.
	builtinSRFColumns["tsvector_unnest"] = BuiltinSRFColumns{Names: []string{"lexeme", "positions", "weights"}, Types: []string{"text", "int2[]", "text[]"}, Rows: "10"}
}

var builtinSRFRoutines sync.Map // name -> *Routine

// BuiltinSRFRoutine is the pg_proc row of a built-in table function, or nil. It has
// no arguments: the call has been checked against the catalog.
func BuiltinSRFRoutine(name string) *Routine {
	name = strings.ToLower(name)
	if r, ok := builtinSRFRoutines.Load(name); ok {
		return r.(*Routine)
	}
	s, ok := builtinSRFColumns[name]
	if !ok {
		return nil
	}
	r := &Routine{Schema: "pg_catalog", Name: name, Language: "internal", ReturnType: Type{Name: "record"}, ReturnsSet: !s.Single,
		Rows: s.Rows, Cost: s.Cost, Volatile: s.Volatile, Parallel: s.Parallel}
	if r.Cost == "" {
		r.Cost = "1"
	}
	if r.Volatile == "" {
		r.Volatile = "i"
	}
	if r.Parallel == "" {
		r.Parallel = "s"
	}
	for i, n := range s.Names {
		r.ArgNames = append(r.ArgNames, n)
		r.ArgModes = append(r.ArgModes, "o")
		r.ArgTypes = append(r.ArgTypes, s.ColumnType(i))
	}
	if name == "tsvector_unnest" {
		r.Name, r.Body = "unnest", name
	}
	if len(s.Types) == 1 {
		r.ReturnType = s.ColumnType(0)
	}
	builtinSRFRoutines.Store(name, r)
	return r
}
