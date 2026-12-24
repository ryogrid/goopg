package executor

import (
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/tsearch"
)

// A tsquery is a string Datum with the text that tsqueryout writes.

func tsNotice(ctx *Context) tsearch.Notice {
	return func(msg string) {
		if ctx != nil {
			ctx.AddNotice(msg)
		}
	}
}

// tsqueryIn is tsqueryin.
func tsqueryIn(ctx *Context, s string, pos int) (Datum, error) {
	q, err := tsearch.ParseQuery(s, tsNotice(ctx))
	if err != nil {
		return NullDatum, tsError(err, pos)
	}
	return NewStringDatum(q.String()), nil
}

func isTextSearchQueryFunc(name string) bool {
	switch name {
	case "to_tsquery", "plainto_tsquery", "phraseto_tsquery", "websearch_to_tsquery",
		"tsquery_and", "tsquery_or", "tsquery_not", "tsquery_phrase", "numnode", "querytree",
		"tsq_mcontains", "tsq_mcontained", "ts_match_vq", "ts_match_qv", "ts_match_tq", "ts_match_tt",
		"tsquery_lt", "tsquery_le", "tsquery_eq", "tsquery_ne", "tsquery_ge", "tsquery_gt", "tsquery_cmp",
		"tsvector_lt", "tsvector_le", "tsvector_eq", "tsvector_ne", "tsvector_ge", "tsvector_gt", "tsvector_cmp":
		return true
	}
	return false
}

// callTextSearchQueryFunc calls a function that isTextSearchQueryFunc knows. No argument is
// NULL.
func callTextSearchQueryFunc(ctx *Context, name string, x *optimizer.FuncCall, args []Datum) (Datum, error) {
	var failed error
	query := func(i int) *tsearch.Query {
		var notice tsearch.Notice
		if isBareStringLit(x.Args[i]) {
			notice = tsNotice(ctx)
		}
		q, err := tsearch.ParseQuery(args[i].StringValue(), notice)
		if err != nil && failed == nil {
			failed = tsError(err, x.Args[i].Pos())
		}
		return q
	}
	vector := func(i int) tsearch.Vector {
		v, err := tsearch.ParseVector(args[i].StringValue())
		if err != nil && failed == nil {
			failed = tsError(err, x.Args[i].Pos())
		}
		return v
	}
	config := func(given bool) *tsearch.Config {
		c, err := ctx.textSearchConfigArg(given, x, args)
		if err != nil && failed == nil {
			failed = err
		}
		return c
	}
	text := func(i int) string { return bpcharArgAsText(x.Args[i], args[i].StringValue()) }
	result := func(d Datum) (Datum, error) {
		if failed != nil {
			return NullDatum, failed
		}
		return d, nil
	}
	match := func(v tsearch.Vector, q *tsearch.Query) (Datum, error) { return result(NewBoolDatum(v.Match(q))) }
	switch name {
	case "to_tsquery", "plainto_tsquery", "phraseto_tsquery", "websearch_to_tsquery":
		c := config(len(args) == 2)
		if failed != nil {
			return NullDatum, failed
		}
		q, err := c.ToQuery(name, text(len(args)-1), tsNotice(ctx))
		if err != nil {
			return NullDatum, tsError(err, 0)
		}
		return NewStringDatum(q.String()), nil
	case "tsquery_and", "tsquery_or", "tsquery_phrase":
		op, distance := tsearch.OpAnd, 0
		switch name {
		case "tsquery_or":
			op = tsearch.OpOr
		case "tsquery_phrase":
			op, distance = tsearch.OpPhrase, 1
			if len(args) == 3 {
				distance = int(args[2].Int)
			}
		}
		l, r := query(0), query(1)
		if failed != nil {
			return NullDatum, failed
		}
		q, err := tsearch.Join(op, l, r, distance)
		if err != nil {
			return NullDatum, tsError(err, 0)
		}
		return NewStringDatum(q.String()), nil
	case "tsquery_not":
		return result(NewStringDatum(query(0).Not().String()))
	case "numnode":
		return result(NewIntDatum(int64(query(0).Nodes())))
	case "querytree":
		return result(NewStringDatum(query(0).Tree()))
	case "tsq_mcontains":
		return result(NewBoolDatum(query(0).Contains(query(1))))
	case "tsq_mcontained":
		return result(NewBoolDatum(query(1).Contains(query(0))))
	case "ts_match_vq":
		return match(vector(0), query(1))
	case "ts_match_qv":
		return match(vector(1), query(0))
	case "ts_match_tq", "ts_match_tt":
		c := config(false)
		if failed != nil {
			return NullDatum, failed
		}
		v, err := c.ToVector(text(0))
		if err != nil {
			return NullDatum, tsError(err, 0)
		}
		if name == "ts_match_tq" {
			return match(v, query(1))
		}
		q, err := c.ToQuery("plainto_tsquery", text(1), tsNotice(ctx))
		if err != nil {
			return NullDatum, tsError(err, 0)
		}
		return match(v, q)
	}
	var c int
	if name[:len("tsquery")] == "tsquery" {
		c = query(0).Compare(query(1))
		name = name[len("tsquery_"):]
	} else {
		c = vector(0).Compare(vector(1))
		name = name[len("tsvector_"):]
	}
	switch name {
	case "lt":
		return result(NewBoolDatum(c < 0))
	case "le":
		return result(NewBoolDatum(c <= 0))
	case "eq":
		return result(NewBoolDatum(c == 0))
	case "ne":
		return result(NewBoolDatum(c != 0))
	case "ge":
		return result(NewBoolDatum(c >= 0))
	case "gt":
		return result(NewBoolDatum(c > 0))
	}
	return result(NewIntDatum(int64(c)))
}
