package pglz

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// TestCompressMatchesUpstreamPGLZ pins byte-identity with real PostgreSQL.
//
// The golden files were produced by linking postgres/src/common/pg_lzcompress.c
// (PG 18.3) into a frontend harness and running pglz_compress() with
// PGLZ_strategy_default over the same blobs benchBlobs() builds. review/260831
// NB-17 replaced the brute-force match search with upstream's hash chain plus
// the good_match/good_drop early exit, which is what makes the output stream
// identical rather than merely valid: the old search found longer matches than
// PG does and so emitted a different (smaller) stream. Keeping the streams
// identical means a goopg-written TOAST value is bit-for-bit what PG would have
// written, so any divergence here is a compatibility regression, not a tuning
// choice.
func TestCompressMatchesUpstreamPGLZ(t *testing.T) {
	blobs := benchBlobs()
	for _, name := range []string{"nodetree", "text"} {
		want, err := os.ReadFile(filepath.Join("testdata", name+".pglz"))
		if err != nil {
			t.Fatal(err)
		}
		got := Compress(blobs[name])
		if !bytes.Equal(got, want) {
			t.Errorf("%s: Compress produced %d bytes, upstream pglz_compress produced %d; streams differ",
				name, len(got), len(want))
			continue
		}
		back, err := Decompress(got, len(blobs[name]))
		if err != nil {
			t.Fatalf("%s: Decompress: %v", name, err)
		}
		if !bytes.Equal(back, blobs[name]) {
			t.Errorf("%s: round trip mismatch", name)
		}
	}
}

// Values of all sizes and kinds are compressed, or refused, as pglz_compress of
// PostgreSQL 18.3 does: the sum is that of its results for the same values.
func TestCompressMatchesUpstreamOnRandomValues(t *testing.T) {
	const want = "cb9dc2f6f617ffa451e90671840fd8c7941bb4ff191a4f10a895c9037cfab16a"
	sum := sha256.New()
	for _, b := range randomBlobs() {
		size := int32(-1)
		c := Compress(b)
		if c != nil {
			size = int32(len(c))
		}
		_ = binary.Write(sum, binary.LittleEndian, size)
		sum.Write(c)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		t.Errorf("the results have the sum %s, want %s", got, want)
	}
}

func randomBlobs() (blobs [][]byte) {
	r := rand.New(rand.NewSource(7))
	for i := range 3000 {
		n := r.Intn([]int{100, 300, 3000, 20000}[i%4])
		first, letters := r.Intn(256), 1+r.Intn(200)
		b := make([]byte, n)
		for j := range b {
			b[j] = byte(first + r.Intn(letters))
		}
		// Copies of what is before make the matches.
		for j := 40; i%5 != 0 && j < n; j += r.Intn(20) {
			for from, l := r.Intn(j), r.Intn(300); l > 0 && j < n; l, from, j = l-1, from+1, j+1 {
				b[j] = b[from]
			}
		}
		blobs = append(blobs, b)
	}
	return blobs
}
