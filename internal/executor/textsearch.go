package executor

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/tsearch"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Text search: internal/tsearch does the work, this file knows the catalog. A tsvector is a
// string Datum with the text that tsvectorout writes.

// tsError gives an error of internal/tsearch a position in the statement.
func tsError(err error, pos int) error {
	var e *tsearch.Error
	if errors.As(err, &e) {
		return &ExecError{Code: e.Code, Message: e.Message, Detail: e.Detail, Pos: pos}
	}
	return err
}

// tsvectorIn is tsvectorin.
func tsvectorIn(s string, pos int) (Datum, error) {
	v, err := tsearch.ParseVector(s)
	if err != nil {
		return NullDatum, tsError(err, pos)
	}
	return NewStringDatum(v.String()), nil
}

// textSearchConfig is lookup_ts_config_cache.
func (ctx *Context) textSearchConfig(oid uint32) (*tsearch.Config, error) {
	if c, ok := ctx.tsConfigs[oid]; ok {
		return c, nil
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, &ExecError{Code: "XX000", Message: "text search needs a catalog"}
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	all := im.TSConfigs(db)
	i := slices.IndexFunc(all, func(c *catalog.UserTSConfig) bool { return c.OID == oid })
	if i < 0 {
		return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for text search configuration %d", oid)}
	}
	config, dicts := &tsearch.Config{Dictionaries: map[int][]tsearch.Dictionary{}}, map[uint32]tsearch.Dictionary{}
	for _, m := range all[i].Mappings {
		token, _ := catalog.TSTokenTypeID(m.TokenType)
		for _, d := range m.DictOIDs {
			if dicts[d] == nil {
				dict, err := textSearchDictionary(im, db, d)
				if err != nil {
					return nil, err
				}
				dicts[d] = dict
			}
			config.Dictionaries[token] = append(config.Dictionaries[token], dicts[d])
		}
	}
	if ctx.tsConfigs == nil {
		ctx.tsConfigs = map[uint32]*tsearch.Config{}
	}
	ctx.tsConfigs[oid] = config
	return config, nil
}

// textSearchDictionary is lookup_ts_dictionary_cache.
func textSearchDictionary(im *catalog.InMemory, db, oid uint32) (tsearch.Dictionary, error) {
	for _, d := range im.TSDicts(db) {
		if d.OID != oid {
			continue
		}
		tmpl, _ := im.TSTemplateBehaviour(d.Template, db)
		dict, err := tsearch.NewDictionary(tmpl.Name, tsOptions(catalog.DeserializeTSDictOptions(d.InitOption)))
		return dict, tsError(err, 0)
	}
	return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for text search dictionary %d", oid)}
}

// defaultTextSearchConfig is getTSCurrentConfig.
func defaultTextSearchConfig(ctx *Context) (uint32, error) {
	name := ""
	if ctx.GetSetting != nil {
		name, _ = ctx.GetSetting("default_text_search_config")
	}
	d, err := textSearchIn(ctx, "regconfig", name, 0)
	if err != nil {
		return 0, err
	}
	return uint32(d.Int), nil
}

// CheckTextSearchConfig is check_default_text_search_config: it gives the setting with its
// schema, so that a later search_path does not change what it means.
func CheckTextSearchConfig(ctx *Context, value string) (string, error) {
	d, err := textSearchIn(ctx, "regconfig", value, 0)
	if err != nil {
		return "", &misc.ValidationError{Msg: fmt.Sprintf("invalid value for parameter \"default_text_search_config\": \"%s\"", value)}
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	for _, o := range textSearchObjects(im, "regconfig", catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if o.oid == uint32(d.Int) {
			return quoteQualifiedIdentifier(im.SchemaNameForOID(o.schema), o.name), nil
		}
	}
	return value, nil
}

// textArrayArg reads a text[] argument. nullError is the error for a null element; without
// it they are left out.
func textArrayArg(d Datum, nullError string) ([]string, error) {
	out := []string{}
	for _, e := range parseTextArrayElems(d.StringValue()) {
		if !e.Quoted && strings.EqualFold(e.Text, "NULL") {
			if nullError != "" {
				return nil, &ExecError{Code: "22004", Message: nullError}
			}
			continue
		}
		out = append(out, e.Text)
	}
	return out, nil
}

// evalTextSearchFunc calls a function of text search. They are all strict.
func evalTextSearchFunc(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args, null := make([]Datum, len(x.Args)), false
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		args[i], null = d, null || d.IsNull()
	}
	if null {
		return NullDatum, nil
	}
	if isTextSearchQueryFunc(name) {
		return callTextSearchQueryFunc(ctx, name, x, args)
	}
	if name == "ts_lexize" {
		return tsLexize(ctx, args, x)
	}
	if name == "to_tsvector" {
		if t := optimizer.ExprType(x.Args[len(args)-1]); t.Name == "json" || t.Name == "jsonb" {
			return NullDatum, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "to_tsvector of " + t.Name + " is not supported"}
		}
		return evalToTSVector(args, x, ctx)
	}
	result := func(v tsearch.Vector, err error) (Datum, error) {
		if err != nil {
			return NullDatum, tsError(err, 0)
		}
		return NewStringDatum(v.String()), nil
	}
	if name == "array_to_tsvector" {
		words, err := textArrayArg(args[0], "lexeme array may not contain nulls")
		if err != nil {
			return NullDatum, err
		}
		return result(tsearch.VectorOf(words))
	}
	v, err := tsearch.ParseVector(args[0].StringValue())
	if err != nil {
		return NullDatum, tsError(err, x.Pos())
	}
	switch name {
	case "length":
		return NewIntDatum(int64(len(v))), nil
	case "strip":
		return result(v.Strip(), nil)
	case "tsvector_to_array":
		words := make([]string, len(v))
		for i, l := range v {
			words[i] = l.Word
		}
		return NewStringDatum(formatTextArray(words)), nil
	case "tsvector_concat":
		w, err := tsearch.ParseVector(args[1].StringValue())
		if err != nil {
			return NullDatum, tsError(err, x.Pos())
		}
		return result(v.Concat(w))
	case "setweight":
		var only []string
		if len(args) == 3 {
			if only, err = textArrayArg(args[2], ""); err != nil {
				return NullDatum, err
			}
		}
		return result(v.SetWeight(firstByte(args[1].StringValue()), only))
	case "ts_delete":
		words := []string{args[1].StringValue()}
		if t := optimizer.ExprType(x.Args[1]); t.IsArray || strings.HasSuffix(t.Name, "[]") || isBareStringLit(x.Args[1]) {
			if words, err = textArrayArg(args[1], ""); err != nil {
				return NullDatum, err
			}
		}
		return result(v.Delete(words), nil)
	default: // ts_filter
		letters, err := textArrayArg(args[1], "weight array may not contain nulls")
		if err != nil {
			return NullDatum, err
		}
		weights := make([]byte, len(letters))
		for i, l := range letters {
			weights[i] = firstByte(l)
		}
		return result(v.Filter(weights))
	}
}

func tsLexize(ctx *Context, args []Datum, x *optimizer.FuncCall) (Datum, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return NullDatum, &ExecError{Code: "XX000", Message: "text search needs a catalog"}
	}
	oid := args[0]
	if oid.Kind != KindInt { // an unknown literal
		var err error
		if oid, err = textSearchIn(ctx, "regdictionary", oid.StringValue(), x.Args[0].Pos()); err != nil {
			return NullDatum, err
		}
	}
	dict, err := textSearchDictionary(im, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), uint32(oid.Int))
	if err != nil {
		return NullDatum, err
	}
	words, known := dict.Lexize(args[1].StringValue())
	if !known {
		return NullDatum, nil
	}
	return NewStringDatum(formatTextArray(words)), nil
}

// firstByte is a value of type "char".
func firstByte(s string) byte {
	if s == "" {
		return 0
	}
	return s[0]
}

// textSearchConfigArg is the configuration that the first argument names, or the default.
func (ctx *Context) textSearchConfigArg(given bool, x *optimizer.FuncCall, args []Datum) (*tsearch.Config, error) {
	if !given {
		oid, err := defaultTextSearchConfig(ctx)
		if err != nil {
			return nil, err
		}
		return ctx.textSearchConfig(oid)
	}
	if args[0].Kind != KindInt { // a literal, whose type the call decides
		d, err := textSearchIn(ctx, "regconfig", args[0].StringValue(), x.Args[0].Pos())
		if err != nil {
			return nil, err
		}
		args[0] = d
	}
	return ctx.textSearchConfig(uint32(args[0].Int))
}

func evalToTSVector(args []Datum, x *optimizer.FuncCall, ctx *Context) (Datum, error) {
	config, err := ctx.textSearchConfigArg(len(args) == 2, x, args)
	if err != nil {
		return NullDatum, err
	}
	last := len(args) - 1
	v, err := config.ToVector(bpcharArgAsText(x.Args[last], args[last].StringValue()))
	if err != nil {
		return NullDatum, tsError(err, 0)
	}
	return NewStringDatum(v.String()), nil
}
