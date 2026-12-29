package executor

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/partition"
)

// partitionError turns an error of package partition into one a client sees.
func partitionError(err error) error {
	var pe *partition.Error
	if errors.As(err, &pe) {
		return &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint, Pos: pe.Pos}
	}
	return err
}

// describePartitions is partition.Describe for the executor.
func describePartitions(ctx *Context, parent *catalog.Table) (*partition.Desc, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, partitionError(partition.KeyError(parent))
	}
	d, err := partition.Describe(ctx, im, parent)
	return d, partitionError(err)
}

// transformPartitionBound (parse_utilcmd.c) evaluates the bound of a new
// partition.
func transformPartitionBound(ctx *Context, parent *catalog.Table, key *partition.Key, poc *parser.PartitionOfClause) (*partition.Bound, error) {
	invalid := func(format string, args ...any) error {
		return &ExecError{Code: "42P16", Message: fmt.Sprintf(format, args...)}
	}
	if poc.Default {
		if key.Strategy == partition.Hash {
			return nil, invalid("a hash-partitioned table may not have a default partition")
		}
		return &partition.Bound{Default: true}, nil
	}
	strategy := partition.Range
	switch {
	case poc.IsHash:
		strategy = partition.Hash
	case len(poc.InValues) > 0:
		strategy = partition.List
	}
	if strategy != key.Strategy {
		return nil, &ExecError{Code: "42P16", Pos: poc.Pos(), Message: fmt.Sprintf("invalid bound specification for a %s partition", key.Strategy)}
	}
	b := &partition.Bound{}
	switch strategy {
	case partition.Hash:
		if poc.Modulus <= 0 {
			return nil, invalid("modulus for hash partition must be an integer value greater than zero")
		}
		if poc.Remainder < 0 || poc.Remainder >= poc.Modulus {
			return nil, invalid("remainder for hash partition must be less than modulus")
		}
		b.Modulus, b.Remainder, b.Pos = poc.Modulus, poc.Remainder, poc.Pos()
		return b, nil
	case partition.List:
		for _, e := range poc.InValues {
			v, err := evalPartitionBoundValue(ctx, parent, key, 0, e)
			if err != nil {
				return nil, err
			}
			// Equal by type but not by text, as 1.0 and 1.00, stay both.
			if slices.ContainsFunc(b.Values, func(o partition.Value) bool { return o.Kind == v.Kind && o.Text == v.Text }) {
				continue
			}
			b.Values = append(b.Values, v)
			b.ValuePos = append(b.ValuePos, e.Pos())
		}
		return b, nil
	}
	if len(poc.FromValues) != len(key.Cols) {
		return nil, invalid("FROM must specify exactly one value per partitioning column")
	}
	if len(poc.ToValues) != len(key.Cols) {
		return nil, invalid("TO must specify exactly one value per partitioning column")
	}
	var err error
	if b.Lower, b.LowerPos, err = evalPartitionRangeBound(ctx, parent, key, poc.FromValues); err != nil {
		return nil, err
	}
	b.Upper, b.UpperPos, err = evalPartitionRangeBound(ctx, parent, key, poc.ToValues)
	return b, err
}

// evalPartitionRangeBound is transformPartitionRangeBounds.
func evalPartitionRangeBound(ctx *Context, parent *catalog.Table, key *partition.Key, exprs []parser.Expr) (vals []partition.Value, pos []int, err error) {
	for i, e := range exprs {
		var v partition.Value
		if kw, ok := e.(*parser.PartitionRangeBoundKeyword); ok {
			v.Kind = partition.MinValue
			if kw.IsMax {
				v.Kind = partition.MaxValue
			}
		} else if v, err = evalPartitionBoundValue(ctx, parent, key, i, e); err != nil {
			return nil, nil, err
		} else if v.Kind == partition.Null {
			return nil, nil, &ExecError{Code: "42P17", Message: "cannot specify NULL in range bound"}
		}
		vals = append(vals, v)
		pos = append(pos, e.Pos())
	}
	return vals, pos, checkInfiniteBounds(vals, pos)
}

// checkInfiniteBounds is validateInfiniteBounds.
func checkInfiniteBounds(vals []partition.Value, pos []int) error {
	for i := 1; i < len(vals); i++ {
		if prev := vals[i-1].Kind; prev != partition.Finite && vals[i].Kind != prev {
			kw := "MINVALUE"
			if prev == partition.MaxValue {
				kw = "MAXVALUE"
			}
			return &ExecError{Code: "42804", Pos: pos[i], Message: fmt.Sprintf("every bound following %s must also be %s", kw, kw)}
		}
	}
	return nil
}

// evalPartitionBoundValue is transformPartitionBoundValue.
func evalPartitionBoundValue(ctx *Context, parent *catalog.Table, key *partition.Key, i int, e parser.Expr) (partition.Value, error) {
	fail := func(err error) (partition.Value, error) { return partition.Value{}, err }
	if err := validatePartBoundExpr(e, e.Pos(), parent); err != nil {
		return fail(err)
	}
	r, err := optimizer.ResolveColumnDefault(e, ctxPlanCatalog(ctx))
	if err != nil {
		return fail(err)
	}
	typ := key.Cols[i].Type
	_, untyped := e.(*parser.StringConst)
	if sc, ok := e.(*parser.StringConst); ok && sc.BitString {
		untyped = false
		if n := typ.Name; typ.IsArray || n != "bit" && n != "varbit" && n != "bit varying" {
			return fail(partitionBoundCastError(key, i, optimizer.ExprLocation(e)))
		}
	} else if src, ok := optimizer.ExprResultType(r); ok && !untyped && !partitionBoundCoercible(ctx, src, typ) {
		return fail(partitionBoundCastError(key, i, optimizer.ExprLocation(e)))
	}
	d, err := evalExpr(r, nil, ctx)
	if err != nil {
		return fail(err)
	}
	if d, err = partitionConst(ctx, typ, d, e.Pos()); err != nil {
		return fail(err)
	}
	return partitionBoundValue(ctx, key, i, d)
}

func partitionBoundCastError(key *partition.Key, i, pos int) error {
	return &ExecError{Code: "42804", Pos: pos, Message: fmt.Sprintf("specified value cannot be cast to type %s for column \"%s\"",
		partitionTypeName(key.Cols[i].Type), key.Cols[i].Name)}
}

func partitionTypeName(t catalog.Type) string {
	n := pgFormatTypeName(t.Name)
	if t.IsArray {
		n += "[]"
	}
	return n
}

// partitionBoundCoercible reports whether src has an assignment cast to dst
// (can_coerce_type, parse_coerce.c). A type it does not know passes; the
// conversion of the value then decides.
func partitionBoundCoercible(ctx *Context, src, dst catalog.Type) bool {
	c := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
	s, d := c.TypeOID(src), c.TypeOID(dst)
	if s >= catalog.FirstUserOID && d != 0 || d >= catalog.FirstUserOID && s != 0 {
		if im, ok := underlyingInMemory(ctx.Catalog); ok {
			if cast := im.CastByTypes(src.Name, dst.Name, ctx.CurrentDatabaseOid); cast != nil {
				return cast.Context != "e"
			}
		}
		return c.CanCoerceType([]uint32{s}, []uint32{d}, parsefunc.CoerceAssignment)
	}
	if n, ok := strings.CutSuffix(src.Name, "[]"); ok {
		src.Name, src.IsArray = n, true
	}
	if src.IsArray != dst.IsArray {
		return !src.IsArray && src.Name == "unknown" || src.IsArray && isTextLikeColumnType(dst.Name)
	}
	if strings.EqualFold(src.Name, dst.Name) || strings.EqualFold(src.Name, "unknown") {
		return true
	}
	from, to := catalog.TypeNameToOID(src.Name), catalog.TypeNameToOID(dst.Name)
	builtin := func(name string, oid uint32) bool { return oid != catalog.OIDText || strings.EqualFold(name, "text") }
	if from == to || !src.IsArray && isTextLikeColumnType(dst.Name) {
		return true
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if c := im.CastByTypes(src.Name, dst.Name, ctx.CurrentDatabaseOid); c != nil {
			return c.Context != "e"
		}
	}
	if !builtin(src.Name, from) || !builtin(dst.Name, to) {
		return builtin(src.Name, from) == builtin(dst.Name, to) && !src.IsArray
	}
	return catalog.BuiltinCastContext(from, to) != 'e'
}

// partitionConst coerces a value to the type of the key and gives it the form
// it has in a column of that type.
func partitionConst(ctx *Context, typ catalog.Type, d Datum, pos int) (Datum, error) {
	if d.IsNull() {
		return d, nil
	}
	cols := []catalog.Column{{Name: "", Type: typ}}
	if d.Kind == KindString && !isTextLikeColumnType(typ.Name) {
		in, err := typedFieldInput(ctx, typ, d.StringValue(), pos)
		if err != nil {
			return d, err
		}
		d = in
	}
	row := Row{d}
	if err := coerceRowForConstraintChecks(cols, row, func(int) bool { return true }, ctx, pos); err != nil {
		return d, err
	}
	d = row[0]
	if typ.IsArray {
		return d, nil
	}
	if name := typ.Name; isTextLikeColumnType(name) || name == "bit" || name == "varbit" || name == "bit varying" || name == "jsonb" {
		s, err := coerceTextLikeDatum(typ, d)
		return NewStringDatum(s), err
	}
	return d, nil
}

// The old binary wrote an expression it did not know as the Go struct of its
// node: &{<pos> <number>}, &{<pos> <type> <text>}, or for an interval
// &{<pos> <text> <seven fields>}.
var (
	oldBoundNode     = regexp.MustCompile(`&\{\d+ (.*?)\}(, |\))`)
	oldBoundNumber   = regexp.MustCompile(`^-?[0-9.]+([eE][-+]?[0-9]+)?$`)
	oldBoundInterval = regexp.MustCompile(`^(.*) (?:true|false) (?:true|false) \d+ (?:true|false) \d+ \d+ \d+$`)
	oldBoundTyped    = regexp.MustCompile(`^([a-z_0-9]+) (.*)$`)
)

// repairOldBound turns the nodes in an old bound into literals.
func repairOldBound(text string) (string, error) {
	var bad error
	text = oldBoundNode.ReplaceAllStringFunc(text, func(node string) string {
		m := oldBoundNode.FindStringSubmatch(node)
		body, end := m[1], m[2]
		if oldBoundNumber.MatchString(body) {
			return body + end
		}
		if iv := oldBoundInterval.FindStringSubmatch(body); iv != nil {
			return quoteLiteral(iv[1]) + end
		}
		if t := oldBoundTyped.FindStringSubmatch(body); t != nil && !strings.Contains(body, "0x") {
			if catalog.TypeNameToOID(t[1]) != catalog.OIDText || t[1] == "text" {
				return quoteLiteral(t[2]) + end
			}
		}
		bad = fmt.Errorf("its value was not stored: %s", strings.TrimSuffix(node, end))
		return node
	})
	return text, bad
}

// readPartitionBound reads pg_class.relpartbound.
func readPartitionBound(env partition.Env, im *catalog.InMemory, parent *catalog.Table, key *partition.Key, stored *catalog.PartitionBound) (*partition.Bound, error) {
	if partition.NewForm(stored) {
		return readPartitionBoundNode(partitionEnv(env, im), im, parent, key, stored.Text())
	}
	text, err := repairOldBound(stored.Text())
	if err != nil {
		return nil, err
	}
	stmts, err := parser.Parse("CREATE TABLE c PARTITION OF p " + text)
	if err != nil {
		if strings.Contains(text, "()") || strings.Contains(text, "(, ") || strings.Contains(text, ", )") || strings.Contains(text, ", , ") {
			return nil, fmt.Errorf("a value was not stored: %s", text)
		}
		return nil, fmt.Errorf("%s: %v", text, err)
	}
	ct, ok := stmts[0].(*parser.CreateTableStmt)
	if !ok || ct.PartitionOf == nil {
		return nil, errors.New(text)
	}
	poc := ct.PartitionOf
	b := &partition.Bound{Default: poc.Default, Modulus: poc.Modulus, Remainder: poc.Remainder}
	bad := fmt.Errorf("it does not fit the partition key: %s", text)
	ctx := partitionEnv(env, im)
	read := func(i int, e parser.Expr) (partition.Value, error) {
		if kw, ok := e.(*parser.PartitionRangeBoundKeyword); ok {
			if kw.IsMax {
				return partition.Value{Kind: partition.MaxValue}, nil
			}
			return partition.Value{Kind: partition.MinValue}, nil
		}
		s, null, ok := boundLiteralText(e)
		if !ok || null && key.Strategy != partition.List {
			return partition.Value{}, bad
		}
		if null {
			return partition.Value{Kind: partition.Null}, nil
		}
		d, err := partitionConst(ctx, key.Cols[i].Type, NewStringDatum(s), 0)
		if err != nil {
			return partition.Value{}, err
		}
		return partitionBoundValue(ctx, key, i, d)
	}
	switch {
	case b.Default:
		if key.Strategy == partition.Hash {
			return nil, bad
		}
	case key.Strategy == partition.Hash:
		if !poc.IsHash || b.Modulus <= 0 || b.Remainder < 0 || b.Remainder >= b.Modulus {
			return nil, bad
		}
	case key.Strategy == partition.List:
		if len(poc.InValues) == 0 {
			return nil, bad
		}
		for _, e := range poc.InValues {
			v, err := read(0, e)
			if err != nil {
				return nil, err
			}
			b.Values = append(b.Values, v)
		}
	default:
		if len(poc.FromValues) != len(key.Cols) || len(poc.ToValues) != len(key.Cols) {
			return nil, bad
		}
		for i := range key.Cols {
			lo, err := read(i, poc.FromValues[i])
			if err != nil {
				return nil, err
			}
			up, err := read(i, poc.ToValues[i])
			if err != nil {
				return nil, err
			}
			b.Lower, b.Upper = append(b.Lower, lo), append(b.Upper, up)
		}
		// The old binary did not check this, and what follows an infinite
		// value was compared.
		if checkInfiniteBounds(b.Lower, make([]int, len(b.Lower))) != nil || checkInfiniteBounds(b.Upper, make([]int, len(b.Upper))) != nil {
			for _, vals := range [][]partition.Value{b.Lower, b.Upper} {
				for i := 1; i < len(vals); i++ {
					if vals[i-1].Kind != partition.Finite {
						vals[i] = partition.Value{Kind: vals[i-1].Kind}
					}
				}
			}
		}
	}
	return b, nil
}

// boundLiteralText is the value of a literal in a stored bound.
func boundLiteralText(e parser.Expr) (text string, null, ok bool) {
	switch v := e.(type) {
	case *parser.IntegerConst:
		return strconv.FormatInt(v.Value, 10), false, true
	case *parser.NumericConst:
		return v.Value, false, true
	case *parser.StringConst:
		return v.Value, false, true
	case *parser.BooleanConst:
		return strconv.FormatBool(v.Value), false, true
	case *parser.NullConst:
		return "", true, true
	case *parser.UnaryOp:
		if s, _, ok := boundLiteralText(v.Operand); ok && v.Op == parser.OpUnaryNeg {
			return "-" + s, false, true
		}
	}
	return "", false, false
}

// catalogPartitionBound is the catalog's entry of an evaluated bound.
func catalogPartitionBound(key *partition.Key, b *partition.Bound, child string) catalog.PartitionBound {
	pb := catalog.PartitionBound{
		ChildName: child,
		IsDefault: b.Default,
		IsHash:    key.Strategy == partition.Hash,
		Modulus:   b.Modulus, Remainder: b.Remainder,
		Stored: key.Format(b),
	}
	for _, v := range b.Values {
		text := v.Text
		if v.Kind == partition.Null {
			text = "null"
		}
		pb.InValues = append(pb.InValues, text)
		pb.InValueLiterals = append(pb.InValueLiterals, key.Cols[0].FormatValue(v))
	}
	tuple := func(vals []partition.Value) (texts, literals []string, unbounded, isMax []bool) {
		for i, v := range vals {
			text := v.Text
			if v.Kind != partition.Finite {
				text = key.Cols[i].FormatValue(v)
			}
			texts = append(texts, text)
			literals = append(literals, key.Cols[i].FormatValue(v))
			unbounded = append(unbounded, v.Kind != partition.Finite)
			isMax = append(isMax, v.Kind == partition.MaxValue)
		}
		return texts, literals, unbounded, isMax
	}
	pb.FromValues, pb.FromValueLiterals, pb.FromUnbounded, pb.FromUnboundMax = tuple(b.Lower)
	pb.ToValues, pb.ToValueLiterals, pb.ToUnbounded, pb.ToUnboundMax = tuple(b.Upper)
	if len(pb.FromValues) > 0 {
		pb.From, pb.To = pb.FromValues[0], pb.ToValues[0]
	}
	return pb
}

// newPartitionBound evaluates and checks the bound of a partition to be created
// or attached (transformPartitionBound and check_new_partition_bound).
func newPartitionBound(ctx *Context, parent *catalog.Table, child string, poc *parser.PartitionOfClause) (*partition.Desc, *partition.Bound, error) {
	d, err := describePartitions(ctx, parent)
	if err != nil {
		return nil, nil, err
	}
	b, err := transformPartitionBound(ctx, parent, d.Key, poc)
	if err != nil {
		return nil, nil, err
	}
	return d, b, partitionError(partition.CheckNewBound(ctx, d, child, b))
}
