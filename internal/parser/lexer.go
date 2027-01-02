package parser

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// LexError reports a lexing failure with byte position.
type LexError struct {
	Pos     int
	Message string
}

func (e *LexError) Error() string {
	return fmt.Sprintf("lex error at byte %d: %s", e.Pos, e.Message)
}

// Lex breaks input into tokens, returning a slice that ends with a
// TokenEOF sentinel. Errors stop scanning.
func Lex(input string) ([]Token, error) {
	return lexInto(nil, input)
}

// lexInto appends tokens for input into dst and returns the result.
// If dst is non-nil its backing array is reused (pool-friendly). M0098-0006.
func lexInto(dst []Token, input string) ([]Token, error) {
	l := &lexer{src: input}
	out := dst
	for {
		tok, err := l.next()
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
		if tok.Kind == TokenEOF {
			return out, nil
		}
	}
}

type lexer struct {
	src string
	pos int
	// notes, when set, collects the NOTICE text of every identifier
	// truncateIdent clipped (IdentifierTruncationNotices).
	notes *[]string
}

// NameDataLen is NAMEDATALEN: an identifier keeps at most NameDataLen-1 bytes.
const NameDataLen = 64

// truncateIdent is scansup.c truncate_identifier: an identifier of
// NAMEDATALEN bytes or more is clipped to NAMEDATALEN-1 at a character
// boundary (pg_mbcliplen), with the NOTICE `identifier "…" will be truncated
// to "…"` (42622), which IdentifierTruncationNotices reports. M0150-0154.
func (l *lexer) truncateIdent(s string) string {
	if len(s) < NameDataLen {
		return s
	}
	n := NameDataLen - 1
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if l.notes != nil {
		*l.notes = append(*l.notes, fmt.Sprintf("identifier \"%s\" will be truncated to \"%s\"", s, s[:n]))
	}
	return s[:n]
}

// IdentifierTruncationNotices lexes src and returns the NOTICE text for each
// identifier the scanner truncates, in order — what PG's scanner reports
// while it reads the statement. Statements without a long enough run of
// identifier characters or a quoted identifier skip the scan.
func IdentifierTruncationNotices(src string) []string {
	if !mayHaveLongIdent(src) {
		return nil
	}
	var notes []string
	l := &lexer{src: src, notes: &notes}
	for {
		tok, err := l.next()
		if err != nil || tok.Kind == TokenEOF {
			return notes
		}
	}
}

// mayHaveLongIdent reports that src has a run of NameDataLen or more
// identifier bytes, or a double-quoted part that long (escapes and doubled
// quotes only shorten a quoted identifier).
func mayHaveLongIdent(src string) bool {
	if len(src) < NameDataLen {
		return false
	}
	run := 0
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c == '"' {
			end := strings.IndexByte(src[i+1:], '"')
			if end < 0 || end >= NameDataLen {
				return true
			}
			i += end + 1
			run = 0
			continue
		}
		if isIdentCont(c) {
			run++
			if run >= NameDataLen {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func (l *lexer) errf(pos int, format string, args ...interface{}) error {
	return &LexError{Pos: pos, Message: fmt.Sprintf(format, args...)}
}

func (l *lexer) peek() byte {
	if l.pos >= len(l.src) {
		return 0
	}
	return l.src[l.pos]
}

func (l *lexer) peekAt(off int) byte {
	if l.pos+off >= len(l.src) {
		return 0
	}
	return l.src[l.pos+off]
}

func (l *lexer) skipWhitespaceAndComments() error {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			l.pos++
		case c == '-' && l.peekAt(1) == '-':
			// Line comment.
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		case c == '/' && l.peekAt(1) == '*':
			// Block comment, nestable per upstream.
			start := l.pos
			depth := 0
			for l.pos < len(l.src) {
				if l.src[l.pos] == '/' && l.peekAt(1) == '*' {
					depth++
					l.pos += 2
				} else if l.src[l.pos] == '*' && l.peekAt(1) == '/' {
					depth--
					l.pos += 2
					if depth == 0 {
						break
					}
				} else {
					l.pos++
				}
			}
			if depth != 0 {
				return l.errf(start, "unterminated block comment")
			}
		default:
			return nil
		}
	}
	return nil
}

// scanPlainQuoteInto scans a plain `'...'` literal body (with `''` doubling
// to a literal `'`) into b, starting at l.pos (positioned just after the
// opening quote, or just after a continuation's reopening quote). It stops
// and returns true, consuming the closing quote, when it finds an unescaped
// `'`. It returns false (with l.pos == len(l.src)) if the input runs out
// first — the caller reports "unterminated string literal".
func (l *lexer) scanPlainQuoteInto(b *strings.Builder) (bool, error) {
	for l.pos < len(l.src) {
		if l.src[l.pos] == '\'' {
			if l.peekAt(1) == '\'' {
				b.WriteByte('\'')
				l.pos += 2
				continue
			}
			l.pos++
			return true, nil
		}
		b.WriteByte(l.src[l.pos])
		l.pos++
	}
	return false, nil
}

// tryQuoteContinuation implements PG scan.l's <xqs> lookahead state
// (lines 574-631, quotecontinue/quotecontinuefail macros at lines 224-239):
// after a string literal's closing quote, look ahead past whitespace and
// `--` line comments only — block comments (`/* */`) are NOT part of the
// quotecontinue gap in upstream (scan.l's `comment`/`non_newline_whitespace`
// macros around lines 215-225 only cover `--` comments; `/* */` is a
// separate <xc> start-condition), so a `/*` in the gap must fall through to
// the default case below and fail the continuation attempt. If the gap
// contains at least one newline AND the next non-whitespace character is a
// `'`, this is a continuation — consume the gap and the reopening quote (so
// the caller can resume scanning the next fragment into the same buffer)
// and return true. Otherwise restore l.pos to where it was on entry
// (mirrors yyless(0)) and return false, leaving the token to be emitted
// as-is. Same-line adjacent literals (`'a' 'b'`, no newline in the gap)
// deliberately do NOT concatenate.
func (l *lexer) tryQuoteContinuation() (bool, error) {
	save := l.pos
	sawNewline := false
scan:
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			l.pos++
		case c == '\n':
			sawNewline = true
			l.pos++
		case c == '-' && l.peekAt(1) == '-':
			// Line comment: doesn't itself contain a newline, but the
			// newline that ends it is picked up on the next loop iteration.
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		default:
			break scan
		}
	}
	if sawNewline && l.pos < len(l.src) && l.src[l.pos] == '\'' {
		l.pos++ // consume the continuation fragment's opening quote
		return true, nil
	}
	l.pos = save
	return false, nil
}

func (l *lexer) next() (Token, error) {
	if err := l.skipWhitespaceAndComments(); err != nil {
		return Token{}, err
	}
	if l.pos >= len(l.src) {
		return Token{Kind: TokenEOF, Pos: l.pos}, nil
	}
	start := l.pos
	c := l.src[l.pos]

	switch {
	case isIdentStart(c):
		for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
			l.pos++
		}
		text := downcaseIdentifier(l.src[start:l.pos])
		// E'...' escape-string literal: single character 'e'/'E' immediately
		// followed by a single-quote with no whitespace.
		if (text == "e") && l.pos < len(l.src) && l.src[l.pos] == '\'' {
			return l.lexEscapeString(start)
		}
		// B'...' / X'...' bit-string / hex-string literals (scan.l
		// xbstart/xhstart): single character 'b'/'B'/'x'/'X' immediately
		// followed by a single-quote with no whitespace. M0134-0092.
		if (text == "b" || text == "x") && l.pos < len(l.src) && l.src[l.pos] == '\'' {
			return l.lexBitOrHexString(start, text == "x")
		}
		// U&'...'/U&"..." Unicode-escape string/identifier literal: single
		// character 'u'/'U' immediately followed by '&' immediately followed
		// by a quote, with zero whitespace tolerance anywhere (mirrors PG's
		// xusstart/xuistart lexer states, scan.l:301-304). PG additionally
		// gates this syntax on standard_conforming_strings (parser.c's
		// UIDENT/USCONST case, ERRCODE_FEATURE_NOT_SUPPORTED when off) —
		// SKIPPED here: goopg's lexer has no functioning off-mode string
		// lexing today (nothing under internal/parser reads that GUC), so
		// that check has no reachable state. M0134-0070 Round B.
		if text == "u" && l.pos < len(l.src) && l.src[l.pos] == '&' &&
			l.pos+1 < len(l.src) && (l.src[l.pos+1] == '\'' || l.src[l.pos+1] == '"') {
			return l.lexUnicodeEscapeQuote(start, l.src[l.pos+1])
		}
		if kw, ok := keywords[text]; ok {
			return Token{Kind: TokenKeyword, Keyword: kw, Value: text, Pos: start}, nil
		}
		return Token{Kind: TokenIdent, Value: l.truncateIdent(text), Pos: start}, nil

	case c == '"':
		// Quoted identifier; "" doubles to ".
		l.pos++
		var b strings.Builder
		for l.pos < len(l.src) {
			if l.src[l.pos] == '"' {
				if l.peekAt(1) == '"' {
					b.WriteByte('"')
					l.pos += 2
					continue
				}
				l.pos++
				return Token{Kind: TokenQuotedIdent, Value: l.truncateIdent(b.String()), Pos: start}, nil
			}
			b.WriteByte(l.src[l.pos])
			l.pos++
		}
		return Token{}, l.errf(start, "unterminated quoted identifier")

	case c == '\'':
		l.pos++
		var b strings.Builder
		for {
			closed, err := l.scanPlainQuoteInto(&b)
			if err != nil {
				return Token{}, err
			}
			if !closed {
				return Token{}, l.errf(start, "unterminated string literal")
			}
			// PG string-literal continuation (scan.l <xqs> lookahead state,
			// lines 574-631): two or more single-quoted literals separated
			// ONLY by whitespace/comments that include at least one newline
			// concatenate into one token. `'a' 'b'` on one line (no newline
			// in the gap) does NOT concatenate — matches quotecontinuefail.
			cont, err := l.tryQuoteContinuation()
			if err != nil {
				return Token{}, err
			}
			if !cont {
				return Token{Kind: TokenStringLit, Value: b.String(), Pos: start}, nil
			}
			// tryQuoteContinuation already consumed the whitespace/comments
			// and the reopening quote; loop back to scan the next fragment
			// into the same builder using the plain-quote decoding rule.
		}

	case isDigit(c):
		// l.pos currently points to c (not yet advanced past it).
		// Advance past c so subsequent checks look at the NEXT character.
		l.pos++
		// Detect non-decimal integer prefixes: 0b (binary), 0o (octal), 0x/0X (hex).
		// PostgreSQL 16+ numeric literal syntax. M0097-0003.
		if c == '0' && l.pos < len(l.src) {
			next := l.src[l.pos]
			switch {
			case next == 'b' || next == 'B':
				// Binary literal: 0b[01]+ with optional _ separators.
				l.pos++ // consume 'b'
				digStart := l.pos
				for l.pos < len(l.src) && (l.src[l.pos] == '0' || l.src[l.pos] == '1' || l.src[l.pos] == '_') {
					l.pos++
				}
				if l.pos == digStart {
					// No valid binary digits → PG-compatible "invalid binary integer" error.
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "invalid binary integer at or near %q", l.src[start:l.pos])
				}
				if l.pos < len(l.src) && isIdentStart(l.src[l.pos]) {
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
				}
				return Token{Kind: TokenIntLit, Value: l.src[start:l.pos], Pos: start}, nil
			case next == 'o' || next == 'O':
				// Octal literal: 0o[0-7]+ with optional _ separators.
				l.pos++
				digStart := l.pos
				for l.pos < len(l.src) && ((l.src[l.pos] >= '0' && l.src[l.pos] <= '7') || l.src[l.pos] == '_') {
					l.pos++
				}
				if l.pos == digStart {
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "invalid octal integer at or near %q", l.src[start:l.pos])
				}
				if l.pos < len(l.src) && isIdentStart(l.src[l.pos]) {
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
				}
				return Token{Kind: TokenIntLit, Value: l.src[start:l.pos], Pos: start}, nil
			case next == 'x' || next == 'X':
				// Hexadecimal literal: 0x[0-9a-fA-F]+ with optional _ separators.
				l.pos++
				digStart := l.pos
				for l.pos < len(l.src) && (isHexDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
					l.pos++
				}
				if l.pos == digStart {
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "invalid hexadecimal integer at or near %q", l.src[start:l.pos])
				}
				if l.pos < len(l.src) && isIdentStart(l.src[l.pos]) {
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
				}
				return Token{Kind: TokenIntLit, Value: l.src[start:l.pos], Pos: start}, nil
			}
		}
		// Decimal integer (possibly with _ separators): consume remaining digits.
		// checkUnderscoreJunk returns true if the consumed range [rStart, rEnd)
		// contains an invalid underscore pattern: trailing underscore or double underscore.
		checkUnderscoreJunk := func(rStart, rEnd int) bool {
			s := l.src[rStart:rEnd]
			if len(s) == 0 {
				return false
			}
			if s[len(s)-1] == '_' {
				return true
			}
			for i := 1; i < len(s); i++ {
				if s[i] == '_' && s[i-1] == '_' {
					return true
				}
			}
			return false
		}
		intPartStart := l.pos - 1
		for l.pos < len(l.src) && (isDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
			l.pos++
		}
		// Trailing underscore or double underscore in integer part → trailing junk.
		// e.g. "100_", "100__000" → PostgreSQL errors. M0097-0003.
		if checkUnderscoreJunk(intPartStart, l.pos) {
			for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
			return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
		}
		// Optional fractional part. A token that starts with a digit can never
		// be upstream's qualified-name form (`a.b` starts with an identifier,
		// not a digit) — PG's scan.l has no such carve-out for {decinteger}'.'
		// either, so any dot here begins a numeric literal. The exception is
		// `..` (range syntax, e.g. `1..10`): PG's {numericfail} throws that
		// back as two dots plus a plain integer. A trailing `.` (e.g. `1000.`
		// or `1_000.`) without following digits or exponent is a valid float
		// literal in PostgreSQL. M0097-0003.
		isNumeric := false
		if l.pos < len(l.src) && l.src[l.pos] == '.' {
			nextAfterDot := byte(0)
			if l.pos+1 < len(l.src) {
				nextAfterDot = l.src[l.pos+1]
			}
			if nextAfterDot != '.' {
				l.pos++ // consume '.'
				fracStart := l.pos
				// The fraction only matches {decinteger} (must START with a
				// digit — underscores are separators, never a leading digit
				// substitute). `1_000._5` therefore has an EMPTY fraction
				// per PG's grammar, leaving "_5" as trailing junk for the
				// post-number identStart check below to catch, instead of
				// being swallowed here as if "_5" were valid frac digits.
				if l.pos < len(l.src) && isDigit(l.src[l.pos]) {
					for l.pos < len(l.src) && (isDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
						l.pos++
					}
					// Trailing/double underscore in fractional part → error.
					if checkUnderscoreJunk(fracStart, l.pos) {
						for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
						return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
					}
				}
				isNumeric = true
			}
		}
		// Optional exponent: e[+-]?digits
		if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
			save := l.pos
			l.pos++
			if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
				l.pos++
			}
			expStart := l.pos
			// Leading underscore in exponent is invalid.
			if l.pos < len(l.src) && l.src[l.pos] == '_' {
				// Consume junk identifier chars for better error reporting.
				for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
				return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
			}
			for l.pos < len(l.src) && (isDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
				l.pos++
			}
			if l.pos == expStart {
				// Not a real exponent — back off so a token like
				// `1e` followed by something else doesn't get
				// silently consumed.
				l.pos = save
			} else {
				// Trailing/double underscore in exponent → error.
				if checkUnderscoreJunk(expStart, l.pos) {
					for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
					return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
				}
				isNumeric = true
			}
		}
		// PostgreSQL error: "trailing junk after numeric literal" when the
		// literal is immediately followed by an identifier character (e.g.
		// "123abc", "0.0e1a"). Return a lex error so the parser reports
		// the correct error message. M0097-0003.
		if l.pos < len(l.src) && isIdentStart(l.src[l.pos]) {
			// Consume the junk to include it in the error token value.
			for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
				l.pos++
			}
			return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
		}
		if isNumeric {
			return Token{Kind: TokenNumericLit, Value: l.src[start:l.pos], Pos: start}, nil
		}
		return Token{Kind: TokenIntLit, Value: l.src[start:l.pos], Pos: start}, nil

	case c == '$':
		l.pos++
		// Dollar-quoted string literal (M0015): `$$body$$` or
		// `$tag$body$tag$`. Used by PL/pgSQL function bodies and
		// any payload where embedded single-quotes would be
		// awkward. The tag may be empty or a SQL identifier
		// (letter/underscore followed by letter/digit/underscore).
		// Closer must match the opening tag exactly.
		if l.pos < len(l.src) && (l.src[l.pos] == '$' || isIdentStart(l.src[l.pos])) {
			tagStart := l.pos
			// Tag chars follow upstream's rule: an unquoted
			// identifier *without* `$` (PG manual: "the tag ...
			// cannot contain a dollar sign"). Empty tag (`$$`)
			// falls out of the loop after consuming zero bytes.
			for l.pos < len(l.src) && isDollarTagCont(l.src[l.pos]) {
				l.pos++
			}
			if l.pos < len(l.src) && l.src[l.pos] == '$' {
				tag := l.src[tagStart:l.pos]
				l.pos++ // consume closing `$` of opener
				bodyStart := l.pos
				closer := "$" + tag + "$"
				for l.pos+len(closer) <= len(l.src) {
					if l.src[l.pos] == '$' && l.src[l.pos:l.pos+len(closer)] == closer {
						body := l.src[bodyStart:l.pos]
						l.pos += len(closer)
						return Token{Kind: TokenStringLit, Value: body, Pos: start}, nil
					}
					l.pos++
				}
				return Token{}, l.errf(start, "unterminated dollar-quoted string (looking for %q)", closer)
			}
			// Not a dollar-quote opener — rewind so the
			// positional-parameter path can re-scan from `$`.
			l.pos = tagStart
		}
		dStart := l.pos
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.pos++
		}
		if l.pos == dStart {
			return Token{}, l.errf(start, "expected digit after '$'")
		}
		// Trailing junk after parameter number: "$1a", "$0_1" etc. M0097-0003.
		if l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
			// Consume the junk identifier chars.
			for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) {
				l.pos++
			}
			return Token{}, l.errf(start, "trailing junk after parameter at or near %q",
				"$"+l.src[dStart:l.pos])
		}
		// Parameter number overflow check: PostgreSQL supports up to INT_MAX (2147483647).
		paramStr := l.src[dStart:l.pos]
		if len(paramStr) > 10 || (len(paramStr) == 10 && paramStr > "2147483647") {
			return Token{}, l.errf(start, "parameter number too large at or near %q", "$"+paramStr)
		}
		return Token{Kind: TokenParam, Value: paramStr, Pos: start}, nil

	case c == ',' || c == ';' || c == '(' || c == ')' || c == '.' || c == '*' && !isOpRunChar(l.peekAt(1)) || c == '[' || c == ']':
		if c == '.' && l.peekAt(1) == '.' {
			l.pos += 2
			return Token{Kind: TokenOperator, Value: "..", Pos: start}, nil
		}
		// Decimal literal starting with '.': e.g. ".5" or ".000_005".
		// If '.' is followed by a digit, lex as a numeric literal. M0097-0003.
		if c == '.' && l.pos+1 < len(l.src) && isDigit(l.src[l.pos+1]) {
			l.pos++ // consume '.'
			for l.pos < len(l.src) && (isDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
				l.pos++
			}
			// Optional exponent.
			if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
				save := l.pos
				l.pos++
				if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
					l.pos++
				}
				expStart := l.pos
				for l.pos < len(l.src) && (isDigit(l.src[l.pos]) || l.src[l.pos] == '_') {
					l.pos++
				}
				if l.pos == expStart {
					l.pos = save
				}
			}
			// Trailing junk check.
			if l.pos < len(l.src) && isIdentStart(l.src[l.pos]) {
				for l.pos < len(l.src) && isIdentCont(l.src[l.pos]) { l.pos++ }
				return Token{}, l.errf(start, "trailing junk after numeric literal at or near %q", l.src[start:l.pos])
			}
			return Token{Kind: TokenNumericLit, Value: l.src[start:l.pos], Pos: start}, nil
		}
		l.pos++
		return Token{Kind: TokenSymbol, Value: string(c), Pos: start}, nil

	case c == ':':
		// `::` is upstream's typecast operator. `:=` is the PL/pgSQL
		// assignment operator (M0015 Stage A step 4b) — recognised by the
		// shared lexer because PL/pgSQL bodies tokenise through the same
		// `Lex` entry point as SQL. A bare `:` is upstream's array-slice
		// separator (`indirection_el: '[' a_expr ':' a_expr ']'`,
		// gram.y) — M0134-0079. It is otherwise not meaningful in goopg's
		// SQL surface, so emitting it as a plain symbol (rather than a lex
		// error) only changes behaviour where the parser now consumes it
		// (array subscripts); anywhere else it still surfaces as a parse
		// error via the normal "unexpected token" path.
		if l.peekAt(1) == ':' {
			l.pos += 2
			return Token{Kind: TokenOperator, Value: "::", Pos: start}, nil
		}
		if l.peekAt(1) == '=' {
			l.pos += 2
			return Token{Kind: TokenOperator, Value: ":=", Pos: start}, nil
		}
		l.pos++
		return Token{Kind: TokenSymbol, Value: ":", Pos: start}, nil

	case isOpRunChar(c):
		// Maximal-munch operator scan — a faithful port of scan.l's
		// `{operator}` rule (postgres/src/backend/parser/scan.l:886-990),
		// replacing a hand-maintained allowlist of two-character spellings.
		//
		// The allowlist was the bug: `@@`, `~~`, `<->`, `?|`, `|/` and EVERY
		// user-defined `CREATE OPERATOR` name lexed as a sequence of
		// single-character operators, so `a @@ any (...)` was a syntax error
		// at "any" (the ANY quantifier rules take one `subq_op`, not two) and
		// `a @@ 'x'` reported the operator as `@`. M0134-0179.
		//
		// Upstream matches `{op_chars}+` greedily and then trims, in order:
		//   1. at an embedded `/*` or `--`, whichever comes first — those are
		//      comment starts and the operator must stop there. A run that
		//      BEGINS with either never reaches here: skipWhitespaceAndComments
		//      consumed it, which is upstream's "will match a prior rule".
		//   2. trailing `+`/`-`, unless some earlier character is one of
		//      ~!@#^&|`?% — so `=-` is two operators but `?-` stays one.
		// The one-char-{self} and `<= >= <> != =>` remappings upstream does
		// here already live in adapter.go (scanSelfChars / namedOperator), so
		// this returns TokenOperator for every width and lets the adapter
		// choose the terminal — unchanged behaviour for single characters.
		end := l.pos
		for end < len(l.src) && isOpRunChar(l.src[end]) {
			end++
		}
		run := l.src[l.pos:end]
		nchars := len(run)

		cut := strings.Index(run, "/*")
		if i := strings.Index(run, "--"); i >= 0 && (cut < 0 || i < cut) {
			cut = i
		}
		if cut > 0 {
			// cut == 0 is unreachable (see above); clamping keeps a future
			// change to the comment skipper from stalling the scan loop.
			nchars = cut
		}

		if nchars > 1 && (run[nchars-1] == '+' || run[nchars-1] == '-') {
			qualified := false
			for ic := nchars - 2; ic >= 0; ic-- {
				switch run[ic] {
				case '~', '!', '@', '#', '^', '&', '|', '`', '?', '%':
					qualified = true
				}
				if qualified {
					break
				}
			}
			if !qualified {
				for nchars > 1 && (run[nchars-1] == '+' || run[nchars-1] == '-') {
					nchars--
				}
			}
		}

		// NAMEDATALEN, as an error rather than notice-and-truncate: upstream
		// reasons that an over-long operator is a syntactic mistake anyway.
		if nchars >= 64 {
			return Token{}, l.errf(start, "operator too long")
		}
		l.pos += nchars
		if run[:nchars] == "*" {
			// The parsers know the lone star, as in count(*), as a symbol.
			return Token{Kind: TokenSymbol, Value: "*", Pos: start}, nil
		}
		return Token{Kind: TokenOperator, Value: run[:nchars], Pos: start}, nil
	}

	return Token{}, l.errf(start, "unexpected character %q", c)
}

// lexBitOrHexString handles B'...' (bit) and X'...' (hex) string literals.
// The B/X prefix has already been consumed as a one-letter identifier and
// l.pos points at the opening single-quote. Body content is passed through
// verbatim (PG's own scan.l rule accepts any character here, including
// invalid digits — the digit set is validated later by bit_in/varbit_in, not
// the lexer); the '' doubling and newline-gap quote-continuation rules are
// shared with plain string literals via scanPlainQuoteInto/tryQuoteContinuation.
// Token.Value carries a leading marker byte ('b' or 'x') ahead of the raw
// body so decodeBitStringLit (select.go) knows which digit set to validate
// against without a second Token field. M0134-0092.
func (l *lexer) lexBitOrHexString(start int, isHex bool) (Token, error) {
	l.pos++ // consume opening '\''
	var b strings.Builder
	if isHex {
		b.WriteByte('x')
	} else {
		b.WriteByte('b')
	}
	for {
		closed, err := l.scanPlainQuoteInto(&b)
		if err != nil {
			return Token{}, err
		}
		if !closed {
			if isHex {
				return Token{}, l.errf(start, "unterminated hexadecimal string literal")
			}
			return Token{}, l.errf(start, "unterminated bit string literal")
		}
		cont, err := l.tryQuoteContinuation()
		if err != nil {
			return Token{}, err
		}
		if !cont {
			return Token{Kind: TokenBitStringLit, Value: b.String(), Pos: start}, nil
		}
	}
}

// lexEscapeString handles E'...' escape-string literals. The E/e prefix has
// already been consumed and l.pos points at the opening single-quote.
// Supported escape sequences (PostgreSQL-compatible):
//
//	\n \t \r \b \f \v  — C-style single-char escapes
//	\ooo               — octal (1-3 digits)
//	\xhh               — hex (1-2 digits)
//	\uXXXX             — Unicode 4-hex-digit codepoint
//	\UXXXXXXXX         — Unicode 8-hex-digit codepoint
//	\'                 — literal single-quote
//	\\                 — literal backslash
//	''                 — literal single-quote (standard SQL doubling)
func (l *lexer) lexEscapeString(start int) (Token, error) {
	l.pos++ // consume opening '\''
	var b strings.Builder
	for {
		closed, err := l.scanEscapeQuoteInto(&b)
		if err != nil {
			return Token{}, err
		}
		if !closed {
			return Token{}, l.errf(start, "unterminated escape string literal")
		}
		// PG scan.l resumes an E'...' literal's <xqs> continuation lookahead
		// in state_before_str_stop — i.e. the SAME state the opener was in.
		// A bare `'...'` continuation fragment after an E'...' opener is
		// therefore still backslash-decoded per escape-string rules, not
		// the plain `''`-doubling rule (scan.l lines 574-631).
		cont, err := l.tryQuoteContinuation()
		if err != nil {
			return Token{}, err
		}
		if !cont {
			return Token{Kind: TokenStringLit, Value: b.String(), Pos: start}, nil
		}
	}
}

// lexUnicodeEscapeQuote handles U&'...' Unicode-escape string literals and
// U&"..." Unicode-escape quoted identifiers (SQL standard syntax; PG oracle
// postgres/src/backend/parser/scan.l:301-304 xusstart/xuistart states,
// parser.c:253-320 base_yylex UIDENT/USCONST handling, :352-362
// check_uescapechar, :371-527 str_udeescape). The 'u'/'U' prefix has
// already been consumed by next(); l.pos points at the '&'. quoteChar is
// '\'' for the string form or '"' for the identifier form.
//
// Unlike E'...', the body is captured RAW (undecoded) first — matches PG:
// the <xus>/<xui> states are undecoded, only <xe> decodes inline
// (scan.l:636 vs :639) — because the UESCAPE clause (which determines how
// to decode) can only be discovered by scanning past the closing quote.
// M0134-0070 Round B.
func (l *lexer) lexUnicodeEscapeQuote(start int, quoteChar byte) (Token, error) {
	l.pos++ // consume '&'
	l.pos++ // consume opening quote

	var b strings.Builder
	bodyStart := l.pos
	if quoteChar == '\'' {
		for {
			closed, err := l.scanPlainQuoteInto(&b)
			if err != nil {
				return Token{}, err
			}
			if !closed {
				return Token{}, l.errf(start, "unterminated string literal")
			}
			// U&'...' participates in the same <xqs> continuation
			// lookahead as plain/escape strings (scan.l:574).
			cont, err := l.tryQuoteContinuation()
			if err != nil {
				return Token{}, err
			}
			if !cont {
				break
			}
		}
	} else {
		// U&"..." quoted identifier: "" doubles to " (mirrors the plain
		// `"..."` case in next()); identifiers never continue.
		closed := false
		for l.pos < len(l.src) {
			if l.src[l.pos] == '"' {
				if l.peekAt(1) == '"' {
					b.WriteByte('"')
					l.pos += 2
					continue
				}
				l.pos++
				closed = true
				break
			}
			b.WriteByte(l.src[l.pos])
			l.pos++
		}
		if !closed {
			return Token{}, l.errf(start, "unterminated quoted identifier")
		}
	}
	raw := b.String()

	// UESCAPE lookahead (parser.c:253-274 base_yylex UIDENT/USCONST case):
	// `UESCAPE '<char>'` immediately after the closing quote, modulo
	// whitespace/comments. `uescape` is NOT registered in token.go's
	// keywords map — this is a lexer-local raw-text peek, not a parser
	// production. Any mismatch restores l.pos and falls back to the
	// default escape char '\'.
	escape := byte('\\')
	save := l.pos
	if err := l.skipWhitespaceAndComments(); err != nil {
		return Token{}, err
	}
	matched := false
	if l.pos+7 <= len(l.src) && strings.EqualFold(l.src[l.pos:l.pos+7], "uescape") {
		boundary := l.pos + 7
		if boundary >= len(l.src) || !isIdentCont(l.src[boundary]) {
			l.pos = boundary
			if err := l.skipWhitespaceAndComments(); err != nil {
				return Token{}, err
			}
			if l.pos < len(l.src) && l.src[l.pos] == '\'' {
				matched = true
				uescPos := l.pos
				l.pos++
				var eb strings.Builder
				closed, err := l.scanPlainQuoteInto(&eb)
				if err != nil {
					return Token{}, err
				}
				if !closed {
					return Token{}, l.errf(uescPos, "unterminated string literal")
				}
				escStr := eb.String()
				if len(escStr) != 1 || !isValidUescapeChar(escStr[0]) {
					// postgres/src/backend/parser/parser.c:352-362
					// check_uescapechar. This is a hard error once we've
					// committed to the UESCAPE clause — no fallback.
					// scanner_yyerror (scan.l:1221-1240) echoes the SCONST's
					// raw source text: l.pos now sits just past the closing
					// quote, so l.src[uescPos:l.pos] is the verbatim `'...'`.
					return Token{}, &SyntaxError{
						Pos: uescPos, Raw: true, Code: "42601",
						Message: fmt.Sprintf(`invalid Unicode escape character at or near "%s"`, l.src[uescPos:l.pos]),
					}
				}
				escape = escStr[0]
			} else {
				// postgres/src/backend/parser/parser.c:271-274 — once UESCAPE
				// is recognized, the clause is a hard commit: the third token
				// must be a simple string literal. If it isn't, PG raises a
				// dedicated error pointing at that token (instead of letting
				// the parser emit a generic syntax error), echoing the token's
				// raw source text the way scanner_yyerror does
				// (scan.l:1221-1240). At end of input PG appends
				// "at end of input" rather than a quoted token.
				msg := "UESCAPE must be followed by a simple string literal"
				if l.pos >= len(l.src) {
					return Token{}, &SyntaxError{
						Pos: l.pos, Raw: true, Code: "42601",
						Message: msg + " at end of input",
					}
				}
				start := l.pos
				if _, err := l.next(); err != nil {
					return Token{}, err
				}
				return Token{}, &SyntaxError{
					Pos: start, Raw: true, Code: "42601",
					Message: fmt.Sprintf(`%s at or near "%s"`, msg, l.src[start:l.pos]),
				}
			}
		}
	}
	if !matched {
		l.pos = save
	}

	decoded, err := l.decodeUnicodeEscapes(raw, escape)
	if err != nil {
		// decodeUnicodeEscapes' positions are relative to raw (its own
		// local cursor, not l.pos); translate to an absolute source
		// position now that we know where the body started.
		if se, ok := err.(*SyntaxError); ok {
			se.Pos += bodyStart
		}
		return Token{}, err
	}
	if quoteChar == '\'' {
		return Token{Kind: TokenStringLit, Value: decoded, Pos: start}, nil
	}
	return Token{Kind: TokenQuotedIdent, Value: l.truncateIdent(decoded), Pos: start}, nil
}

// decodeUnicodeEscapes decodes a raw U&'...'/U&"..." body (already fully
// captured, undecoded, quote-doubling already resolved) using the resolved
// escape character, mirroring postgres/src/backend/parser/parser.c:371-527
// (str_udeescape) with error wording/position conventions matching Round A's
// scanEscapeQuoteInto (near-text on 42601 errors; plain message + Hint on
// 22025). Operates on a local cursor over raw, NOT l.pos — the body is
// already fully captured by the time this runs. Positions in returned
// SyntaxErrors are relative to raw (0-based); the caller offsets them by
// the body's absolute start position. M0134-0070 Round B.
//
// Unlike E'...', U&'...' has no 8-hex \U form — its wide form is the
// `<esc>+XXXXXX` (6-hex) form.
func (l *lexer) decodeUnicodeEscapes(raw string, escape byte) (string, error) {
	var b strings.Builder
	var hasPendingSurrogate bool
	var pendingSurrogateVal rune
	pos := 0
	for pos < len(raw) {
		ch := raw[pos]
		if ch != escape {
			if hasPendingSurrogate {
				// postgres/src/backend/parser/parser.c:494-495 (str_udeescape
				// `else` branch, `if (pair_first) goto invalid_pair`) — an
				// ordinary character immediately after a pending surrogate-
				// first escape resolves it as an error.
				return "", &SyntaxError{
					Pos: pos, Raw: true, Code: "42601",
					Message: "invalid Unicode surrogate pair",
				}
			}
			b.WriteByte(ch)
			pos++
			continue
		}
		escStart := pos
		// <esc><esc> → literal escape-char byte.
		if pos+1 < len(raw) && raw[pos+1] == escape {
			if hasPendingSurrogate {
				return "", &SyntaxError{
					Pos: escStart, Raw: true, Code: "42601",
					Message: "invalid Unicode surrogate pair",
				}
			}
			b.WriteByte(escape)
			pos += 2
			continue
		}
		// <esc>XXXX (4-hex) or <esc>+XXXXXX (6-hex, the wide form).
		val, count, newPos := scanUnicodeEscapeDigitsAt(raw, pos+1, 4)
		required := 4
		if count < 4 && pos+1 < len(raw) && raw[pos+1] == '+' {
			val, count, newPos = scanUnicodeEscapeDigitsAt(raw, pos+2, 6)
			required = 6
		}
		if count != required {
			// postgres/src/backend/parser/parser.c:483-486.
			return "", &SyntaxError{
				Pos: escStart, Raw: true, Code: "22025",
				Message: "invalid Unicode escape",
				Hint:    "Unicode escapes must be \\XXXX or \\+XXXXXX.",
			}
		}
		pos = newPos
		if val <= 0 || val > 0x10FFFF {
			// postgres/src/backend/parser/parser.c:328-334 (check_unicode_value).
			return "", &SyntaxError{
				Pos: escStart, Raw: true, Code: "42601",
				Message: "invalid Unicode escape value",
			}
		}
		if hasPendingSurrogate {
			if isUTF16SurrogateSecond(val) {
				b.WriteRune(surrogatePairToCodepoint(pendingSurrogateVal, val))
				hasPendingSurrogate = false
				continue
			}
			return "", &SyntaxError{
				Pos: escStart, Raw: true, Code: "42601",
				Message: "invalid Unicode surrogate pair",
			}
		}
		if isUTF16SurrogateSecond(val) {
			// Lone low surrogate with no preceding high surrogate.
			return "", &SyntaxError{
				Pos: escStart, Raw: true, Code: "42601",
				Message: "invalid Unicode surrogate pair",
			}
		}
		if isUTF16SurrogateFirst(val) {
			hasPendingSurrogate = true
			pendingSurrogateVal = val
			continue
		}
		b.WriteRune(val)
	}
	if hasPendingSurrogate {
		// Unfinished surrogate pair at end of body (no closing quote is
		// present in raw — it was already stripped by the caller).
		// postgres/src/backend/parser/parser.c:512-518.
		return "", &SyntaxError{
			Pos: len(raw), Raw: true, Code: "42601",
			Message: "invalid Unicode surrogate pair",
		}
	}
	return b.String(), nil
}

// isValidUescapeChar mirrors check_uescapechar
// (postgres/src/backend/parser/parser.c:352-362): rejects hex digits, '+',
// '\'', '"', and whitespace as UESCAPE characters.
func isValidUescapeChar(c byte) bool {
	if isHexDigit(c) || c == '+' || c == '\'' || c == '"' {
		return false
	}
	switch c {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return false
	}
	return true
}

// scanEscapeQuoteInto scans an escape-string (`E'...'`) literal body,
// applying PostgreSQL's backslash-decoding rules, into b, starting at
// l.pos (positioned just after the opening quote, or just after a
// continuation's reopening quote). It stops and returns true, consuming
// the closing quote, when it finds an unescaped `'`. It returns false if
// the input runs out first — the caller reports "unterminated escape
// string literal".
func (l *lexer) scanEscapeQuoteInto(b *strings.Builder) (bool, error) {
	// hasPendingSurrogate tracks a UTF-16 surrogate-first \u/\U escape
	// (e.g. \uD800-\uDBFF) that is waiting to be paired with an
	// immediately-following surrogate-second escape, per
	// postgres/src/backend/parser/scan.l:642-696 (states <xe>/<xeu>).
	// Whatever is scanned next — a valid pairing \u/\U escape, a
	// malformed one, or anything else at all — resolves or rejects the
	// pending surrogate before normal scanning resumes.
	var hasPendingSurrogate bool
	var pendingSurrogateVal rune
	for l.pos < len(l.src) {
		if hasPendingSurrogate {
			if l.pos+1 < len(l.src) && l.src[l.pos] == '\\' && (l.src[l.pos+1] == 'u' || l.src[l.pos+1] == 'U') {
				escStart := l.pos
				digits := 4
				if l.src[l.pos+1] == 'U' {
					digits = 8
				}
				l.pos += 2 // consume backslash + u/U
				val, count := l.scanUnicodeEscapeDigits(digits)
				if count < digits {
					// postgres/src/backend/parser/scan.l:697-705
					// (<xe,xeu>{xeunicodefail}) — digit-count failure
					// takes priority over surrogate-pairing state.
					return false, &SyntaxError{
						Pos: escStart, Raw: true, Code: "22025",
						Message: "invalid Unicode escape",
						Hint:    "Unicode escapes must be \\uXXXX or \\UXXXXXXXX.",
					}
				}
				if isUTF16SurrogateSecond(val) {
					b.WriteRune(surrogatePairToCodepoint(pendingSurrogateVal, val))
					hasPendingSurrogate = false
					continue
				}
				// postgres/src/backend/parser/scan.l:670-687 (<xeu>{xeunicode}
				// action) — well-formed escape, but not a valid low
				// surrogate: near-text is the whole matched escape token.
				near := l.src[escStart:l.pos]
				return false, &SyntaxError{
					Pos: escStart, Raw: true, Code: "42601",
					Message: fmt.Sprintf(`invalid Unicode surrogate pair at or near "%s"`, near),
				}
			}
			// postgres/src/backend/parser/scan.l:688-696
			// (<xeu>. |<xeu>\n |<xeu><<EOF>>) — anything else (one
			// arbitrary character, or nothing left) resolves the pending
			// surrogate as an error; near-text is that single character.
			pos := l.pos
			near := ""
			if l.pos < len(l.src) {
				r, _ := utf8.DecodeRuneInString(l.src[l.pos:])
				near = string(r)
			}
			return false, &SyntaxError{
				Pos: pos, Raw: true, Code: "42601",
				Message: fmt.Sprintf(`invalid Unicode surrogate pair at or near "%s"`, near),
			}
		}
		ch := l.src[l.pos]
		if ch == '\'' {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '\'' {
				b.WriteByte('\'')
				l.pos += 2
				continue
			}
			l.pos++
			return true, nil
		}
		if ch == '\\' {
			l.pos++ // consume backslash
			if l.pos >= len(l.src) {
				break
			}
			esc := l.src[l.pos]
			l.pos++
			switch esc {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'v':
				b.WriteByte('\v')
			case '\'':
				b.WriteByte('\'')
			case '\\':
				b.WriteByte('\\')
			case 'x', 'X':
				// Hex: 1-2 digits.
				val := byte(0)
				count := 0
				for count < 2 && l.pos < len(l.src) && isHexDigit(l.src[l.pos]) {
					val = val*16 + hexVal(l.src[l.pos])
					l.pos++
					count++
				}
				b.WriteByte(val)
			case 'u', 'U':
				// Unicode 4-hex-digit (\u) or 8-hex-digit (\U) escape.
				// postgres/src/backend/parser/scan.l:266-267,642-705.
				escStart := l.pos - 2 // position of the backslash
				digits := 4
				if esc == 'U' {
					digits = 8
				}
				val, count := l.scanUnicodeEscapeDigits(digits)
				if count < digits {
					return false, &SyntaxError{
						Pos: escStart, Raw: true, Code: "22025",
						Message: "invalid Unicode escape",
						Hint:    "Unicode escapes must be \\uXXXX or \\UXXXXXXXX.",
					}
				}
				switch {
				case isUTF16SurrogateFirst(val):
					// Wait for a pairing low surrogate on the next
					// escape/character; nothing written yet.
					hasPendingSurrogate = true
					pendingSurrogateVal = val
				case isUTF16SurrogateSecond(val):
					// Lone low surrogate with no preceding high
					// surrogate. postgres/src/backend/parser/scan.l:659-660.
					near := l.src[escStart:l.pos]
					return false, &SyntaxError{
						Pos: escStart, Raw: true, Code: "42601",
						Message: fmt.Sprintf(`invalid Unicode surrogate pair at or near "%s"`, near),
					}
				case val <= 0 || val > 0x10FFFF:
					// postgres/src/backend/parser/scan.l:1378-1395
					// (addunicode) — is_valid_unicode_codepoint.
					near := l.src[escStart:l.pos]
					return false, &SyntaxError{
						Pos: escStart, Raw: true, Code: "42601",
						Message: fmt.Sprintf(`invalid Unicode escape value at or near "%s"`, near),
					}
				default:
					b.WriteRune(val)
				}
			default:
				if esc >= '0' && esc <= '7' {
					// Octal: 1-3 digits.
					val := int(esc - '0')
					for i := 0; i < 2 && l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '7'; i++ {
						val = val*8 + int(l.src[l.pos]-'0')
						l.pos++
					}
					b.WriteByte(byte(val))
				} else {
					// Unknown escape: pass through literally (PG compatibility).
					b.WriteByte('\\')
					b.WriteByte(esc)
				}
			}
			continue
		}
		b.WriteByte(ch)
		l.pos++
	}
	return false, nil
}

// scanUnicodeEscapeDigits scans up to `digits` hex digits starting at
// l.pos (positioned just after the \u or \U marker), advancing l.pos as
// it goes. It returns the accumulated value and the number of digits
// actually consumed; callers must check count == digits themselves —
// PG requires an exact count (postgres/src/backend/parser/scan.l:266-267).
func (l *lexer) scanUnicodeEscapeDigits(digits int) (rune, int) {
	val, count, newPos := scanUnicodeEscapeDigitsAt(l.src, l.pos, digits)
	l.pos = newPos
	return val, count
}

// scanUnicodeEscapeDigitsAt is the l.pos-independent core of
// scanUnicodeEscapeDigits: it scans up to `digits` hex digits from s
// starting at pos, returning the accumulated value, the number of digits
// actually consumed, and the new cursor position. Shared (M0134-0070 Round
// B) by the l.pos-based E'...' escape-string decoder above and
// decodeUnicodeEscapes below, which decodes an already-captured U&'...'/
// U&"..." body string instead of scanning l.src/l.pos directly.
func scanUnicodeEscapeDigitsAt(s string, pos, digits int) (rune, int, int) {
	val := rune(0)
	count := 0
	for count < digits && pos < len(s) && isHexDigit(s[pos]) {
		val = val*16 + rune(hexVal(s[pos]))
		pos++
		count++
	}
	return val, count, pos
}

// isUTF16SurrogateFirst/isUTF16SurrogateSecond mirror
// postgres/src/include/mb/pg_wchar.h:540-550.
func isUTF16SurrogateFirst(c rune) bool  { return c >= 0xD800 && c <= 0xDBFF }
func isUTF16SurrogateSecond(c rune) bool { return c >= 0xDC00 && c <= 0xDFFF }

// surrogatePairToCodepoint mirrors
// postgres/src/include/mb/pg_wchar.h:552-556.
func surrogatePairToCodepoint(first, second rune) rune {
	return ((first & 0x3FF) << 10) + 0x10000 + (second & 0x3FF)
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		c >= 0x80 // any byte of a multibyte character, as in scan.l
}

// downcaseIdentifier folds the ASCII letters only (downcase_identifier with a
// multibyte encoding).
func downcaseIdentifier(s string) string {
	i := 0
	for i < len(s) && (s[i] < 'A' || s[i] > 'Z') {
		i++
	}
	if i == len(s) {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || isDigit(c) || c == '$'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// isDollarTagCont is the dollar-quote tag character class:
// identifier chars except `$`. The `$` exclusion mirrors upstream's
// PostgreSQL rule (per the manual: "the tag ... cannot contain a
// dollar sign") — it's what lets the lexer detect the end of the
// opening tag at the first subsequent `$`.
func isDollarTagCont(c byte) bool {
	return isIdentStart(c) || isDigit(c)
}

// isOpRunChar reports membership in scan.l's {op_chars} set
// (postgres/src/backend/parser/scan.l:367) — the alphabet of a PostgreSQL
// operator name, and therefore of the maximal-munch run scanned above.
func isOpRunChar(c byte) bool {
	switch c {
	case '~', '!', '@', '#', '^', '&', '|', '`', '?', '+', '-', '*', '/', '%', '<', '>', '=':
		return true
	}
	return false
}
