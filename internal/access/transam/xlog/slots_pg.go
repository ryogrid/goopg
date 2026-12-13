// PG-compatible binary encoding for replication slot state files.
//
// PostgreSQL stores each replication slot as a 200-byte binary file at
// pg_replslot/<name>/state (ReplicationSlotOnDisk, slot.c:SaveSlotToPath).
// goopg writes the same layout so a PG standby can read slots created by
// a goopg primary without modification.
//
// Layout of the 200-byte file (little-endian):
//
//	[0:4]   magic    uint32  (0x1051CA1)
//	[4:8]   checksum uint32  (CRC32C over bytes [8:200])
//	[8:12]  version  uint32  (5)
//	[12:16] length   uint32  (184 = sizeof ReplicationSlotPersistentData)
//	[16:200] slotdata (ReplicationSlotPersistentData)
//
// Older goopg builds wrote database OID 0 for logical slots and appended the
// database's name as a 64-byte NameData at offset 200. Such files are still
// read (Slots.ResolveLegacyDatabases) but no longer written. M0149-0125.
package xlog

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
)

// PG replication slot binary file constants.
// Reference: postgres/src/backend/replication/slot.c
const (
	slotMagic   uint32 = 0x1051CA1 // SLOT_MAGIC
	slotVersion uint32 = 5         // SLOT_VERSION

	// slotOnDiskSize = sizeof(ReplicationSlotOnDisk)
	slotOnDiskSize = 200
	// slotChecksumFrom = offsetof(version) = ReplicationSlotOnDiskNotChecksummedSize
	slotChecksumFrom = 8
	// slotV2Size = sizeof(ReplicationSlotPersistentData) = ReplicationSlotOnDiskV2Size
	slotV2Size uint32 = 184

	// Offsets in the 200-byte image (verified via C offsetof probe).
	slotOffMagic    = 0
	slotOffChecksum = 4
	slotOffVersion  = 8
	slotOffLength   = 12
	slotOffData     = 16 // start of ReplicationSlotPersistentData

	// Absolute offsets within ReplicationSlotPersistentData.
	slotOffName          = slotOffData + 0   // NameData[64]
	slotOffDatabase      = slotOffData + 64  // Oid uint32
	slotOffPersistency   = slotOffData + 68  // int32 (RS_PERSISTENT=0)
	slotOffXmin          = slotOffData + 72  // uint32 (TransactionId)
	slotOffCatalogXmin   = slotOffData + 76  // uint32 (TransactionId)
	slotOffRestartLSN    = slotOffData + 80  // uint64 (XLogRecPtr)
	slotOffInvalidated   = slotOffData + 88  // int32 (RS_INVAL_NONE=0, RS_INVAL_WAL_REMOVED=1)
	// [slotOffData+92 : slotOffData+96] — 4 bytes alignment padding
	slotOffConfirmedFlush = slotOffData + 96  // uint64 (XLogRecPtr)
	slotOffTwoPhaseAt     = slotOffData + 104 // uint64 (XLogRecPtr)
	slotOffTwoPhase       = slotOffData + 112 // uint8 (bool)
	slotOffPlugin         = slotOffData + 113 // NameData[64]
	slotOffSynced         = slotOffData + 177 // char
	slotOffFailover       = slotOffData + 178 // uint8 (bool)
	// [slotOffData+179 : slotOffData+184] — 5 bytes trailing padding

	// The database name older goopg builds appended after the 200-byte PG
	// struct. It is only read.
	slotExtOffset  = slotOnDiskSize // 200
	slotExtNameLen = 64
	slotExtSize    = slotExtNameLen // 64

	// RS_INVAL_WAL_REMOVED.
	rsInvalWALRemoved = 1
	// rsInvalIdleTimeout is RS_INVAL_IDLE_TIMEOUT (1 << 3). M0149-0037.
	rsInvalIdleTimeout = 8
	// rsInvalHorizon is RS_INVAL_HORIZON: a logical slot on a standby
	// whose (catalog_)xmin conflicted with a replayed snapshot horizon.
	rsInvalHorizon = 2
	// rsInvalWalLevel is RS_INVAL_WAL_LEVEL: a standby's logical slot after
	// the primary dropped below wal_level logical.
	rsInvalWalLevel = 4

	// ReplicationSlotPersistency (slot.h): RS_PERSISTENT, RS_EPHEMERAL,
	// RS_TEMPORARY. M0149-0038.
	rsPersistent = 0
	rsTemporary  = 2
)

var pgSlotCRCTable = crc32.MakeTable(crc32.Castagnoli)

// marshalSlotBinary encodes a Slot as PG's 200-byte ReplicationSlotOnDisk.
func marshalSlotBinary(slot *Slot) []byte {
	buf := make([]byte, slotOnDiskSize) // zero-initialised

	// Fixed header.
	binary.LittleEndian.PutUint32(buf[slotOffMagic:], slotMagic)
	// checksum filled below after slotdata is populated
	binary.LittleEndian.PutUint32(buf[slotOffVersion:], slotVersion)
	binary.LittleEndian.PutUint32(buf[slotOffLength:], slotV2Size)

	// slotdata fields.
	putNameData(buf[slotOffName:], slot.Name)
	binary.LittleEndian.PutUint32(buf[slotOffDatabase:], slot.DatabaseOID)
	// slotdata.persistency: RS_PERSISTENT = 0, RS_TEMPORARY = 2.
	if slot.Temporary {
		binary.LittleEndian.PutUint32(buf[slotOffPersistency:], rsTemporary)
	}
	binary.LittleEndian.PutUint32(buf[slotOffXmin:], uint32(slot.Xmin))
	binary.LittleEndian.PutUint32(buf[slotOffCatalogXmin:], uint32(slot.CatalogXmin))
	binary.LittleEndian.PutUint64(buf[slotOffRestartLSN:], slot.RestartLSN)
	if slot.Invalidated {
		v := uint32(rsInvalWALRemoved)
		switch slot.InvalidationCause {
		case SlotInvalidationCauseIdle:
			v = rsInvalIdleTimeout
		case SlotInvalidationCauseHorizon:
			v = rsInvalHorizon
		case SlotInvalidationCauseWalLevel:
			v = rsInvalWalLevel
		}
		binary.LittleEndian.PutUint32(buf[slotOffInvalidated:], v)
	}
	binary.LittleEndian.PutUint64(buf[slotOffConfirmedFlush:], slot.ConfirmedFlushLSN)
	binary.LittleEndian.PutUint64(buf[slotOffTwoPhaseAt:], slot.TwoPhaseAt)
	if slot.TwoPhase {
		buf[slotOffTwoPhase] = 1
	}
	if slot.Synced {
		buf[slotOffSynced] = 1
	}
	if slot.Failover {
		buf[slotOffFailover] = 1
	}
	putNameData(buf[slotOffPlugin:], slot.Plugin)

	// CRC32C over the checksummed region [8:200].
	crc := crc32.Checksum(buf[slotChecksumFrom:slotOnDiskSize], pgSlotCRCTable)
	binary.LittleEndian.PutUint32(buf[slotOffChecksum:], crc)

	return buf
}

// unmarshalSlotBinary decodes a PG binary slot state file.
// dirName is used as a fallback slot name if slotdata.name is empty.
func unmarshalSlotBinary(data []byte, dirName string) (*Slot, error) {
	if len(data) < slotOnDiskSize {
		return nil, fmt.Errorf("binary state too short (%d bytes, need %d)",
			len(data), slotOnDiskSize)
	}

	magic := binary.LittleEndian.Uint32(data[slotOffMagic:])
	if magic != slotMagic {
		return nil, fmt.Errorf("bad magic 0x%x (want 0x%x)", magic, slotMagic)
	}

	ver := binary.LittleEndian.Uint32(data[slotOffVersion:])
	if ver != slotVersion {
		return nil, fmt.Errorf("unsupported version %d (want %d)", ver, slotVersion)
	}

	length := binary.LittleEndian.Uint32(data[slotOffLength:])
	if length != slotV2Size {
		return nil, fmt.Errorf("unexpected length %d (want %d)", length, slotV2Size)
	}

	// Verify CRC32C over the checksummed region [8:200].
	stored := binary.LittleEndian.Uint32(data[slotOffChecksum:])
	computed := crc32.Checksum(data[slotChecksumFrom:slotOnDiskSize], pgSlotCRCTable)
	if stored != computed {
		return nil, fmt.Errorf("CRC mismatch stored=0x%08x computed=0x%08x",
			stored, computed)
	}

	name := getNameData(data[slotOffName : slotOffName+64])
	if name == "" {
		name = dirName
	}
	dbOID := binary.LittleEndian.Uint32(data[slotOffDatabase:])
	xmin := binary.LittleEndian.Uint32(data[slotOffXmin:])
	catalogXmin := binary.LittleEndian.Uint32(data[slotOffCatalogXmin:])
	restartLSN := binary.LittleEndian.Uint64(data[slotOffRestartLSN:])
	invalidatedVal := binary.LittleEndian.Uint32(data[slotOffInvalidated:])
	confirmedFlush := binary.LittleEndian.Uint64(data[slotOffConfirmedFlush:])
	plugin := getNameData(data[slotOffPlugin : slotOffPlugin+64])
	twoPhaseAt := binary.LittleEndian.Uint64(data[slotOffTwoPhaseAt:])
	twoPhase := data[slotOffTwoPhase] != 0
	persistency := binary.LittleEndian.Uint32(data[slotOffPersistency:])
	synced := data[slotOffSynced] != 0
	failover := data[slotOffFailover] != 0

	// A slot with a database is logical (SlotIsLogical, slot.h). Older
	// goopg builds wrote OID 0 for every slot, but a plugin only for
	// logical ones; PG never writes a plugin for a physical slot.
	kind := SlotPhysical
	if dbOID != 0 || plugin != "" {
		kind = SlotLogical
	}

	// The database name an older goopg build appended, if it is there.
	var dbName string
	if dbOID == 0 && len(data) >= slotOnDiskSize+slotExtSize {
		dbName = getNameData(data[slotExtOffset : slotExtOffset+slotExtNameLen])
	}

	return &Slot{
		Name:              name,
		Kind:              kind,
		RestartLSN:        restartLSN,
		ConfirmedFlushLSN: confirmedFlush,
		Invalidated:       invalidatedVal != 0,
		InvalidationCause: invalidationCauseName(invalidatedVal),
		Plugin:            plugin,
		LegacyDatabase:    dbName,
		DatabaseOID:       dbOID,
		CatalogXmin:       uint64(catalogXmin),
		Xmin:              uint64(xmin),
		TwoPhase:          twoPhase,
		TwoPhaseAt:        twoPhaseAt,
		Temporary:         persistency != rsPersistent,
		Synced:            synced,
		Failover:          failover,
	}, nil
}

// putNameData copies s into a 64-byte null-padded NameData region of dst.
// dst must have at least 64 bytes available; caller ensures this.
func putNameData(dst []byte, s string) {
	b := []byte(s)
	if len(b) >= 64 {
		b = b[:63] // leave room for null terminator
	}
	copy(dst[:64], b)
	// remaining bytes stay zero (buffer was zeroed by make)
}

// getNameData reads a null-terminated string from a 64-byte NameData slice.
func getNameData(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// invalidationCauseName is GetSlotInvalidationCauseName for a state file's
// ReplicationSlotInvalidationCause value.
func invalidationCauseName(v uint32) string {
	switch v {
	case 0:
		return ""
	case rsInvalIdleTimeout:
		return SlotInvalidationCauseIdle
	case rsInvalHorizon:
		return SlotInvalidationCauseHorizon
	case rsInvalWalLevel:
		return SlotInvalidationCauseWalLevel
	}
	return slotInvalidationCause
}
