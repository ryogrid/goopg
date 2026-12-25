package executor

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// binaryTextTypes are the types whose receive function takes the text itself.
var binaryTextTypes = map[string]bool{
	"text": true, "varchar": true, "character varying": true, "bpchar": true, "character": true, "char": true,
	"name": true, "json": true, "xml": true, "unknown": true,
}

// binaryRecvTypes are the other types copyBinaryToDatum has a receive function
// for; it would take the bytes of any other type as text.
var binaryRecvTypes = map[string]bool{
	"point": true, "lseg": true, "box": true, "line": true, "circle": true, "tid": true, "money": true,
	"int2": true, "smallint": true, "int4": true, "integer": true, "int8": true, "bigint": true,
	"float4": true, "real": true, "float8": true, "double precision": true, "numeric": true, "decimal": true,
	"oid": true, "regproc": true, "regprocedure": true, "regclass": true, "regtype": true, "regrole": true,
	"regcollation": true, "regnamespace": true, "regoper": true, "regoperator": true, "regconfig": true, "regdictionary": true,
	"cid": true, "xid": true, "xid8": true, "uuid": true, "bool": true, "boolean": true,
	"timestamp": true, "timestamptz": true, "time": true, "timetz": true, "date": true, "interval": true,
	"jsonb": true, "bytea": true, "tsvector": true, "tsquery": true,
	"bit": true, "varbit": true, "inet": true, "cidr": true, "macaddr": true, "macaddr8": true, "pg_lsn": true, "jsonpath": true,
}

// ErrBinaryLeftover says that a receive function did not take all bytes.
var ErrBinaryLeftover = errors.New("incorrect binary data format")

// ReceiveBindParam is exec_bind_message's OidReceiveFunctionCall for a
// binary-format parameter of type t. An enum's receive function takes its label.
func ReceiveBindParam(cat catalog.Catalog, dbOid uint32, t catalog.Type, payload []byte) (Datum, error) {
	name := t.Name
	enum := false
	if !binaryRecvTypes[name] && !binaryTextTypes[name] && !t.IsArray {
		if im, ok := underlyingInMemory(cat); ok {
			e, found := im.LookupEnum(t.Name, catalog.NamespaceDBOid(dbOid))
			enum = found && e != nil
		}
	}
	if !binaryRecvTypes[name] && !binaryTextTypes[name] && !enum {
		return Datum{}, &ExecError{Code: "0A000", Message: fmt.Sprintf("binary format of a parameter of type %s is not supported", t.Name)}
	}
	if (name == "numeric" || name == "decimal") && !t.IsArray && len(payload) >= 8 && len(payload) > 8+2*int(binary.BigEndian.Uint16(payload)) {
		return Datum{}, ErrBinaryLeftover
	}
	return copyBinaryToDatum(t, payload)
}
