package executor

import (
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
)

// The logical decoder's view of a column's attmissingval: the text output
// of the ALTER TABLE ... ADD COLUMN ... DEFAULT fast-path value, which a
// tuple stored before the column existed reads for it. xlog cannot import
// the executor, so the executor installs the renderer. M0149-0073d.
func init() {
	xlog.MissingValueText = func(col catalog.Column) (string, bool) {
		mv, ok := col.MissingValue.(Datum)
		if !ok || mv.IsNull() {
			return "", false
		}
		return detailValueText(nil, col.Type, mv), true
	}
}
