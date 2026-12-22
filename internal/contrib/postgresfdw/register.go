package postgresfdw

import "github.com/goopg/goopg/internal/executor"

// The functions that the scripts of the extension declare. The handler is
// registered by the executor.
func init() {
	for symbol, f := range map[string]executor.CFunction{
		"postgres_fdw_validator":           {Scalar: Validator},
		"postgres_fdw_get_connections":     {SRF: GetConnections},
		"postgres_fdw_get_connections_1_2": {SRF: GetConnections12},
		"postgres_fdw_disconnect":          {Scalar: Disconnect},
		"postgres_fdw_disconnect_all":      {Scalar: DisconnectAll},
	} {
		executor.RegisterCFunction("postgres_fdw", symbol, f)
	}
}
