package executor

import "testing"

// TestFormatTypeOIDInternalPseudoType pins formatTypeOID(2281, ...) →
// "internal", the pseudo-type used by fmgr-internal-only functions (trigger
// bodies, index AM handlers, and — the case this closes — the sole arg/
// rettype PG's check_transform_function requires of a CREATE TRANSFORM WITH
// FUNCTION clause). Before this, OID 2281 fell through to the default "???"
// fallback (goopg's own mirror of PG's format_type.c unresolved-OID string),
// so pg_dump's getFormattedTypeName — which calls
// `format_type('2281'::oid, NULL)` server-side for any OID not already in its
// client-side TypeInfo cache — rendered `WITH FUNCTION pg_catalog.int4recv(???)`
// instead of `...(internal)`. DU-002 slice 404 connsetup fixture
// (TestPort_PgDumpConnectionSetup) exercises this same path end-to-end.
func TestFormatTypeOIDInternalPseudoType(t *testing.T) {
	if got := formatTypeOID(2281, -1); got != "internal" {
		t.Errorf("formatTypeOID(2281, -1) = %q, want %q", got, "internal")
	}
}

// TestFormatTypeOIDTimePrecision pins format_type for the time and
// timestamp types and their arrays: the fractional-seconds precision is
// rendered as timestamptypmodout / timetypmodout do, between the base name
// and the zone words. Expected values are PG 18.3's. M0149-0001h1a41.
func TestFormatTypeOIDTimePrecision(t *testing.T) {
	for _, tc := range []struct {
		oid, typmod int64
		want        string
	}{
		{1114, 2, "timestamp(2) without time zone"},
		{1114, -1, "timestamp without time zone"},
		{1184, 0, "timestamp(0) with time zone"},
		{1083, 3, "time(3) without time zone"},
		{1266, 6, "time(6) with time zone"},
		{1115, 2, "timestamp(2) without time zone[]"},
		{1185, -1, "timestamp with time zone[]"},
		{1183, 1, "time(1) without time zone[]"},
		{1270, 4, "time(4) with time zone[]"},
	} {
		if got := formatTypeOID(tc.oid, tc.typmod); got != tc.want {
			t.Errorf("formatTypeOID(%d, %d) = %q, want %q", tc.oid, tc.typmod, got, tc.want)
		}
	}
}
