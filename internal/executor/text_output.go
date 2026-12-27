package executor

import (
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// textOutput is typedCastText with the type looked up once. The style is read anew
// when a setting has changed; goroutines share it, so it is replaced and not
// modified.
type textOutput struct {
	f     outputFunc
	style atomic.Pointer[readStyle]
}

// readStyle is a style and the settings that it was read from.
type readStyle struct {
	settings [len(outputSettings)]string
	OutputStyle
}

func newTextOutput(ctx *Context, typ catalog.Type) *textOutput {
	return &textOutput{f: outputFuncFor(ctx, typ)}
}

func (o *textOutput) currentStyle(ctx *Context) *OutputStyle {
	if o.f.needs == 0 || ctx == nil || ctx.GetSetting == nil {
		return &CanonicalOutputStyle
	}
	var settings [len(outputSettings)]string
	for i := range outputSettings {
		if s := &outputSettings[i]; o.f.needs&s.need != 0 {
			settings[i], _ = ctx.GetSetting(s.name)
		}
	}
	st := o.style.Load()
	if st == nil || st.settings != settings {
		st = &readStyle{settings, outputStyleFor(ctx, o.f.needs)}
		o.style.Store(st)
	}
	return &st.OutputStyle
}

func (o *textOutput) text(ctx *Context, d Datum) string {
	if d.Kind == KindBool {
		return strconv.FormatBool(d.BoolValue())
	}
	if o.f.kind == outputInet && d.Kind == KindString {
		return networkShow(d.StringValue())
	}
	var buf [64]byte
	return string(o.f.append(buf[:0], d, o.currentStyle(ctx), ctx))
}

func (s *exprTreeSlab) textOutputNode(child int32, o *textOutput) int32 {
	*s = append(*s, ExprNode{Kind: ExprTextOutput, childA: child, childB: noExpr, output: o})
	return int32(len(*s)) - 1
}

// castOutput is the function that a cast to text without a length calls, if its
// result depends on the type and not on the value: evalCastValue does the rest.
func castOutput(ctx *Context, x *optimizer.CastExpr) *textOutput {
	if x.TargetType != "text" || x.Assigned != nil || x.Typmod != 0 || x.SourceType == "" || strings.HasSuffix(x.SourceType, "[]") {
		return nil
	}
	if x.Operand != nil && optimizer.ExprType(x.Operand).IsArray { // SourceType is its element's
		return nil
	}
	o := newTextOutput(ctx, catalog.Type{Name: x.SourceType})
	switch o.f.kind {
	case outputFloat, outputDate, outputTimestamp, outputTimestampTZ, outputTime, outputTimeTZ, outputInterval, outputBytea, outputMoney:
		return o
	}
	return nil
}
