package mmgr

import "os"

// clobberFreed is CLOBBER_FREED_MEMORY of upstream, switched on by the
// environment: what Reset and Release give back is overwritten, and a value
// that names a released context is an error rather than an empty string. The
// servers of internal/testport run with it.
var clobberFreed = os.Getenv(ClobberFreedMemoryEnv) == "1"

// ClobberFreedMemoryEnv switches clobberFreed on if it is "1".
const ClobberFreedMemoryEnv = "GOOPG_CLOBBER_FREED_MEMORY"

func clobber(chunks []chunk) {
	for i := range chunks {
		b := chunks[i].buf
		for j := range b {
			b[j] = 0x7F // wipe_mem
		}
	}
}

// releasedContext stands at the id of a released context if clobberFreed is on.
var releasedContext = &Context{cs: defaultChunkSize}

func checkReleased(c *Context) {
	if c == releasedContext {
		panic("value read from a memory context that was released")
	}
}
