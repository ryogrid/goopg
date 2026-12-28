package executor

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// storedValue is a value of a composite, range or multirange type that was read from a
// table or an index. Its text costs more than reading the whole row of the table, and
// count(v) or (v).a do not need it. It belongs to the goroutine that read it: others get
// the text (MaterializeArena).
type storedValue struct {
	state  textMaker
	desc   *rowDesc // of a composite value
	stored []byte   // without the length
	st     array.OutputStyle
	text   string
}

// textMaker is the type of a storedValue.
type textMaker interface {
	storedType
	makeText(*storedValue) (string, error)
}

// datum is a string for all that do not ask for storedValueOf. Its ArenaID makes
// operators that keep a row copy it.
func (v *storedValue) datum() Datum {
	return Datum{Kind: KindString, ArenaID: mmgr.NoContextID, Buf: unsafe.Slice((*byte)(unsafe.Pointer(v)), unsafe.Sizeof(*v))}
}

func storedValueOf(d *Datum) *storedValue {
	if d.ArenaID != mmgr.NoContextID {
		return nil
	}
	return (*storedValue)(unsafe.Pointer(unsafe.SliceData(d.Buf)))
}

// String panics if a part cannot be read. Who made v has checked the sizes.
func (v *storedValue) String() string {
	if v.text == "" { // the shortest is () or {}
		text, err := v.state.makeText(v)
		if err != nil {
			panic(fmt.Errorf("stored value of type %d: %w", v.state.elemOID(), err))
		}
		v.text = text
	}
	return v.text
}

// isOf tells whether v can be stored as it is in a column of type t.
func (v *storedValue) isOf(ctx *Context, t *catalog.Type) bool {
	if t.Class == 0 || t.IsArray || ctx == nil {
		return false
	}
	if v.desc != nil {
		if t.Class != catalog.ClassComposite {
			return false
		}
		s := ctx.rowState(t)
		return s != nil && s.seen.Load() == v.desc
	}
	from, ok := v.state.(*rangeState)
	to, same := ctx.storedType(t).(*rangeState)
	// Row types change, and row_type_changes.go converts the bounds.
	return ok && same && from.oid == to.oid && (from == to || from.def.Sub.Type.Class != catalog.ClassComposite && !catalog.IsRangeClass(from.def.Sub.Type.Class))
}

// image is v as it is stored.
func (v *storedValue) image() []byte {
	if len(v.stored) <= pgVarlenaShortMaxBody {
		return varlenaBytes(v.stored)
	}
	out := binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(v.stored)), uint32(4+len(v.stored))<<2)
	return append(out, v.stored...)
}

// shortVarlena gives a value with a length of four bytes one of one byte if that is
// possible.
func shortVarlena(full []byte, err error) ([]byte, error) {
	if err == nil && len(full)-4 <= pgVarlenaShortMaxBody {
		return varlenaBytes(full[4:]), nil
	}
	return full, err
}
