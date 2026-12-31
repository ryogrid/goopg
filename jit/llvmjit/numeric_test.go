package llvmjit

import "testing"

func TestSmallInverses(t *testing.T) {
	for i, p := range []int64{1, 10, 100, 1000} {
		for d := int64(0); i > 0 && d < 10000; d++ {
			if q := d * smallInverses[i] >> 32; q != d/p {
				t.Fatalf("%d / %d = %d", d, p, q)
			}
		}
	}
}
