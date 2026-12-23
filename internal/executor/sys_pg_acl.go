package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// The rows of pg_default_acl, a catalog of each database, and of the shared
// pg_parameter_acl. P14-38.

const (
	pgDefaultACLRelOID             = 826
	pgDefaultACLRoleNspObjIndexOID = 827
	pgDefaultACLOidIndexOID        = 828
	pgParameterACLRelOID           = 6243
	pgParameterACLParnameIndexOID  = 6246
	pgParameterACLOidIndexOID      = 6247
)

// PGDefaultACLColumnsPG18 is pg_default_acl.h.
func PGDefaultACLColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "defaclrole", Type: catalog.Type{Name: "oid"}},
		{Name: "defaclnamespace", Type: catalog.Type{Name: "oid"}},
		{Name: "defaclobjtype", Type: catalog.Type{Name: "char"}},
		{Name: "defaclacl", Type: catalog.Type{Name: "aclitem[]"}},
	}
}

// PGParameterACLColumnsPG18 is pg_parameter_acl.h.
func PGParameterACLColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "parname", Type: catalog.Type{Name: "text"}},
		{Name: "paracl", Type: catalog.Type{Name: "aclitem[]"}},
	}
}

// storeDefaultACL makes d the row of its key, or deletes the row when drop is
// set.
func storeDefaultACL(ctx *Context, im *catalog.InMemory, d catalog.DefaultACL, drop bool) error {
	if drop {
		im.DropDefaultACL(d)
	} else {
		d = im.SetDefaultACL(d)
	}
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgDefaultACLRelOID, Fork: storage.MainFork}
	stampByOID(ctx, rel, d.OID)
	if !drop {
		row := Row{NewIntDatum(int64(d.OID)), NewIntDatum(int64(d.RoleOID)), NewIntDatum(int64(d.SchemaOID)),
			NewStringDatum(string(d.ObjType)), aclDatum(im, im.ACLItemsText(d.Items))}
		if _, err := writeHeapRowCanonical(ctx, rel, PGDefaultACLColumnsPG18(), row); err != nil {
			return fmt.Errorf("pg_default_acl: %w", err)
		}
	}
	return nil
}

// storeParameterACL is storeDefaultACL for pg_parameter_acl.
func storeParameterACL(ctx *Context, im *catalog.InMemory, p catalog.ParameterACL, drop bool) error {
	if drop {
		im.DropParameterACL(p.Name)
	} else {
		p = im.SetParameterACL(p)
	}
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	rel := catalog.SharedCatalogRelFileNode(pgParameterACLRelOID)
	stampByOID(ctx, rel, p.OID)
	if drop {
		return nil
	}
	row := Row{NewIntDatum(int64(p.OID)), NewStringDatum(p.Name), aclDatum(im, im.ACLItemsText(p.Items))}
	tid, err := writeHeapRowCanonical(ctx, rel, PGParameterACLColumnsPG18(), row)
	if err != nil {
		return fmt.Errorf("pg_parameter_acl: %w", err)
	}
	return insertCanonicalSysBtreeLeafInDB(ctx, rel.DBOid, pgParameterACLParnameIndexOID, buildIndexTupleTextKey(tid, p.Name), cmpKeyText)
}

// buildIndexTupleTextKey is index_form_tuple for one text key of text_ops.
func buildIndexTupleTextKey(tid storage.ItemPointer, key string) []byte {
	val := append([]byte{byte(len(key)+1)<<1 | 1}, key...)
	if len(val) > 127 { // VARATT_SHORT_MAX
		val = binary.LittleEndian.AppendUint32(nil, uint32(len(key)+4)<<2)
		val = append(val, key...)
	}
	size := alignUp(sysIndexTupleHoff+len(val), 8)
	out := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(out[0:2], uint16(tid.Block>>16))
	le.PutUint16(out[2:4], uint16(tid.Block&0xFFFF))
	le.PutUint16(out[4:6], tid.Offset)
	le.PutUint16(out[6:8], uint16(size)&sysIndexSizeMask|indexVarMask)
	copy(out[sysIndexTupleHoff:], val)
	return out
}

// cmpKeyText is bttextcmp in the C collation.
func cmpKeyText(a, b []byte) int { return bytes.Compare(indexKeyText(a), indexKeyText(b)) }

func indexKeyText(p []byte) []byte {
	if len(p) == 0 {
		return nil
	}
	if p[0]&1 == 1 {
		return p[1:min(len(p), max(1, int(p[0]>>1)))]
	}
	if len(p) < 4 {
		return nil
	}
	return p[4:min(len(p), max(4, int(binary.LittleEndian.Uint32(p)>>2)))]
}
