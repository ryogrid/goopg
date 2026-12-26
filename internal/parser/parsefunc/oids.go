package parsefunc

// Type OIDs the code names (pg_type_d.h).
const (
	BoolOID                    = 16
	ByteaOID                   = 17
	CharOID                    = 18
	NameOID                    = 19
	Int8OID                    = 20
	Int2OID                    = 21
	Int2VectorOID              = 22
	Int4OID                    = 23
	TextOID                    = 25
	OIDOID                     = 26
	TidOID                     = 27
	OIDVectorOID               = 30
	JSONOID                    = 114
	Float4OID                  = 700
	Float8OID                  = 701
	UnknownOID                 = 705
	BpcharOID                  = 1042
	VarcharOID                 = 1043
	DateOID                    = 1082
	TimeOID                    = 1083
	TimestampOID               = 1114
	TimestamptzOID             = 1184
	IntervalOID                = 1186
	TimetzOID                  = 1266
	BitOID                     = 1560
	VarbitOID                  = 1562
	NumericOID                 = 1700
	RecordOID                  = 2249
	RecordArrayOID             = 2287
	AnyOID                     = 2276
	AnyArrayOID                = 2277
	AnyElementOID              = 2283
	AnyNonArrayOID             = 2776
	AnyEnumOID                 = 3500
	JSONBOID                   = 3802
	AnyRangeOID                = 3831
	AnyMultirangeOID           = 4537
	AnyCompatibleMultirangeOID = 4538
	InternalOID                = 2281
	AnyCompatibleOID           = 5077
	AnyCompatibleArrayOID      = 5078
	AnyCompatibleNonArrayOID   = 5079
	AnyCompatibleRangeOID      = 5080
	TextArrayOID               = 1009
)

// Collation OIDs (pg_collation_d.h).
const (
	DefaultCollationOID = 100
	CCollationOID       = 950
)
