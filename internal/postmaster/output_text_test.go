package postmaster

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

// appendTypedCellText is the text the server sends for a value under the
// settings.
func (s *Server) appendTypedCellText(dst []byte, d executor.Datum, typ catalog.Type, getSetting func(name string) (string, bool), _ ...func(schema string) bool) []byte {
	ctx := executor.ConstContext(s.cfg.Catalog, getSetting)
	return executor.NewRowOutput(ctx, 1, func(int) catalog.Type { return typ }).Append(dst, 0, d)
}
