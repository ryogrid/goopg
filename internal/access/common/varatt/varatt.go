// Package varatt has the forms of a stored variable-length value that are more
// than its length and its bytes (varatt.h).
package varatt

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/access/common/pglz"
)

const (
	// PointerSize is TOAST_POINTER_SIZE: what a value takes in the row that is out
	// of line.
	PointerSize = 18

	external  = 0x01 // the first byte, VARATT_IS_1B_E
	TagOnDisk = 18   // VARTAG_ONDISK
	// tagInside is VARTAG_INDIRECT, which is never on disk: the size and the bytes
	// of a value as it is stored follow, in a tuple in memory.
	tagInside = 1

	sizeMask = 1<<30 - 1
)

// Pointer is varatt_external: a value in a TOAST relation.
type Pointer struct {
	RawSize    int32  // of the value with its length word of 4 bytes, not compressed
	ExtInfo    uint32 // the size in the relation, and the compression method in 2 bits
	ValueID    uint32 // chunk_id
	ToastRelID uint32 // OID of the TOAST relation
}

// NewPointer describes a value of rawSize bytes, without a length word, of which
// size bytes are stored.
func NewPointer(rawSize, size int, compressed bool, id, toastRel uint32) Pointer {
	p := Pointer{RawSize: int32(rawSize + 4), ExtInfo: uint32(size), ValueID: id, ToastRelID: toastRel}
	if compressed {
		p.ExtInfo |= pglz.CompressionMethodPGLZ << 30
	}
	return p
}

// IsExternal reports whether the stored value is a pointer.
func IsExternal(stored []byte) bool { return len(stored) > 0 && stored[0] == external }

// IsCompressed reports whether the stored value is compressed in line.
func IsCompressed(stored []byte) bool { return len(stored) > 0 && stored[0]&3 == 2 }

// AppendInside appends a stored value, whatever its form, to a tuple in memory,
// where it has no alignment.
func AppendInside(out, stored []byte) []byte {
	out = binary.LittleEndian.AppendUint32(append(out, external, tagInside), uint32(len(stored)))
	return append(out, stored...)
}

// Inside returns what AppendInside put at the start of data, and the bytes it
// takes.
func Inside(data []byte) (stored []byte, size int, ok bool) {
	if len(data) < 6 || data[0] != external || data[1] != tagInside {
		return nil, 0, false
	}
	size = 6 + int(binary.LittleEndian.Uint32(data[2:]))
	return data[6:min(size, len(data))], size, size <= len(data)
}

// ParsePointer reads the pointer that stored begins with.
func ParsePointer(stored []byte) (p Pointer, err error) {
	if len(stored) < PointerSize || stored[0] != external || stored[1] != TagOnDisk {
		return p, fmt.Errorf("invalid TOAST pointer % x", stored[:min(len(stored), PointerSize)])
	}
	u := func(at int) uint32 { return binary.LittleEndian.Uint32(stored[at:]) }
	p = Pointer{int32(u(2)), u(6), u(10), u(14)}
	if p.RawSize < 4 || p.Size() > int(p.RawSize)-4 {
		return p, fmt.Errorf("invalid TOAST pointer: %d bytes stored for a value of %d", p.Size(), p.RawSize)
	}
	return p, nil
}

// Append appends the pointer as it is in a row.
func (p Pointer) Append(out []byte) []byte {
	out = append(out, external, TagOnDisk)
	for _, v := range [...]uint32{uint32(p.RawSize), p.ExtInfo, p.ValueID, p.ToastRelID} {
		out = binary.LittleEndian.AppendUint32(out, v)
	}
	return out
}

// Size is VARATT_EXTERNAL_GET_EXTSIZE: the bytes in the TOAST relation.
func (p Pointer) Size() int { return int(p.ExtInfo & sizeMask) }

// Compressed is VARATT_EXTERNAL_IS_COMPRESSED.
func (p Pointer) Compressed() bool { return p.Size() < int(p.RawSize)-4 }

// Decompress returns the value, after room bytes, of which data is what a TOAST
// relation has if it is compressed: the word with the size and the method, and the
// bytes.
func Decompress(data []byte, room int) ([]byte, error) {
	return decompress(data, room, sizeMask)
}

// DecompressPrefix returns the first n bytes of the value, for which the first
// pglz.MaxCompressedSize(n) of the compressed bytes are enough.
func DecompressPrefix(data []byte, n int) ([]byte, error) { return decompress(data, 0, n) }

func decompress(data []byte, room, limit int) ([]byte, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("compressed value of %d bytes", len(data))
	}
	info := binary.LittleEndian.Uint32(data)
	if method := info >> 30; method != pglz.CompressionMethodPGLZ {
		return nil, fmt.Errorf("unsupported compression method %d", method)
	}
	rawSize := min(int(info&sizeMask), limit)
	return pglz.AppendDecompressed(make([]byte, room, room+rawSize), data[4:], rawSize)
}
