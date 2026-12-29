// Package pglz implements PostgreSQL's PGLZ (Lempel-Ziv) compression used for
// inline-compressed varlena values (VARATT_IS_4B_C). It is a faithful port of
// the wire format defined by src/common/pg_lzcompress.c and src/include/
// varatt.h, so that:
//
//   - varlena values goopg compresses (e.g. bootstrap pg_rewrite.ev_action
//     pg_node_tree blobs) can be decompressed by a real PostgreSQL reading the
//     catalog — for instance an attached PG standby, and
//   - inline-compressed varlena values produced by real PostgreSQL can be
//     decompressed by goopg (logical-replication decode, heap/catalog reads).
//
// The compressed varlena layout (little-endian, per varatt.h) is:
//
//	[4B va_header = (totalSize<<2)|0x02]  VARATT_IS_4B_C
//	[4B va_tcinfo = rawSize | (method<<30)]
//	[compressed PGLZ token stream]
//
// va_tcinfo stores the original (decompressed) size in the low 30 bits and the
// ToastCompressionId in the top 2 bits (PGLZ = 0, LZ4 = 1). Only PGLZ is
// implemented here.
package pglz

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"sync"
)

// CompressionMethodPGLZ is ToastCompressionId_PGLZ, the value stored in the top
// two bits of a compressed varlena's va_tcinfo. LZ4 (1) is not implemented.
const CompressionMethodPGLZ = 0

const (
	// minMatchLen is the shortest back-reference PGLZ encodes; shorter runs
	// are emitted as literals.
	minMatchLen = 3
	// maxMatchLen is the longest match PGLZ can encode: the 4-bit length
	// nibble saturates at 0x0f (=> base 18) and an optional extension byte
	// adds up to 255 more.
	maxMatchLen = 18 + 255
	// maxOffset is the largest distance pglz_find_match goes back.
	maxOffset = 4094
	// maxHistoryLists and histSize are PGLZ_MAX_HISTORY_LISTS and
	// PGLZ_HISTORY_SIZE.
	maxHistoryLists = 8192
	histSize        = 4096
	// minInputSize, minCompRate and firstSuccessBy are those of
	// strategy_default_data, which says when to give up.
	minInputSize   = 32
	minCompRate    = 25
	firstSuccessBy = 1024
	// goodMatch / goodDrop are upstream's default strategy knobs
	// (strategy_default_data): stop the history walk once a match this long is
	// found, and lower that bar by this percentage per visited candidate. They
	// bound the chain walk without which a highly repetitive input degenerates
	// to the old brute-force cost.
	goodMatch = 128
	goodDrop  = 10
)

// extSizeMask is VARLENA_EXTSIZE_MASK: the low 30 bits of va_tcinfo hold the
// original (decompressed) size; the top 2 bits hold the compression method.
const extSizeMask = (uint32(1) << 30) - 1

// history is the memory of a compression: the positions seen by their hash, as
// the lists hist_start and hist_entries of pg_lzcompress.c.
type history struct {
	head [maxHistoryLists]int32 // the newest position + 1 with a hash, 0 for none
	prev [histSize]int32        // the one before position i, at i%histSize
}

var histories = sync.Pool{New: func() any { return new(history) }}

// Compress is pglz_compress with the default strategy: a raw PGLZ token stream
// without the varlena header, for which see BuildCompressedVarlena, and the same
// bytes as PostgreSQL's. It is nil for a value that is too short or that does not
// get a quarter smaller.
func Compress(data []byte) []byte {
	n := len(data)
	if n < minInputSize {
		return nil
	}
	maxResult := n * (100 - minCompRate) / 100
	lists := maxHistoryLists
	switch {
	case n < 128:
		lists = 512
	case n < 256:
		lists = 1024
	case n < 512:
		lists = 2048
	case n < 1024:
		lists = 4096
	}
	mask := lists - 1
	hist := histories.Get().(*history)
	defer histories.Put(hist)
	clear(hist.head[:lists])

	out := make([]byte, 0, min(maxResult+4, n/2+64))
	found := false
	ctrlAt, ctrl := 0, byte(0) // the control byte and its next bit, 0 if it is full
	for i := 0; i < n; {
		if len(out) >= maxResult || !found && len(out) >= firstSuccessBy {
			return nil
		}
		if ctrl == 0 {
			ctrlAt, ctrl = len(out), 1
			out = append(out, 0)
		}
		length, off := hist.find(data, i, mask)
		if length < minMatchLen {
			out = append(out, data[i])
			length = 1
		} else {
			// Offsets and lengths over 17 take the extension byte.
			out[ctrlAt] |= ctrl
			if length > 17 {
				out = append(out, byte(off&0xf00>>4)|0x0f, byte(off), byte(length-18))
			} else {
				out = append(out, byte(off&0xf00>>4)|byte(length-minMatchLen), byte(off))
			}
			found = true
		}
		ctrl <<= 1
		for end := i + length; i < end; i++ {
			h := histIdx(data, i, mask)
			hist.prev[i%histSize] = hist.head[h]
			hist.head[h] = int32(i + 1)
		}
	}
	if len(out) >= maxResult {
		return nil
	}
	return out
}

// find is pglz_find_match: the longest match of what begins at position i, among
// the candidates that it looks at.
func (hist *history) find(data []byte, i, mask int) (length, offset int) {
	rest := data[i:]
	if len(rest) > maxMatchLen {
		rest = rest[:maxMatchLen]
	}
	good := goodMatch
	for next := hist.head[histIdx(data, i, mask)]; next != 0; {
		cand := int(next - 1)
		off := i - cand
		if off > maxOffset {
			break
		}
		if l := commonPrefix(rest, data[cand:]); l > length {
			length, offset = l, off
		}
		if length >= good {
			break
		}
		good -= good * goodDrop / 100
		next = hist.prev[cand%histSize]
	}
	return length, offset
}

func commonPrefix(a, b []byte) int {
	n := 0
	for len(a)-n >= 8 && len(b)-n >= 8 {
		if x := binary.LittleEndian.Uint64(a[n:]) ^ binary.LittleEndian.Uint64(b[n:]); x != 0 {
			return n + bits.TrailingZeros64(x)/8
		}
		n += 8
	}
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// histIdx is pglz_hist_idx: the hash of the four bytes from pos on, or of one if
// there are fewer. They are signed, as char is where PostgreSQL usually runs.
func histIdx(data []byte, pos, mask int) int {
	if len(data)-pos < 4 {
		return int(int8(data[pos])) & mask
	}
	d := data[pos : pos+4]
	return (int(int8(d[0]))<<6 ^ int(int8(d[1]))<<4 ^ int(int8(d[2]))<<2 ^ int(int8(d[3]))) & mask
}

// Decompress decodes a raw PGLZ token stream into exactly rawSize bytes. It
// mirrors pglz_decompress, including the overlapping run-length copy semantics
// used when a match offset is smaller than its length. It errors on a
// truncated or corrupt stream, or when the produced length does not equal
// rawSize.
func Decompress(src []byte, rawSize int) ([]byte, error) {
	if rawSize < 0 {
		return nil, fmt.Errorf("pglz: negative rawSize %d", rawSize)
	}
	return AppendDecompressed(make([]byte, 0, rawSize), src, rawSize)
}

// MaxCompressedSize is pglz_maximum_compressed_size: the compressed bytes that give
// the first rawSize bytes of a value, however long it is.
func MaxCompressedSize(rawSize int) int {
	// One control bit for each byte at most, and a tag of which the last byte is
	// not used up to the end.
	return (rawSize*9+7)/8 + 2
}

// AppendDecompressed is Decompress into out, behind what is there; out has the
// room for it. src may be longer than what the rawSize bytes need.
func AppendDecompressed(out, src []byte, rawSize int) ([]byte, error) {
	dst := out[len(out):]
	sp := 0
	for sp < len(src) && len(dst) < rawSize {
		ctrl := src[sp]
		sp++
		for bit := 0; bit < 8 && sp < len(src) && len(dst) < rawSize; bit++ {
			if ctrl&1 != 0 {
				// Match tag (2 bytes, plus an optional extension byte).
				if sp+2 > len(src) {
					return nil, fmt.Errorf("pglz: truncated match tag")
				}
				b0 := src[sp]
				b1 := src[sp+1]
				sp += 2
				length := int(b0&0x0f) + minMatchLen
				off := (int(b0&0xf0) << 4) | int(b1)
				if length == 18 {
					if sp >= len(src) {
						return nil, fmt.Errorf("pglz: truncated extension byte")
					}
					length += int(src[sp])
					sp++
				}
				// A zero offset or one reaching before the output start is
				// corrupt (and would otherwise loop forever).
				if off == 0 || off > len(dst) {
					return nil, fmt.Errorf("pglz: invalid offset %d at output pos %d", off, len(dst))
				}
				if remaining := rawSize - len(dst); length > remaining {
					length = remaining
				}
				// review/260831 NB-18: only an overlapping match (off <
				// length) needs the byte-at-a-time run-length expansion; the
				// common non-overlapping case is one copy. dst is pre-sized to
				// rawSize, so neither branch reallocates.
				start := len(dst) - off
				if off >= length {
					dst = append(dst, dst[start:start+length]...)
				} else {
					for k := 0; k < length; k++ {
						dst = append(dst, dst[start+k])
					}
				}
			} else {
				dst = append(dst, src[sp])
				sp++
			}
			ctrl >>= 1
		}
	}
	if len(dst) != rawSize {
		return nil, fmt.Errorf("pglz: decompressed %d bytes, want %d", len(dst), rawSize)
	}
	return out[:len(out)+rawSize], nil
}

// BuildCompressedVarlena wraps a PGLZ-compressed payload in the full
// inline-compressed 4-byte varlena on-disk representation (va_header +
// va_tcinfo + payload) for a value whose original length is rawSize.
func BuildCompressedVarlena(compressed []byte, rawSize int) []byte {
	total := 8 + len(compressed)
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2|0x02) // VARATT_IS_4B_C
	binary.LittleEndian.PutUint32(buf[4:8], uint32(rawSize)&extSizeMask|
		uint32(CompressionMethodPGLZ)<<30) // va_tcinfo: rawsize | method<<30
	copy(buf[8:], compressed)
	return buf
}

// DecodeInlineCompressed parses an inline-compressed 4-byte varlena
// (VARATT_IS_4B_C) beginning at data[0] and returns the decompressed payload
// and the number of bytes the whole varlena occupied on disk. Only PGLZ
// (method 0) is supported; an LZ4 or unknown method is reported as an error.
func DecodeInlineCompressed(data []byte) ([]byte, int, error) {
	if len(data) < 8 {
		return nil, 0, fmt.Errorf("pglz: truncated compressed varlena header")
	}
	total := int(binary.LittleEndian.Uint32(data[:4]) >> 2)
	if total < 8 || total > len(data) {
		return nil, 0, fmt.Errorf("pglz: truncated compressed varlena (total=%d, have=%d)", total, len(data))
	}
	tcinfo := binary.LittleEndian.Uint32(data[4:8])
	rawSize := int(tcinfo & extSizeMask)
	method := tcinfo >> 30
	if method != CompressionMethodPGLZ {
		return nil, 0, fmt.Errorf("pglz: unsupported varlena compression method %d", method)
	}
	payload, err := Decompress(data[8:total], rawSize)
	if err != nil {
		return nil, 0, err
	}
	return payload, total, nil
}
