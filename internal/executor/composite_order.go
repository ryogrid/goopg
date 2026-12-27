package executor

import (
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// imageComparator compares the stored values of a column as the default btree operator
// class of its type does. inPGOrder is false if it is the order of goopg's keys instead.
func imageComparator(im *catalog.InMemory, col *catalog.Column, db uint32) (compare nbtree.PGAttrComparator, inPGOrder bool) {
	if col.Type.IsArray {
		elem := catalog.Column{Type: col.Type}
		elem.Type.IsArray = false
		_, size, align, varlena, ok := arrayElemTypeInfo(col.Type.Name)
		if elem.Type.Class != 0 {
			size, align, varlena, ok = 4, catalog.PhysicalTypeAlignName(elem.Type), elem.Type.Class != catalog.ClassEnum, true
		}
		if ok {
			if c, inPGOrder := imageComparator(im, &elem, db); inPGOrder {
				if varlena {
					size = -1
				}
				return (&arrayOrder{size, align, c}).compare, true
			}
		}
		return byteFormatComparator(im, col, db), false
	}
	switch col.Type.Class {
	case catalog.ClassEnum:
		if et := im.EnumOfColumn(col, db); et != nil {
			return im.NewEnumComparator(et.OID).CompareImages, true
		}
	case catalog.ClassComposite:
		r := &rowComparator{im: im.Live(), typ: col.Type, db: db}
		if o := r.load(); o != nil {
			return r.compare, o.inPGOrder
		}
	case catalog.ClassRange, catalog.ClassRange8, catalog.ClassMultirange, catalog.ClassMultirange8:
		if o, inPGOrder := newRangeOrder(im.Live(), col.Type, db); o != nil {
			return o.compareImages, inPGOrder
		}
	default:
		if oid, ok := pgIndexKeyTypeOID(col); ok && pgIndexCollationOrderable(col.Collation) {
			if c := pgIndexComparatorForOID(oid); c != nil {
				return c, true
			}
		}
	}
	return byteFormatComparator(im, col, db), false
}

// rowComparator is record_cmp for stored values of one type. An index is the same for
// all sessions, so it reads the live state.
type rowComparator struct {
	im   *catalog.InMemory
	typ  catalog.Type
	db   uint32
	last atomic.Pointer[rowOrder]
}

type rowOrder struct {
	version   uint64
	inPGOrder bool
	attrs     []attrOrder
}

type attrOrder struct {
	dropped bool
	info    colTypeInfo
	compare nbtree.PGAttrComparator
}

func (r *rowComparator) load() *rowOrder {
	version := r.im.Version()
	if o := r.last.Load(); o != nil && o.version == version {
		return o
	}
	ctx := &Context{Catalog: r.im, CurrentDatabaseOid: r.db}
	d := newRowDesc(ctx, r.im, r.typ)
	if d == nil {
		return r.last.Load()
	}
	o := &rowOrder{version: version, inPGOrder: true, attrs: make([]attrOrder, len(d.cols))}
	for i := range d.cols {
		a := &o.attrs[i]
		if a.dropped, a.info = d.cols[i].Dropped, d.info[i]; a.dropped {
			continue
		}
		var same bool
		a.compare, same = imageComparator(r.im, &d.cols[i], r.db)
		o.inPGOrder = o.inPGOrder && same
	}
	r.last.Store(o)
	return o
}

func (r *rowComparator) compare(a, b []byte) int {
	x, xerr := newAttrWalk(a)
	y, yerr := newAttrWalk(b)
	o := r.load()
	if xerr != nil || yerr != nil || o == nil {
		return nbtree.CompareKeys(a, b)
	}
	for i := range o.attrs {
		attr := &o.attrs[i]
		xv, xerr := x.next(i, &attr.info)
		yv, yerr := y.next(i, &attr.info)
		switch {
		case xerr != nil || yerr != nil:
			return nbtree.CompareKeys(a, b)
		case attr.dropped || xv == nil && yv == nil:
			continue
		case xv == nil: // NULL
			return 1
		case yv == nil:
			return -1
		}
		if c := attr.compare(xv, yv); c != 0 {
			return c
		}
	}
	return 0
}

// attrWalk gives the stored attributes of a composite value one by one.
type attrWalk struct {
	rowImage
	off int
}

func newAttrWalk(image []byte) (attrWalk, error) {
	p, _, err := decodePhysicalPGVarlena(image)
	if err != nil {
		return attrWalk{}, err
	}
	r, err := parseRowImage(p)
	return attrWalk{rowImage: r}, err
}

// next is the image of attribute i, nil for NULL.
func (w *attrWalk) next(i int, ci *colTypeInfo) ([]byte, error) {
	if i >= w.natts || w.bitmap != nil && w.bitmap[i/8]>>(i%8)&1 == 0 {
		return nil, nil
	}
	off := catalog.AttAlignPointer(w.data, w.off, ci.align, ci.isVarlena)
	if off < len(w.data) {
		n, ok := int(ci.attLen), ci.attLen > 0
		if ci.isVarlena {
			n, ok = physicalPGVarlenaSize(w.data[off:])
		}
		if ok && n <= len(w.data)-off {
			w.off = off + n
			return w.data[off:w.off:w.off], nil
		}
	}
	return nil, fmt.Errorf("invalid composite value")
}

// arrayOrder is array_cmp for stored arrays whose elements have size bytes, -1 for
// varlenas.
type arrayOrder struct {
	size, align int
	elem        nbtree.PGAttrComparator
}

// arrayImage is a stored array; an element that is NULL is nil.
type arrayImage struct {
	shape []int32 // the dimensions, then the lower bounds
	elems [][]byte
}

func (o *arrayOrder) parse(image []byte) (v arrayImage, err error) {
	p, _, err := decodePhysicalPGVarlena(image)
	if err != nil {
		return v, err
	}
	bad := fmt.Errorf("invalid array")
	if len(p) < 12 {
		return v, bad
	}
	ndim := int(int32(binary.LittleEndian.Uint32(p)))
	if ndim < 0 || ndim > array.MaxDim || len(p) < 12+8*ndim {
		return v, bad
	}
	n := min(ndim, 1)
	for i := range 2 * ndim {
		x := int32(binary.LittleEndian.Uint32(p[12+4*i:]))
		v.shape = append(v.shape, x)
		if i < ndim {
			if n *= int(x); n < 0 || n > len(p)*8 {
				return v, bad
			}
		}
	}
	data := p[12+8*ndim:]
	var nulls []byte
	if off := int(binary.LittleEndian.Uint32(p[4:])); off > 0 {
		if len(data) < (n+7)/8 || off < 4 || off-4 > len(p) {
			return v, bad
		}
		nulls, data = data, p[off-4:]
	}
	v.elems = make([][]byte, n)
	off := 0
	for i := range v.elems {
		if nulls != nil && nulls[i/8]&(1<<(i%8)) == 0 {
			continue
		}
		off = alignPhysicalPGOffset(off, o.align)
		size, ok := o.size, true
		if size < 0 && off < len(data) {
			size, ok = physicalPGVarlenaSize(data[off:])
		}
		if !ok || size < 0 || off+size > len(data) {
			return v, bad
		}
		v.elems[i] = data[off : off+size : off+size]
		off += size
	}
	return v, nil
}

func (o *arrayOrder) compare(a, b []byte) int {
	x, xerr := o.parse(a)
	y, yerr := o.parse(b)
	if xerr != nil || yerr != nil {
		return nbtree.CompareKeys(a, b)
	}
	for i := range min(len(x.elems), len(y.elems)) {
		p, q := x.elems[i], y.elems[i]
		switch {
		case p == nil && q == nil:
			continue
		case p == nil:
			return 1
		case q == nil:
			return -1
		}
		if c := o.elem(p, q); c != 0 {
			return c
		}
	}
	if c := len(x.elems) - len(y.elems); c != 0 {
		return c
	}
	if c := len(x.shape) - len(y.shape); c != 0 {
		return c
	}
	for i := range x.shape {
		if c := int64(x.shape[i]) - int64(y.shape[i]); c != 0 {
			return int(c)
		}
	}
	return 0
}

// byteFormatComparator is for values that goopg can order only by its byte format.
func byteFormatComparator(im *catalog.InMemory, col *catalog.Column, db uint32) nbtree.PGAttrComparator {
	var mu sync.Mutex // a Context is for one session
	ctx := &Context{Catalog: im, CurrentDatabaseOid: db}
	format := func(image []byte) ([]byte, error) {
		v, err := ctx.decodeValue(col.Type, image, array.DefaultOutputStyle())
		if err != nil {
			return nil, err
		}
		key, kerr := encodeBTreeKeyForColumn(ctx, v, col, 0)
		if kerr != nil {
			return nil, kerr
		}
		return key, nil
	}
	return func(a, b []byte) int {
		mu.Lock()
		defer mu.Unlock()
		x, xerr := format(a)
		y, yerr := format(b)
		if xerr != nil || yerr != nil {
			return nbtree.CompareKeys(a, b)
		}
		return nbtree.CompareKeys(x, y)
	}
}

// recordOrderError refuses to compare records with an attribute that has no order.
func (ctx *Context) recordOrderError(t catalog.Type) error {
	if t.Class != catalog.ClassComposite {
		return nil
	}
	s := ctx.rowState(&t)
	if s == nil {
		return unresolvedType(t.Name)
	}
	d := s.seen.Load()
	d.checkOrder.Do(func() {
		for i := range d.cols {
			c := &d.cols[i]
			if c.Dropped {
				continue
			}
			if d.noOrder = ctx.recordOrderError(c.Type); d.noOrder == nil && !comparableType(c.Type, false) {
				d.noOrder = &ExecError{Code: "42883", Message: "could not identify a comparison function for type " +
					functionCatalog(ctx).FormatTypeBE(recordTypeOID(functionCatalog(ctx), c.Type))}
			}
			if d.noOrder != nil {
				return
			}
		}
	})
	return d.noOrder
}
