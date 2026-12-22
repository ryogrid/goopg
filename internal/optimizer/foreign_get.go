package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// The Get functions of foreign.c, for foreign-data wrappers. What they return
// stays as it is when the object is changed or dropped later: registry entries
// are immutable, and the options of a table are copied out of it.

// ForeignOption is a DefElem of untransformRelOptions.
type ForeignOption struct {
	Name, Value string
}

// ForeignOptions is untransformRelOptions: it splits "name=value" elements.
func ForeignOptions(opts []string) []ForeignOption {
	out := make([]ForeignOption, len(opts))
	for i, o := range opts {
		out[i].Name, out[i].Value, _ = strings.Cut(o, "=")
	}
	return out
}

func foreignLookupFailed(format string, args ...any) error {
	return &PlanError{Code: "XX000", Message: "cache lookup failed for " + fmt.Sprintf(format, args...)}
}

// GetForeignDataWrapper looks up a wrapper by OID.
func GetForeignDataWrapper(im *catalog.InMemory, oid uint32) (*catalog.ForeignDataWrapper, error) {
	if f := im.LookupForeignDataWrapperByOID(oid); f != nil {
		return f, nil
	}
	return nil, foreignLookupFailed("foreign-data wrapper %d", oid)
}

// GetForeignServerByID is GetForeignServer.
func GetForeignServerByID(im *catalog.InMemory, oid uint32) (*catalog.ForeignServer, error) {
	if s := im.LookupForeignServerByOID(oid); s != nil {
		return s, nil
	}
	return nil, foreignLookupFailed("foreign server %d", oid)
}

// UserMapping is what GetUserMapping found for a user.
type UserMapping struct {
	OID     uint32 // of the mapping, which is PUBLIC's if the user has none
	UserOID uint32 // the user asked for
	Server  *catalog.ForeignServer
	Options []ForeignOption
}

// GetUserMapping returns the user's mapping on a server, or that of PUBLIC.
func GetUserMapping(im *catalog.InMemory, userOID, serverOID uint32) (*UserMapping, error) {
	srv, err := GetForeignServerByID(im, serverOID)
	if err != nil {
		return nil, err
	}
	um, ok := im.LookupUserMapping(userOID, srv.Name, srv.DBOid)
	if !ok {
		um, ok = im.LookupUserMapping(0, srv.Name, srv.DBOid)
	}
	if !ok {
		user := "public"
		if userOID != 0 {
			user = im.RoleNameForOID(userOID)
		}
		return nil, &PlanError{Code: "42704", Message: fmt.Sprintf("user mapping not found for user \"%s\", server \"%s\"", user, srv.Name)}
	}
	return &UserMapping{OID: um.OID, UserOID: userOID, Server: srv, Options: ForeignOptions(um.Options)}, nil
}

// ForeignTable is a pg_foreign_table row.
type ForeignTable struct {
	RelOID  uint32
	Server  *catalog.ForeignServer
	Options []ForeignOption
}

// GetForeignTable looks up the server and the options of a foreign table.
func GetForeignTable(im *catalog.InMemory, tbl *catalog.Table) (*ForeignTable, error) {
	if tbl.ForeignServerName == "" {
		return nil, foreignLookupFailed("foreign table %d", tbl.OID)
	}
	srv, ok := im.LookupForeignServer(tbl.ForeignServerName, catalog.NamespaceDBOid(tbl.DBOid))
	if !ok {
		return nil, foreignLookupFailed("foreign server \"%s\"", tbl.ForeignServerName)
	}
	return &ForeignTable{RelOID: tbl.OID, Server: srv, Options: ForeignOptions(tbl.ForeignOptions)}, nil
}

// GetForeignColumnOptions returns attfdwoptions of the column with this
// attribute number.
func GetForeignColumnOptions(tbl *catalog.Table, attnum int) ([]ForeignOption, error) {
	for i := range tbl.Columns {
		if tbl.Columns[i].Ordinal == attnum-1 {
			return ForeignOptions(tbl.Columns[i].FDWOptions), nil
		}
	}
	return nil, foreignLookupFailed("attribute %d of relation %d", attnum, tbl.OID)
}
