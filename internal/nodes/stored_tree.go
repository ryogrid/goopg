package nodes

import (
	"regexp"
	"strconv"
)

// An expression that PostgreSQL stored (adbin, conbin, indexprs, indpred) is
// written back as it was as long as it still holds: goopg cannot make every
// tree itself, and PostgreSQL does not read goopg's text.

// IsOutOfLine reports whether tree is not one but the pointer to it
// (varatt_external): PostgreSQL moves long values to the catalog's TOAST table.
// goopg does not follow it, and writes it back as it is.
func IsOutOfLine(tree string) bool { return len(tree) == 18 && tree[0] == 0x01 && tree[1] == 18 }

var (
	storedVar   = regexp.MustCompile(`:varattno (-?\d+) :vartype (\d+) :vartypmod (-?\d+)`)
	storedAttno = regexp.MustCompile(`:varattno(syn)? (\d+)`)
)

// RenumberVars is tree after column number gone has left its relation: the
// columns behind it have moved up by one.
func RenumberVars(tree string, gone int) string {
	return storedAttno.ReplaceAllStringFunc(tree, func(s string) string {
		m := storedAttno.FindStringSubmatch(s)
		n, err := strconv.Atoi(m[2])
		if err != nil || n <= gone {
			return s
		}
		return ":varattno" + m[1] + " " + strconv.Itoa(n-1)
	})
}

// VarsMatch reports whether every column that tree reads has the type and the
// modifier that column returns for its number.
func VarsMatch(tree string, column func(attno int) (typ uint32, typmod int32, ok bool)) bool {
	for _, m := range storedVar.FindAllStringSubmatch(tree, -1) {
		attno, _ := strconv.Atoi(m[1])
		if attno <= 0 {
			continue // a system column, or the whole row
		}
		typ, typmod, ok := column(attno)
		if !ok || strconv.FormatUint(uint64(typ), 10) != m[2] || strconv.FormatInt(int64(typmod), 10) != m[3] {
			return false
		}
	}
	return true
}

// VarColumns lists the numbers of the columns that tree reads, in order of
// appearance.
func VarColumns(tree string) []int16 {
	var out []int16
	seen := map[int]bool{}
	for _, m := range storedVar.FindAllStringSubmatch(tree, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, int16(n))
		}
	}
	return out
}
