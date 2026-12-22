package extension

import "github.com/goopg/goopg/internal/utils/misc"

// postgresFdwModule is postgres_fdw.so. internal/contrib/postgresfdw registers
// the implementations of its symbols.
var postgresFdwModule = &Module{
	Name:    "postgres_fdw",
	Version: misc.PGVersion,
	Symbols: []string{
		"postgres_fdw_handler",
		"postgres_fdw_validator",
		"postgres_fdw_get_connections",
		"postgres_fdw_get_connections_1_2",
		"postgres_fdw_disconnect",
		"postgres_fdw_disconnect_all",
	},
	GUCs: func() []*misc.Variable {
		// _PG_init, option.c.
		return []*misc.Variable{misc.NewVariable(misc.Variable{
			Name: "postgres_fdw.application_name", Type: misc.TypeString,
			ShortDesc: "Sets the application name to be used on the remote server.",
			Context:   misc.ContextUserset,
			Scope:     misc.ScopeSession | misc.ScopeTransaction,
		})}
	},
	GUCPrefix: "postgres_fdw",
}
