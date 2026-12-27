package executor

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/regex"
	"github.com/goopg/goopg/internal/utils/adt/similarto"
)

// The regular expression functions of regexp.c, and replace_text_regexp of
// varlena.c.

type regexKey struct {
	collation string
	pattern   string
	flags     int
}

// regexCache keeps compiled expressions, as RE_compile_and_cache does, but for
// all sessions and the workers of a parallel query together. Readers take no
// lock: a new expression makes a new map.
var regexCache struct {
	m    atomic.Pointer[map[regexKey]*regex.Regex]
	lock sync.Mutex
	size int // sum of the sizes in the map
}

const (
	regexCacheEntries = 256
	regexCacheSize    = 64 << 20
)

func compileRegex(ctx *Context, collation, pattern string, flags int) (*regex.Regex, error) {
	key := regexKey{collation, pattern, flags}
	c := &regexCache
	if m := c.m.Load(); m != nil {
		if re := (*m)[key]; re != nil {
			return re, nil
		}
	}
	ctype, err := regexCtype(collation)
	if err != nil {
		return nil, err
	}
	re, err := regex.Compile(pattern, flags, ctype, regexInterrupt(ctx))
	if err != nil {
		return nil, regexError(err, "invalid regular expression")
	}
	key.pattern = strings.Clone(pattern) // it can stand in memory of the query

	c.lock.Lock()
	defer c.lock.Unlock()
	next := make(map[regexKey]*regex.Regex, regexCacheEntries)
	c.size = re.Size()
	if m := c.m.Load(); m != nil {
		drop := len(*m) >= regexCacheEntries
		for k, old := range *m {
			// Half of a full map goes, chosen by chance: which entry was used
			// last is not known.
			if drop && rand.IntN(2) == 0 || k == key || c.size+old.Size() > regexCacheSize {
				continue
			}
			next[k] = old
			c.size += old.Size()
		}
	}
	next[key] = re
	c.m.Store(&next)
	return re, nil
}

// regexInterrupt is what the engine asks for a cancel of the query.
func regexInterrupt(ctx *Context) regex.Interrupter {
	if ctx == nil || ctx.Ctx == nil {
		return nil
	}
	return ctx.Ctx
}

func regexError(err error, what string) error {
	if !regex.IsRegexError(err) {
		return statementCanceled(err)
	}
	return &ExecError{Code: "2201B", Message: what + ": " + err.Error()}
}

func regexMatches(ctx *Context, collation, pattern, s string, flags int) (bool, error) {
	re, err := compileRegex(ctx, collation, pattern, flags|regex.NoSub)
	if err != nil {
		return false, err
	}
	ok, err := re.MatchString(s, regexInterrupt(ctx))
	if err != nil {
		return false, regexError(err, "regular expression failed")
	}
	return ok, nil
}

func regexExec(ctx *Context, re *regex.Regex, t *regex.Text, start int, pmatch []regex.Span) (bool, error) {
	ok, err := re.Exec(t, start, pmatch, regexInterrupt(ctx))
	if err != nil {
		return false, regexError(err, "regular expression failed")
	}
	return ok, nil
}

// regexOptions is parse_re_flags: the options argument of the regexp functions.
func regexOptions(opts string) (flags int, global bool, err error) {
	flags = regex.Advanced
	for i := 0; i < len(opts); i++ {
		switch opts[i] {
		case 'g':
			global = true
		case 'b': // BREs (but why???)
			flags &^= regex.Advanced | regex.Extended | regex.Quote
		case 'c': // case sensitive
			flags &^= regex.ICase
		case 'e': // plain EREs; the C code makes BREs of them, as Extended is a part of Advanced
			flags &^= regex.Advanced | regex.Quote
		case 'i': // case insensitive
			flags |= regex.ICase
		case 'm', 'n': // \n affects ^ $ . [^
			flags |= regex.Newline
		case 'p': // ~Perl, \n affects . [^
			flags |= regex.NLStop
			flags &^= regex.NLAnch
		case 'q': // literal string
			flags |= regex.Quote
			flags &^= regex.Advanced
		case 's': // single line, \n ordinary
			flags &^= regex.Newline
		case 't': // tight syntax
			flags &^= regex.Expanded
		case 'w': // weird, \n affects ^ $ only
			flags &^= regex.NLStop
			flags |= regex.NLAnch
		case 'x': // expanded syntax
			flags |= regex.Expanded
		default:
			return 0, false, badRegexOption(opts[i:])
		}
	}
	return flags, global, nil
}

func badRegexOption(opts string) *ExecError {
	_, n := utf8.DecodeRuneInString(opts)
	return &ExecError{Code: "22023", Message: `invalid regular expression option: "` + opts[:n] + `"`}
}

// regexMatchList is regexp_matches_ctx.
type regexMatchList struct {
	text  *regex.Text
	width int // spans per match: one per capture, or one for the whole match
	spans []regex.Span
	n     int
}

// findRegexMatches is setup_regexp_matches. ignoreDegenerate is for the split
// functions: it leaves out matches of nothing at the ends of the string and
// right after another match.
func findRegexMatches(ctx *Context, collation, s, pattern string, flags int, global bool, start int, subpatterns, ignoreDegenerate bool) (*regexMatchList, error) {
	if !subpatterns {
		flags |= regex.NoSub
	}
	re, err := compileRegex(ctx, collation, pattern, flags)
	if err != nil {
		return nil, err
	}
	l := &regexMatchList{text: regex.NewText(s), width: 1}
	subpatterns = subpatterns && re.NSub > 0
	pmatch := make([]regex.Span, 1)
	if subpatterns {
		l.width = re.NSub
		pmatch = make([]regex.Span, re.NSub+1)
	}
	prevEnd := 0
	for start <= l.text.Len() {
		ok, err := regexExec(ctx, re, l.text, start, pmatch)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		whole := pmatch[0]
		if !ignoreDegenerate || whole.So < l.text.Len() && whole.Eo > prevEnd {
			if subpatterns {
				l.spans = append(l.spans, pmatch[1:]...)
			} else {
				l.spans = append(l.spans, whole)
			}
			l.n++
		}
		prevEnd = whole.Eo
		if !global {
			break
		}
		// Advance the search position; an empty match must not be found again.
		start = prevEnd
		if whole.So == whole.Eo {
			start++
		}
	}
	return l, nil
}

// array is build_regexp_match_result.
func (l *regexMatchList) array(match int) Datum {
	elems := make([]string, l.width)
	nulls := make([]bool, l.width)
	for i, sp := range l.spans[match*l.width:][:l.width] {
		if nulls[i] = sp.So < 0 || sp.Eo < 0; !nulls[i] {
			elems[i] = l.text.Slice(sp.So, sp.Eo)
		}
	}
	return NewStringDatum(formatTextArrayWithNulls(elems, nulls))
}

// nth finds the match and the capture that regexp_instr and regexp_substr ask for.
func (l *regexMatchList) nth(n, subexpr int64) (regex.Span, bool) {
	if n > int64(l.n) || subexpr > int64(l.width) {
		return regex.Span{}, false
	}
	pos := (int(n) - 1) * l.width
	if subexpr > 0 {
		pos += int(subexpr) - 1
	}
	sp := l.spans[pos]
	return sp, sp.So >= 0 && sp.Eo >= 0
}

func regexpMatches(ctx *Context, collation, s, pattern, opts string) (*regexMatchList, error) {
	flags, global, err := regexOptions(opts)
	if err != nil {
		return nil, err
	}
	return findRegexMatches(ctx, collation, s, pattern, flags, global, 0, true, false)
}

// regexpSplit gives the parts for regexp_split_to_table and _to_array.
func regexpSplit(ctx *Context, collation, name, s, pattern, opts string) ([]string, error) {
	flags, err := regexOptionsNoGlobal(name, opts)
	if err != nil {
		return nil, err
	}
	l, err := findRegexMatches(ctx, collation, s, pattern, flags, true, 0, false, true)
	if err != nil {
		return nil, err
	}
	parts := make([]string, 0, l.n+1)
	pos := 0
	for _, sp := range l.spans {
		parts = append(parts, l.text.Slice(pos, sp.So))
		pos = sp.Eo
	}
	return append(parts, l.text.Slice(pos, l.text.Len())), nil
}

func regexOptionsNoGlobal(name, opts string) (int, error) {
	flags, global, err := regexOptions(opts)
	if err != nil {
		return 0, err
	}
	if global {
		e := &ExecError{Code: "22023", Message: name + `() does not support the "global" option`}
		if name == "regexp_match" {
			e.Hint = "Use the regexp_matches function instead."
		}
		return 0, e
	}
	return flags, nil
}

// regexpReplace is replace_text_regexp: it replaces the nth match from start on,
// or all if n is 0.
func regexpReplace(ctx *Context, collation, s, pattern, replacement string, flags, start int, n int64) (string, error) {
	// Captures cost time, so they are asked for only if the replacement has
	// a reference to one.
	hasEscape, hasRef := false, false
	for i := 0; i < len(replacement)-1; i++ {
		if replacement[i] == '\\' {
			i++
			hasEscape = true
			hasRef = hasRef || replacement[i] >= '1' && replacement[i] <= '9'
		}
	}
	var pmatch [10]regex.Span
	pm := pmatch[:]
	if !hasRef {
		flags |= regex.NoSub
		pm = pm[:1]
	}
	re, err := compileRegex(ctx, collation, pattern, flags)
	if err != nil {
		return "", err
	}
	text := regex.NewText(s)
	var out strings.Builder
	pos := 0
	for matches := int64(0); start <= text.Len(); {
		ok, err := regexExec(ctx, re, text, start, pm)
		if err != nil {
			return "", err
		}
		if !ok {
			break
		}
		matches++
		whole := pm[0]
		start = whole.Eo
		if whole.So == whole.Eo {
			start++
		}
		if n > 0 && matches != n {
			continue // not the target match: leave it unchanged
		}
		out.WriteString(text.Slice(pos, whole.So))
		if hasEscape {
			appendRegexReplacement(&out, replacement, text, pm)
		} else {
			out.WriteString(replacement)
		}
		pos = whole.Eo
		if n > 0 {
			break
		}
	}
	if pos == 0 && out.Len() == 0 {
		return s, nil
	}
	out.WriteString(text.Slice(pos, text.Len()))
	return out.String(), nil
}

// appendRegexReplacement is appendStringInfoRegexpSubstr: \1 to \9 and \& stand
// for parts of the match, \\ for a backslash; any other backslash is itself.
func appendRegexReplacement(out *strings.Builder, repl string, text *regex.Text, pmatch []regex.Span) {
	for {
		i := strings.IndexByte(repl, '\\')
		if i < 0 {
			out.WriteString(repl)
			return
		}
		out.WriteString(repl[:i])
		repl = repl[i+1:]
		ref := -1
		switch {
		case repl == "":
			out.WriteByte('\\')
			return
		case repl[0] >= '1' && repl[0] <= '9':
			ref = int(repl[0] - '0')
		case repl[0] == '&':
			ref = 0
		case repl[0] == '\\':
			out.WriteByte('\\')
		default:
			out.WriteByte('\\')
			continue
		}
		repl = repl[1:]
		if ref >= 0 && pmatch[ref].So >= 0 && pmatch[ref].Eo >= 0 {
			out.WriteString(text.Slice(pmatch[ref].So, pmatch[ref].Eo))
		}
	}
}

// regexSubstring is textregexsubstr: substring(text from pattern). If the
// pattern has captures, the first one is the result, also when it took no part
// in the match.
func regexSubstring(ctx *Context, collation, s, pattern string) (Datum, error) {
	re, err := compileRegex(ctx, collation, pattern, regex.Advanced)
	if err != nil {
		return NullDatum, err
	}
	var pmatch [2]regex.Span
	text := regex.NewText(s)
	ok, err := regexExec(ctx, re, text, 0, pmatch[:])
	if err != nil || !ok {
		return NullDatum, err
	}
	sp := pmatch[0]
	if re.NSub > 0 {
		sp = pmatch[1]
	}
	if sp.So < 0 || sp.Eo < 0 {
		return NullDatum, nil
	}
	return NewStringDatum(text.Slice(sp.So, sp.Eo)), nil
}

// similarToEscape is similar_escape_internal, with the escape given if there is one.
func similarToEscape(pattern string, escape ...string) (string, error) {
	esc := similarto.DefaultEscape
	if len(escape) > 0 {
		esc = escape[0]
	}
	out, err := similarto.Convert(pattern, esc)
	switch err {
	case similarto.ErrInvalidEscape:
		return "", &ExecError{Code: "22025", Message: err.Error(), Hint: "Escape string must be empty or one character."}
	case similarto.ErrTooManyQuoteSeparators:
		return "", &ExecError{Code: "2200C", Message: err.Error()}
	}
	return out, err
}

// evalRegexpFunc evaluates the regexp functions outside the target list and FROM.
// All of them are strict.
func evalRegexpFunc(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	var args [7]Datum
	n := len(x.Args)
	if n < 2 || n > len(args) {
		return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: fmt.Sprintf("function %s does not exist", name)}
	}
	collation, null := x.Collation, false
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		null = null || d.IsNull()
		args[i] = coerceBpcharArgDatum(a, d)
	}
	if null {
		return NullDatum, nil
	}
	s, pattern := args[0].StringValue(), args[1].StringValue()
	text := func(i int) string {
		if i < n {
			return args[i].StringValue()
		}
		return ""
	}
	// number reads an argument that is a number and checks its value.
	number := func(i int, param string, def, low, high int64) (int64, error) {
		if i >= n {
			return def, nil
		}
		if v := args[i].Int; v >= low && v <= high {
			return v, nil
		}
		return 0, &ExecError{Code: "22023", Message: fmt.Sprintf(`invalid value for parameter "%s": %d`, param, args[i].Int)}
	}
	const maxInt = 1<<31 - 1

	switch name {
	case "regexp_like":
		flags, err := regexOptionsNoGlobal(name, text(2))
		if err != nil {
			return NullDatum, err
		}
		ok, err := regexMatches(ctx, collation, pattern, s, flags)
		if err != nil {
			return NullDatum, err
		}
		return NewBoolDatum(ok), nil

	case "regexp_match", "regexp_matches":
		// regexp_matches comes here where only its first row is of use.
		if name == "regexp_match" {
			if _, err := regexOptionsNoGlobal(name, text(2)); err != nil {
				return NullDatum, err
			}
		}
		l, err := regexpMatches(ctx, collation, s, pattern, text(2))
		if err != nil || l.n == 0 {
			return NullDatum, err
		}
		return l.array(0), nil

	case "regexp_split_to_array":
		parts, err := regexpSplit(ctx, collation, name, s, pattern, text(2))
		if err != nil {
			return NullDatum, err
		}
		return NewStringDatum(formatTextArray(parts)), nil

	case "regexp_replace":
		if n < 3 {
			break
		}
		start, count, opts := int64(1), int64(1), ""
		var err error
		if n == 4 && args[3].Kind != KindInt {
			// The user probably meant the form with a start parameter.
			if opts = text(3); opts != "" && opts[0] >= '0' && opts[0] <= '9' {
				e := badRegexOption(opts)
				e.Hint = "If you meant to use regexp_replace() with a start parameter, cast the fourth argument to integer explicitly."
				return NullDatum, e
			}
		} else {
			if start, err = number(3, "start", 1, 1, maxInt); err != nil {
				return NullDatum, err
			}
			if count, err = number(4, "n", 1, 0, maxInt); err != nil {
				return NullDatum, err
			}
			opts = text(5)
		}
		flags, global, err := regexOptions(opts)
		if err != nil {
			return NullDatum, err
		}
		// If N was not given, the option "g" says whether to replace all.
		if n <= 4 && global {
			count = 0
		}
		out, err := regexpReplace(ctx, collation, s, pattern, args[2].StringValue(), flags, int(start-1), count)
		if err != nil {
			return NullDatum, err
		}
		return NewStringDatum(out), nil

	case "regexp_count", "regexp_instr", "regexp_substr":
		start, err := number(2, "start", 1, 1, maxInt)
		if err != nil {
			return NullDatum, err
		}
		nth, endOption, subexpr := int64(1), int64(0), int64(0)
		optsArg, subArg := 3, 7
		if name != "regexp_count" {
			if nth, err = number(3, "n", 1, 1, maxInt); err != nil {
				return NullDatum, err
			}
			optsArg, subArg = 4, 5
			if name == "regexp_instr" {
				if endOption, err = number(4, "endoption", 0, 0, 1); err != nil {
					return NullDatum, err
				}
				optsArg, subArg = 5, 6
			}
		}
		if subexpr, err = number(subArg, "subexpr", 0, 0, maxInt); err != nil {
			return NullDatum, err
		}
		flags, err := regexOptionsNoGlobal(name, text(optsArg))
		if err != nil {
			return NullDatum, err
		}
		l, err := findRegexMatches(ctx, collation, s, pattern, flags, true, int(start-1), subexpr > 0, false)
		if err != nil {
			return NullDatum, err
		}
		if name == "regexp_count" {
			return NewIntDatum(int64(l.n)), nil
		}
		sp, ok := l.nth(nth, subexpr)
		switch {
		case name == "regexp_substr" && !ok:
			return NullDatum, nil
		case name == "regexp_substr":
			return NewStringDatum(l.text.Slice(sp.So, sp.Eo)), nil
		case !ok:
			return NewIntDatum(0), nil
		case endOption == 1:
			return NewIntDatum(int64(sp.Eo + 1)), nil
		}
		return NewIntDatum(int64(sp.So + 1)), nil
	}
	return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: fmt.Sprintf("function %s does not exist", name)}
}

// regexpSRFArgs evaluates the arguments of a regexp function that returns a
// set. A NULL among them makes the set empty.
func regexpSRFArgs(row Row, ctx *Context, exprs []optimizer.Expr) (args [3]string, null bool, err error) {
	for i, e := range exprs {
		if e == nil {
			continue
		}
		d, err := evalExpr(e, row, ctx)
		if err != nil {
			return args, false, err
		}
		if null = null || d.IsNull(); !null {
			args[i] = coerceBpcharArgDatum(e, d).StringValue()
		}
	}
	return args, null, nil
}

func evalRegexpMatchesSRF(row Row, ctx *Context, collation string, exprs []optimizer.Expr) ([]Datum, error) {
	args, null, err := regexpSRFArgs(row, ctx, exprs)
	if err != nil || null {
		return nil, err
	}
	l, err := regexpMatches(ctx, collation, args[0], args[1], args[2])
	if err != nil {
		return nil, err
	}
	vals := make([]Datum, l.n)
	for i := range vals {
		vals[i] = l.array(i)
	}
	return vals, nil
}

func evalRegexpSplitToTable(row Row, ctx *Context, collation string, exprs []optimizer.Expr) ([]Datum, error) {
	args, null, err := regexpSRFArgs(row, ctx, exprs)
	if err != nil || null {
		return nil, err
	}
	parts, err := regexpSplit(ctx, collation, "regexp_split_to_table", args[0], args[1], args[2])
	if err != nil {
		return nil, err
	}
	vals := make([]Datum, len(parts))
	for i, p := range parts {
		vals[i] = NewStringDatum(p)
	}
	return vals, nil
}
