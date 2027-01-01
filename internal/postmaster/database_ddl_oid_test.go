package postmaster

import (
	"strings"
	"testing"
)

// TestCreateDatabaseOIDOption: the OID option is read as a createdb_opt_list
// name/value pair, so an option VALUE spelled like "oid" (OWNER oid,
// OWNER oid_user) is not taken for the option. M0150-0087.
func TestCreateDatabaseOIDOption(t *testing.T) {
	for _, c := range []struct {
		sql     string
		want    uint32
		wantErr string
	}{
		{"CREATE DATABASE y", 0, ""},
		{"CREATE DATABASE y OID = 50000", 50000, ""},
		{"CREATE DATABASE y OID=50000;", 50000, ""},
		{"create database y with oid 50001 template template0", 50001, ""},
		{"CREATE DATABASE y TEMPLATE template0 CONNECTION LIMIT = 3 OID 50002", 50002, ""},
		{"CREATE DATABASE y OWNER oid_user", 0, ""},
		{"CREATE DATABASE y OWNER oid TEMPLATE template0", 0, ""},
		{"CREATE DATABASE oid OWNER x", 0, ""},
		{"CREATE DATABASE y OID 'abc'", 0, "oid requires a numeric value"},
		{"CREATE DATABASE y OID = 4294967296", 0, `value "4294967296" is out of range for type oid`},
		{"CREATE DATABASE y OID = 100", 0, "OIDs less than 16384 are reserved for system objects"},
	} {
		got, err := createDatabaseOID(c.sql, nil)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: err %v, want %q", c.sql, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %d, %v; want %d", c.sql, got, err, c.want)
		}
	}
	allow := func(name string) (string, bool) { return "on", name == "allow_system_table_mods" }
	if got, err := createDatabaseOID("CREATE DATABASE y OID = 100", allow); err != nil || got != 100 {
		t.Errorf("allow_system_table_mods=on: got %d, %v", got, err)
	}
}
