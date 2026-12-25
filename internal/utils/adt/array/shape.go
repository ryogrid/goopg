package array

import "strconv"

// MaxDim is MAXDIM, the most dimensions an array has.
const MaxDim = 6

// AppendShaped writes an array as array_out does: the bounds if one is not 1, and
// the elements in the braces of their dimensions. elem writes element i.
func AppendShaped(dst []byte, dims, lbounds []int, delim byte, elem func(dst []byte, i int) ([]byte, error)) ([]byte, error) {
	if len(dims) == 0 {
		return append(dst, "{}"...), nil
	}
	for _, lb := range lbounds {
		if lb == 1 {
			continue
		}
		for k := range dims {
			dst = append(dst, '[')
			dst = strconv.AppendInt(dst, int64(lbounds[k]), 10)
			dst = append(dst, ':')
			dst = strconv.AppendInt(dst, int64(lbounds[k]+dims[k]-1), 10)
			dst = append(dst, ']')
		}
		dst = append(dst, '=')
		break
	}
	i := 0
	var level func(k int) error
	level = func(k int) (err error) {
		dst = append(dst, '{')
		for n := range dims[k] {
			if n > 0 {
				dst = append(dst, delim)
			}
			if k+1 < len(dims) {
				err = level(k + 1)
			} else {
				dst, err = elem(dst, i)
				i++
			}
			if err != nil {
				return err
			}
		}
		dst = append(dst, '}')
		return nil
	}
	return dst, level(0)
}
