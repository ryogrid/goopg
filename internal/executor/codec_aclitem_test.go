package executor

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// roleOIDFixture is a tiny role registry used by the aclitem codec tests. It
// stands in for the per-role OID registry the heap re-sync path will supply.
var roleOIDFixture = map[string]uint32{
	"postgres": 10,
	"alice":    16385,
	"bob":      16386,
	"grantee":  16390,
}

func fixtureResolveOID(name string) uint32 { return roleOIDFixture[name] }

func fixtureResolveName(oid uint32) string {
	for n, o := range roleOIDFixture {
		if o == oid {
			return n
		}
	}
	return ""
}

// TestAclItemHeapDecodeCase verifies the heap-read codec path: an _aclitem
// ArrayType varlena (as stored in pg_type.typacl) decoded through
// decodePhysicalPGValueMctx is returned as KindBytes carrying the full blob
// (incl. its 4-byte varlena header), NOT the shared default branch's
// meaningless string. The seqscan hook then renders that KindBytes to canonical
// aclitemout text via decodeAclItemArrayText — the sibling of the on-disk write.
// M0119-0004-ACLHEAP.
func TestAclItemHeapDecodeCase(t *testing.T) {
	blob, err := encodeAclItemArrayText("{postgres=U/postgres,=U/postgres,grantee=U/postgres}", fixtureResolveOID)
	if err != nil {
		t.Fatalf("encodeAclItemArrayText: %v", err)
	}
	typ := catalog.Type{Name: "aclitem[]"}
	d, n, err := decodePhysicalPGValueMctx(typ, blob, nil)
	if err != nil {
		t.Fatalf("decodePhysicalPGValueMctx(aclitem[]): %v", err)
	}
	if d.Kind != KindBytes {
		t.Fatalf("decoded typacl Kind = %v, want KindBytes", d.Kind)
	}
	if n != len(blob) {
		t.Errorf("consumed %d bytes, want %d (full varlena)", n, len(blob))
	}
	if !bytes.Equal(d.BytesValue(), blob) {
		t.Errorf("decoded bytes differ from the stored blob")
	}
	// The seqscan hook re-renders the KindBytes blob to aclitemout text.
	txt, err := decodeAclItemArrayText(d.BytesValue(), fixtureResolveName)
	if err != nil {
		t.Fatalf("decodeAclItemArrayText: %v", err)
	}
	if want := "{postgres=U/postgres,=U/postgres,grantee=U/postgres}"; txt != want {
		t.Errorf("round-tripped typacl text = %q, want %q", txt, want)
	}
}

func TestDecodeACLItemArrayPreservesGrantOption(t *testing.T) {
	blob, err := encodeAclItemArrayText("{=Tc*/postgres,grantee=U*/postgres}", fixtureResolveOID)
	if err != nil {
		t.Fatalf("encodeAclItemArrayText: %v", err)
	}
	items, err := DecodeACLItemArray(blob, fixtureResolveName)
	if err != nil {
		t.Fatalf("DecodeACLItemArray: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("decoded item count = %d, want 2", len(items))
	}
	if got, want := items[0], (ACLItemText{Grantee: "", Grantor: "postgres", Privileges: "Tc*"}); got != want {
		t.Errorf("PUBLIC item = %+v, want %+v", got, want)
	}
	if got, want := items[1], (ACLItemText{Grantee: "grantee", Grantor: "postgres", Privileges: "U*"}); got != want {
		t.Errorf("grantee item = %+v, want %+v", got, want)
	}
}

func TestAclModeFromPrivLetters(t *testing.T) {
	cases := []struct {
		privs string
		want  uint64
	}{
		{"U", 1 << 8},                            // USAGE
		{"r", 1 << 1},                            // SELECT
		{"X", 1 << 7},                            // EXECUTE
		{"a", 1 << 0},                            // INSERT
		{"m", 1 << 14},                           // MAINTAIN
		{"rwU", (1 << 1) | (1 << 2) | (1 << 8)},  // SELECT/UPDATE/USAGE
		{"U*", (1 << 8) | (uint64(1<<8) << 32)},  // USAGE with grant option
		{"r*w", (1 << 1) | (uint64(1<<1) << 32) | (1 << 2)}, // SELECT*+UPDATE
	}
	for _, tc := range cases {
		got, err := aclModeFromPrivLetters(tc.privs)
		if err != nil {
			t.Fatalf("aclModeFromPrivLetters(%q): %v", tc.privs, err)
		}
		if got != tc.want {
			t.Errorf("aclModeFromPrivLetters(%q) = %#x, want %#x", tc.privs, got, tc.want)
		}
		// Round-trip the mode back to letters.
		if back := aclModeToPrivLetters(got); back != tc.privs {
			t.Errorf("aclModeToPrivLetters(%#x) = %q, want %q", got, back, tc.privs)
		}
	}
}

func TestAclModeFromPrivLettersBadChar(t *testing.T) {
	if _, err := aclModeFromPrivLetters("Z"); err == nil {
		t.Fatalf("expected error for unknown privilege char 'Z'")
	}
}

// TestEncodeAclItemArrayTextGolden pins the exact on-disk bytes for the
// canonical type-grant ACL "{=U/postgres}" (a grant of USAGE to PUBLIC by the
// bootstrap superuser). The layout must match PostgreSQL's _aclitem ArrayType
// (elemtype 1033, one 16-byte AclItem) so a PG18 standby / pg_dump reads it.
func TestEncodeAclItemArrayTextGolden(t *testing.T) {
	blob, err := encodeAclItemArrayText("{=U/postgres}", fixtureResolveOID)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := make([]byte, 0, 40)
	hdr := make([]byte, 24)
	binary.LittleEndian.PutUint32(hdr[0:4], 40<<2)  // varlena header: total 40 bytes
	binary.LittleEndian.PutUint32(hdr[4:8], 1)      // ndim
	binary.LittleEndian.PutUint32(hdr[8:12], 0)     // dataoffset (no nulls)
	binary.LittleEndian.PutUint32(hdr[12:16], 1033) // elemtype = aclitem
	binary.LittleEndian.PutUint32(hdr[16:20], 1)    // dims[0]
	binary.LittleEndian.PutUint32(hdr[20:24], 1)    // lbound[0]
	want = append(want, hdr...)
	elem := make([]byte, 16)
	binary.LittleEndian.PutUint32(elem[0:4], 0)     // ai_grantee = PUBLIC
	binary.LittleEndian.PutUint32(elem[4:8], 10)    // ai_grantor = postgres
	binary.LittleEndian.PutUint64(elem[8:16], 1<<8) // ai_privs = USAGE
	want = append(want, elem...)

	if !bytes.Equal(blob, want) {
		t.Errorf("encodeAclItemArrayText(\"{=U/postgres}\") bytes mismatch\n got=%x\nwant=%x", blob, want)
	}
}

// TestAclItemArrayRoundTrip exercises encode→decode for the canonical aclitemout
// forms goopg's TypeACLText / relacl renderer produces, including PUBLIC (empty
// grantee), multiple grantees, the owner-pulled-to-head form, grant options, and
// multi-privilege relacl-style entries.
func TestAclItemArrayRoundTrip(t *testing.T) {
	cases := []string{
		"{=U/postgres}",                                 // PUBLIC USAGE (type default PUBLIC half)
		"{postgres=U/postgres}",                         // owner-only USAGE
		"{postgres=U/postgres,=U/postgres,alice=U/postgres}", // owner + PUBLIC + grantee (type default after GRANT)
		"{alice=U*/postgres}",                           // grant option
		"{postgres=arwdDxt/postgres,bob=r/postgres}",    // relacl-style multi-priv + single
		"{bob=rwU/alice}",                               // non-owner grantor
	}
	for _, in := range cases {
		blob, err := encodeAclItemArrayText(in, fixtureResolveOID)
		if err != nil {
			t.Fatalf("encode(%q): %v", in, err)
		}
		got, err := decodeAclItemArrayText(blob, fixtureResolveName)
		if err != nil {
			t.Fatalf("decode(%q): %v", in, err)
		}
		if got != in {
			t.Errorf("round-trip mismatch:\n in=%q\nout=%q", in, got)
		}
	}
}

// TestAclItemArrayEmpty confirms an empty ACL ("{}" — an owner-side REVOKE that
// emptied the grants) encodes to PG's empty ACL, allocacl(0) (elemtype 1033,
// ndim 1, dims[0] 0), and decodes back to "{}".
func TestAclItemArrayEmpty(t *testing.T) {
	for _, in := range []string{"{}", ""} {
		blob, err := encodeAclItemArrayText(in, fixtureResolveOID)
		if err != nil {
			t.Fatalf("encode(%q): %v", in, err)
		}
		// PG's empty ACL is allocacl(0): ONE dimension of length 0 (24-byte
		// header), elemtype 1033. The generic ndim-0 empty array is rejected
		// by check_acl ("ACL arrays must be one-dimensional"). M0149-0001g
		// slice 12.
		if len(blob) != 24 {
			t.Errorf("encode(%q): empty ACL blob len = %d, want 24", in, len(blob))
		}
		if et := binary.LittleEndian.Uint32(blob[12:16]); et != 1033 {
			t.Errorf("encode(%q): elemtype = %d, want 1033", in, et)
		}
		if nd := binary.LittleEndian.Uint32(blob[4:8]); nd != 1 {
			t.Errorf("encode(%q): ndim = %d, want 1", in, nd)
		}
		if n := binary.LittleEndian.Uint32(blob[16:20]); n != 0 {
			t.Errorf("encode(%q): dims[0] = %d, want 0", in, n)
		}
		got, err := decodeAclItemArrayText(blob, fixtureResolveName)
		if err != nil {
			t.Fatalf("decode(%q): %v", in, err)
		}
		if got != "{}" {
			t.Errorf("decode empty = %q, want \"{}\"", got)
		}
	}
}

// TestAclItemArrayQuotedRole verifies a role name that requires aclitemout
// quoting (uppercase / special chars) round-trips through aclPutid/aclUnputid
// and the top-level comma splitter (a quoted name containing a comma must not be
// torn apart).
func TestAclItemArrayQuotedRole(t *testing.T) {
	roleOIDFixture[`Weird,Role`] = 16400
	defer delete(roleOIDFixture, `Weird,Role`)

	// As aclitem written before array_out's quotes were added: still read.
	in := `{"Weird,Role"=U/postgres,alice=U/postgres}`
	blob, err := encodeAclItemArrayText(in, fixtureResolveOID)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// Two items must have been parsed despite the comma inside the quoted name.
	if n := binary.LittleEndian.Uint32(blob[16:20]); n != 2 {
		t.Fatalf("dims[0] = %d, want 2 (quoted comma split incorrectly)", n)
	}
	got, err := decodeAclItemArrayText(blob, fixtureResolveName)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := `{"\"Weird,Role\"=U/postgres",alice=U/postgres}`; got != want {
		t.Errorf("quoted-role text:\nwant=%q\n got=%q", want, got)
	}
}

// TestEncodeAclItemDropsUnknownGrantee: a grantee with no role must not be
// written as OID 0, which is PUBLIC. M0146-0161.
func TestEncodeAclItemDropsUnknownGrantee(t *testing.T) {
	resolve := func(name string) uint32 {
		if name == "postgres" {
			return 10
		}
		return 0
	}
	for in, want := range map[string]string{
		"{postgres=r/postgres,ghost=arw/postgres,=r/postgres}": "{postgres=r/postgres,=r/postgres}",
		"{ghost=arw/postgres}":                                 "{}",
	} {
		blob, err := encodeAclItemArrayText(in, resolve)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeAclItemArrayText(blob, func(uint32) string { return "postgres" })
		if err != nil || got != want {
			t.Errorf("%s: %s err=%v, want %s", in, got, err, want)
		}
	}
}

// TestACLColumnIsNull: the zero-dimensional array older clusters hold in every
// ACL column is no ACL; the array left by a REVOKE ALL from the owner is one.
// M0146-0161.
func TestACLColumnIsNull(t *testing.T) {
	legacy := make([]byte, 16)
	binary.LittleEndian.PutUint32(legacy[0:4], 16<<2)
	binary.LittleEndian.PutUint32(legacy[12:16], aclItemElemTypeOID)
	for name, c := range map[string]struct {
		d    Datum
		want bool
	}{
		"NULL":           {NullDatum, true},
		"legacy empty":   {NewBytesDatum(legacy), true},
		"emptied by use": {NewBytesDatum(emptyACLBytes()), false},
	} {
		if got := ACLColumnIsNull(c.d); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
