// Package snowball has the stemmers of PostgreSQL's snowball dictionaries, generated from
// its C sources, and the functions of utilities.c that they call.
package snowball

// env is struct SN_env: the word p with the cursor c, the limits l and lb, the slice
// from bra to ket, and the string and integer variables of a stemmer.
type env struct {
	p                  []byte
	c, l, lb, bra, ket int
	S                  [][]byte
	I                  []int
}

// among is an entry of a table of strings sorted for find_among: sub is the entry that
// is the longest part of it.
type among struct {
	s        string
	sub, res int
	fn       func(*env) int
}

type stemmer struct {
	stem                  func(*env) int
	strings, intVariables int
}

// Has tells whether there is a stemmer for the language.
func Has(language string) bool { return stemmers[language].stem != nil }

// Stem is the stem of a word in lower case.
func Stem(language, word string) string {
	s := stemmers[language]
	z := &env{p: []byte(word), l: len(word), S: make([][]byte, s.strings), I: make([]int, s.intVariables)}
	s.stem(z)
	if z.l == 0 {
		return word // as dsnowball_lexize
	}
	return string(z.p[:z.l])
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func skip_utf8(p []byte, c, limit, n int) int {
	if n < 0 {
		return -1
	}
	for ; n > 0; n-- {
		if c >= limit {
			return -1
		}
		b := p[c]
		c++
		if b >= 0xC0 {
			for c < limit && p[c] >= 0x80 && p[c] < 0xC0 {
				c++
			}
		}
	}
	return c
}

func skip_b_utf8(p []byte, c, limit, n int) int {
	if n < 0 {
		return -1
	}
	for ; n > 0; n-- {
		if c <= limit {
			return -1
		}
		c--
		if p[c] >= 0x80 {
			for c > limit && p[c] < 0xC0 {
				c--
			}
		}
	}
	return c
}

// get is get_utf8: the character at c and its length, 0 at the limit.
func get(p []byte, c, limit int) (ch, n int) {
	if c >= limit {
		return 0, 0
	}
	b0 := int(p[c])
	c++
	if b0 < 0xC0 || c == limit {
		return b0, 1
	}
	b1 := int(p[c]) & 0x3F
	c++
	if b0 < 0xE0 || c == limit {
		return (b0&0x1F)<<6 | b1, 2
	}
	b2 := int(p[c]) & 0x3F
	c++
	if b0 < 0xF0 || c == limit {
		return (b0&0xF)<<12 | b1<<6 | b2, 3
	}
	return (b0&7)<<18 | b1<<12 | b2<<6 | int(p[c])&0x3F, 4
}

// getBack is get_b_utf8: the character before c.
func getBack(p []byte, c, limit int) (ch, n int) {
	if c <= limit {
		return 0, 0
	}
	c--
	b := int(p[c])
	if b < 0x80 || c == limit {
		return b, 1
	}
	a := b & 0x3F
	c--
	b = int(p[c])
	if b >= 0xC0 || c == limit {
		return (b&0x1F)<<6 | a, 2
	}
	a |= (b & 0x3F) << 6
	c--
	b = int(p[c])
	if b >= 0xE0 || c == limit {
		return (b&0xF)<<12 | a, 3
	}
	c--
	return int(p[c]&7)<<18 | (b&0x3F)<<12 | a, 4
}

// grouping moves over characters that are in the bitmap s of min to max, or are not.
func grouping(z *env, s string, min, max, repeat int, in, back bool) int {
	for {
		var ch, w int
		if back {
			ch, w = getBack(z.p, z.c, z.lb)
		} else {
			ch, w = get(z.p, z.c, z.l)
		}
		if w == 0 {
			return -1
		}
		if (ch <= max && ch >= min && s[(ch-min)>>3]&(1<<((ch-min)&7)) != 0) != in {
			return w
		}
		if back {
			w = -w
		}
		if z.c += w; repeat == 0 {
			return 0
		}
	}
}

func in_grouping_U(z *env, s string, min, max, repeat int) int {
	return grouping(z, s, min, max, repeat, true, false)
}

func in_grouping_b_U(z *env, s string, min, max, repeat int) int {
	return grouping(z, s, min, max, repeat, true, true)
}

func out_grouping_U(z *env, s string, min, max, repeat int) int {
	return grouping(z, s, min, max, repeat, false, false)
}

func out_grouping_b_U(z *env, s string, min, max, repeat int) int {
	return grouping(z, s, min, max, repeat, false, true)
}

func eq_s(z *env, n int, s string) int {
	if z.l-z.c < n || string(z.p[z.c:z.c+n]) != s {
		return 0
	}
	z.c += n
	return 1
}

func eq_s_b(z *env, n int, s string) int {
	if z.c-z.lb < n || string(z.p[z.c-n:z.c]) != s {
		return 0
	}
	z.c -= n
	return 1
}

func eq_v(z *env, s []byte) int   { return eq_s(z, len(s), string(s)) }
func eq_v_b(z *env, s []byte) int { return eq_s_b(z, len(s), string(s)) }

func find_among(z *env, v []among, _ int) int   { return find(z, v, false) }
func find_among_b(z *env, v []among, _ int) int { return find(z, v, true) }

func find(z *env, v []among, back bool) int {
	i, j, c, commonI, commonJ := 0, len(v), z.c, 0, 0
	for first := false; ; {
		k := i + (j-i)>>1
		diff, common, w := 0, min(commonI, commonJ), &v[k]
		for common < len(w.s) {
			if back {
				if c-common == z.lb {
					diff = -1
					break
				}
				diff = int(z.p[c-1-common]) - int(w.s[len(w.s)-1-common])
			} else {
				if c+common == z.l {
					diff = -1
					break
				}
				diff = int(z.p[c+common]) - int(w.s[common])
			}
			if diff != 0 {
				break
			}
			common++
		}
		if diff < 0 {
			j, commonJ = k, common
		} else {
			i, commonI = k, common
		}
		if j-i <= 1 {
			if i > 0 || j == i || first {
				break
			}
			first = true // v[0] has not been looked at
		}
	}
	for i >= 0 {
		w := &v[i]
		if commonI >= len(w.s) {
			end := c + len(w.s)
			if back {
				end = c - len(w.s)
			}
			if z.c = end; w.fn == nil {
				return w.res
			}
			found := w.fn(z)
			if z.c = end; found != 0 {
				return w.res
			}
		}
		i = w.sub
	}
	return 0
}

// replace puts s in place of the bytes from bra to ket and returns the change in length.
func replace(z *env, bra, ket int, s string) int {
	change := len(s) - (ket - bra)
	p := make([]byte, 0, len(z.p)+change)
	p = append(append(append(p, z.p[:bra]...), s...), z.p[ket:]...)
	z.p = p
	z.l += change
	if change != 0 {
		if z.c >= ket {
			z.c += change
		} else if z.c > bra {
			z.c = bra
		}
	}
	return change
}

func slice_from_s(z *env, _ int, s string) int {
	if z.bra < 0 || z.bra > z.ket || z.ket > z.l || z.l > len(z.p) {
		return -1
	}
	replace(z, z.bra, z.ket, s)
	return 0
}

func slice_from_v(z *env, s []byte) int { return slice_from_s(z, len(s), string(s)) }
func slice_del(z *env) int              { return slice_from_s(z, 0, "") }

func insert_s(z *env, bra, ket, _ int, s string) int {
	change := replace(z, bra, ket, s)
	if bra <= z.bra {
		z.bra += change
	}
	if bra <= z.ket {
		z.ket += change
	}
	return 0
}

func insert_v(z *env, bra, ket int, s []byte) int { return insert_s(z, bra, ket, len(s), string(s)) }

func slice_to(z *env, _ []byte) []byte  { return append([]byte{}, z.p[z.bra:z.ket]...) }
func assign_to(z *env, _ []byte) []byte { return append([]byte{}, z.p[:z.l]...) }

func len_utf8(p []byte) int {
	n := 0
	for _, b := range p {
		if b >= 0xC0 || b < 0x80 {
			n++
		}
	}
	return n
}
