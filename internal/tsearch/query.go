package tsearch

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// QueryOp is the operator of a node of a tsquery, or opValue for a word.
type QueryOp uint8

// The values are the ones of the binary format (ts_type.h).
const (
	opValue  QueryOp = 0
	OpNot    QueryOp = 1
	OpAnd    QueryOp = 2
	OpOr     QueryOp = 3
	OpPhrase QueryOp = 4
	opStop   QueryOp = 255 // the place of a stop word, while a query is made
)

var opPriority = [...]int{OpNot: 4, OpAnd: 2, OpOr: 1, OpPhrase: 3}

// Query is a tsquery: a tree, nil for a query without words. A negation has only a right
// operand.
type Query struct {
	Op          QueryOp
	Distance    int // of OpPhrase
	Left, Right *Query

	Word    string
	Weights uint8 // bit 3 is A, bit 0 is D; 0 accepts every weight
	Prefix  bool
}

// Notice receives the messages about queries without words.
type Notice func(string)

type queryStyle int

const (
	standardQuery queryStyle = iota
	plainQuery
	webQuery
)

type queryToken int

const (
	tokenEnd queryToken = iota
	tokenValue
	tokenOperator
	tokenOpen
	tokenClose
)

// queryParser is TSQueryParserStateData. nodes holds the finished operands in postfix
// order.
// maxQueryDepth is a little more than the parentheses that makepol of PostgreSQL 18.3
// can open with max_stack_depth = 2MB. Without a limit the Go runtime ends the process.
const maxQueryDepth = 7800

type queryParser struct {
	whole, rest string
	style       queryStyle
	depth       int
	first       bool // no token read yet
	operand     bool // an operand is due, not an operator
	nodes       []*Query
	size        int
	push        func(p *queryParser, word string, weights uint8, prefix bool) error
}

func (p *queryParser) syntaxError() error {
	return &Error{Code: "42601", Message: fmt.Sprintf("syntax error in tsquery: \"%s\"", p.whole)}
}

func distanceError() error {
	return &Error{Code: "22023", Message: fmt.Sprintf("distance in phrase operator must be an integer value between zero and %d inclusive", maxPos)}
}

// skipRune goes on to the next character.
func (p *queryParser) skipRune() {
	_, n := utf8.DecodeRuneInString(p.rest)
	p.rest = p.rest[n:]
}

// modifiers is get_modifiers.
func (p *queryParser) modifiers() (weights uint8, prefix bool) {
	if !strings.HasPrefix(p.rest, ":") {
		return 0, false
	}
	for p.rest = p.rest[1:]; p.rest != ""; p.rest = p.rest[1:] {
		c := p.rest[0]
		if c == '*' {
			prefix = true
		} else if w := strings.IndexByte("DCBA", c&^0x20); w >= 0 && c >= 'A' {
			weights |= 1 << w
		} else {
			break
		}
	}
	return weights, prefix
}

// phraseOperator reads <-> or <N> (parse_phrase_operator).
func (p *queryParser) phraseOperator() (distance int, ok bool, err error) {
	s, found := strings.CutPrefix(p.rest, "<")
	if !found {
		return 0, false, nil
	}
	distance = 1
	if t, dash := strings.CutPrefix(s, "-"); dash {
		s = t
	} else {
		t := strings.TrimLeft(s, "0123456789")
		if t == s {
			return 0, false, nil
		}
		if distance, err = strconv.Atoi(s[:len(s)-len(t)]); err != nil || distance > maxPos {
			return 0, false, distanceError()
		}
		s = t
	}
	if s, found = strings.CutPrefix(s, ">"); !found || s == "" {
		return 0, false, nil // at the end of the text it is no operator
	}
	p.rest = s
	return distance, true, nil
}

// orOperator is parse_or_operator: the word "or" with another word after it.
func (p *queryParser) orOperator() bool {
	if len(p.rest) < 3 || !strings.EqualFold(p.rest[:2], "or") {
		return false
	}
	after := p.rest[2:]
	r, n := utf8.DecodeRuneInString(after)
	if r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
		return false
	}
	if strings.TrimLeft(after[n:], " \t\n\v\f\r") == "" {
		return false
	}
	p.rest = after
	return true
}

// next reads a token. op and distance belong to an operator, the others to a value.
func (p *queryParser) next() (kind queryToken, op QueryOp, distance int, word string, weights uint8, prefix bool, err error) {
	if p.style == plainQuery {
		if p.rest == "" {
			return
		}
		word, p.rest = p.rest, ""
		return tokenValue, 0, 0, word, 0, false, nil
	}
	operator := func(o QueryOp, bytes int) {
		p.rest, p.operand, p.first = p.rest[bytes:], true, false
		kind, op = tokenOperator, o
	}
	value := func() (bool, error) {
		r := &tokenReader{whole: p.whole, rest: p.rest, query: true, web: p.style == webQuery}
		w, _, ok, err := r.next()
		if err != nil || !ok {
			return false, err
		}
		word, p.rest, p.operand = w, r.rest, false
		return true, nil
	}
	for {
		c, end := byte(0), p.rest == ""
		if !end {
			c = p.rest[0]
		}
		switch {
		case p.operand && p.style == standardQuery:
			switch {
			case c == '!':
				operator(OpNot, 1)
				return
			case c == '(':
				p.rest, p.first = p.rest[1:], false
				if p.depth++; p.depth > maxQueryDepth {
					err = &Error{Code: "54001", Message: "stack depth limit exceeded"}
				}
				kind = tokenOpen
				return
			case c == ':':
				err = p.syntaxError()
				return
			case end || !isSpaceByte(c):
				ok := false
				if ok, err = value(); err != nil {
					return
				}
				if ok {
					weights, prefix = p.modifiers()
					kind = tokenValue
				} else if !p.first {
					err = &Error{Code: "42601", Message: fmt.Sprintf("no operand in tsquery: \"%s\"", p.whole)}
				}
				return
			}
		case p.operand:
			switch {
			case c == '-':
				operator(OpNot, 1)
				return
			case c == '"':
				quoted, after, closed := strings.Cut(p.rest[1:], "\"")
				word, p.rest, p.operand = quoted, "", false
				if closed {
					p.rest = after
				}
				kind = tokenValue
				return
			case !end && isOperatorByte(c):
				p.rest, p.first = p.rest[1:], false
				continue
			case end || !isSpaceByte(c):
				ok := false
				if ok, err = value(); err != nil {
					return
				}
				if ok {
					kind = tokenValue
				} else if !p.first {
					p.nodes = append(p.nodes, &Query{Op: opStop}) // the operator needs an operand
				}
				return
			}
		case p.style == standardQuery:
			var phrase bool
			switch {
			case c == '&':
				operator(OpAnd, 1)
				return
			case c == '|':
				operator(OpOr, 1)
				return
			}
			if distance, phrase, err = p.phraseOperator(); err != nil {
				return
			}
			switch {
			case phrase:
				operator(OpPhrase, 0)
				return
			case c == ')':
				p.rest = p.rest[1:]
				p.depth--
				kind = tokenClose
				if p.depth < 0 {
					err = p.syntaxError()
				}
				return
			case end:
				if p.depth != 0 {
					err = p.syntaxError()
				}
				return
			case !isSpaceByte(c):
				err = p.syntaxError()
				return
			}
		default:
			switch {
			case end:
				return
			case p.orOperator():
				operator(OpOr, 0)
				return
			case isOperatorByte(c):
				p.rest = p.rest[1:]
				continue
			case !isSpaceByte(c):
				operator(OpAnd, 0)
				return
			}
		}
		p.skipRune()
	}
}

// pushOperator joins the last operands.
func (p *queryParser) pushOperator(op QueryOp, distance int) error {
	q, n := &Query{Op: op}, len(p.nodes)
	if op == OpPhrase {
		q.Distance = distance
	}
	need := 2
	if op == OpNot {
		need = 1
	}
	if n < need {
		return &Error{Code: "XX000", Message: "malformed tsquery: operand not found"}
	}
	q.Right = p.nodes[n-1]
	if need == 2 {
		q.Left = p.nodes[n-2]
	}
	p.nodes = append(p.nodes[:n-need], q)
	return nil
}

func (p *queryParser) pushValue(word string, weights uint8, prefix bool) error {
	switch {
	case len(word) >= maxWordLen:
		return &Error{Code: "54000", Message: fmt.Sprintf("word is too long in tsquery: \"%s\"", p.whole)}
	case p.size >= maxVectorLen:
		return &Error{Code: "54000", Message: fmt.Sprintf("value is too big in tsquery: \"%s\"", p.whole)}
	}
	p.size += len(word) + 1
	p.nodes = append(p.nodes, &Query{Word: word, Weights: weights, Prefix: prefix})
	return nil
}

// parse is makepol. It reads to the closing parenthesis or the end.
func (p *queryParser) parse() error {
	type operator struct {
		op       QueryOp
		distance int
	}
	var stack []operator
	clean := func(op QueryOp) error {
		priority := opPriority[op]
		for n := len(stack); n > 0; n-- {
			top := stack[n-1]
			if op != OpNot && priority > opPriority[top.op] || op == OpNot && priority >= opPriority[top.op] {
				return nil
			}
			stack = stack[:n-1]
			if err := p.pushOperator(top.op, top.distance); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		kind, op, distance, word, weights, prefix, err := p.next()
		if err != nil {
			return err
		}
		switch kind {
		case tokenEnd, tokenClose:
			return clean(OpOr)
		case tokenValue:
			p.first = false
			err = p.push(p, word, weights, prefix)
		case tokenOperator:
			if err = clean(op); err == nil {
				if len(stack) == 32 {
					return &Error{Code: "XX000", Message: "tsquery stack too small"}
				}
				stack = append(stack, operator{op, distance})
			}
		case tokenOpen:
			err = p.parse()
		}
		if err != nil {
			return err
		}
	}
}

func parseQuery(s string, style queryStyle, notice Notice, push func(*queryParser, string, uint8, bool) error) (*Query, error) {
	p := &queryParser{whole: s, rest: s, style: style, first: true, operand: true, push: push}
	if err := p.parse(); err != nil {
		return nil, err
	}
	if notice == nil {
		notice = func(string) {}
	}
	switch len(p.nodes) {
	case 0:
		notice(fmt.Sprintf("text-search query doesn't contain lexemes: \"%s\"", s))
		return nil, nil
	case 1:
	default:
		return nil, &Error{Code: "XX000", Message: "malformed tsquery: extra nodes"}
	}
	q := p.nodes[0]
	if q.hasStop() {
		if q, _, _ = q.dropStops(); q == nil {
			notice("text-search query contains only stop words or doesn't contain lexemes, ignored")
		}
	}
	return q, nil
}

// ParseQuery is tsqueryin.
func ParseQuery(s string, notice Notice) (*Query, error) {
	return parseQuery(s, standardQuery, notice, (*queryParser).pushValue)
}

// pushMorph is pushval_morph: the words of an operand are joined with op, the variants of a
// word with |.
func (c *Config) pushMorph(op QueryOp) func(*queryParser, string, uint8, bool) error {
	return func(p *queryParser, text string, weights uint8, prefix bool) error {
		words, err := c.parse(text)
		if err != nil {
			return err
		}
		if len(words) == 0 {
			p.nodes = append(p.nodes, &Query{Op: opStop})
			return nil
		}
		pos, places := 0, 0
		for i := 0; i < len(words); {
			for ; pos > 0 && pos+1 < words[i].pos; pos++ { // stop words were here
				p.nodes = append(p.nodes, &Query{Op: opStop})
				if places > 0 {
					if err := p.pushOperator(op, 1); err != nil {
						return err
					}
				}
				places++
			}
			pos = words[i].pos
			// No dictionary here gives variants: the words of one place belong together.
			for n := 0; i < len(words) && words[i].pos == pos; i, n = i+1, n+1 {
				if err := p.pushValue(words[i].text, weights, prefix); err != nil {
					return err
				}
				if n > 0 {
					if err := p.pushOperator(OpAnd, 0); err != nil {
						return err
					}
				}
			}
			if places > 0 {
				if err := p.pushOperator(op, 1); err != nil {
					return err
				}
			}
			places++
		}
		return nil
	}
}

// ToQuery is to_tsquery, plainto_tsquery, phraseto_tsquery or websearch_to_tsquery.
func (c *Config) ToQuery(function, text string, notice Notice) (*Query, error) {
	switch function {
	case "plainto_tsquery":
		return parseQuery(text, plainQuery, notice, c.pushMorph(OpAnd))
	case "phraseto_tsquery":
		return parseQuery(text, plainQuery, notice, c.pushMorph(OpPhrase))
	case "websearch_to_tsquery":
		return parseQuery(text, webQuery, notice, c.pushMorph(OpPhrase))
	}
	return parseQuery(text, standardQuery, notice, c.pushMorph(OpPhrase))
}

func (q *Query) hasStop() bool {
	return q != nil && (q.Op == opStop || q.Left.hasStop() || q.Right.hasStop())
}

// dropStops is clean_stopword_intree. left and right are what the distance to the
// neighbours grows by.
func (q *Query) dropStops() (out *Query, left, right int) {
	switch q.Op {
	case opValue:
		return q, 0, 0
	case opStop:
		return nil, 0, 0
	case OpNot:
		q.Right, left, right = q.Right.dropStops()
		if q.Right == nil {
			return nil, left, right
		}
		return q, left, right
	}
	var ll, lr, rl, rr int
	q.Left, ll, lr = q.Left.dropStops()
	q.Right, rl, rr = q.Right.dropStops()
	phrase := q.Op == OpPhrase
	switch {
	case q.Left == nil && q.Right == nil:
		if phrase {
			return nil, ll + q.Distance + rl, ll + q.Distance + rl
		}
		return nil, max(ll, rl), max(ll, rl)
	case q.Left == nil:
		if phrase {
			return q.Right, ll + q.Distance + rl, rr
		}
		return q.Right, rl, rr
	case q.Right == nil:
		if phrase {
			return q.Left, ll, lr + q.Distance + rr
		}
		return q.Left, ll, lr
	case phrase:
		q.Distance += lr + rl
		return q, ll, rr
	}
	return q, 0, 0
}

// String is tsqueryout.
func (q *Query) String() string {
	var b strings.Builder
	if q != nil {
		q.write(&b, -1, false)
	}
	return b.String()
}

func (q *Query) write(b *strings.Builder, parent int, rightOfPhrase bool) {
	if q.Op == opValue {
		writeQuoted(b, q.Word)
		if q.Weights != 0 || q.Prefix {
			b.WriteByte(':')
		}
		if q.Prefix {
			b.WriteByte('*')
		}
		for w := 3; w >= 0; w-- {
			if q.Weights&(1<<w) != 0 {
				b.WriteByte("DCBA"[w])
			}
		}
		return
	}
	priority := opPriority[q.Op]
	enclose := priority < parent || q.Op == OpPhrase && rightOfPhrase
	if enclose {
		b.WriteString("( ")
	}
	switch q.Op {
	case OpNot:
		b.WriteByte('!')
	case OpAnd:
		q.Left.write(b, priority, false)
		b.WriteString(" & ")
	case OpOr:
		q.Left.write(b, priority, false)
		b.WriteString(" | ")
	case OpPhrase:
		q.Left.write(b, priority, false)
		if q.Distance == 1 {
			b.WriteString(" <-> ")
		} else {
			fmt.Fprintf(b, " <%d> ", q.Distance)
		}
	}
	q.Right.write(b, priority, q.Op == OpPhrase)
	if enclose {
		b.WriteString(" )")
	}
}

// Join makes a query of two; an empty one has no effect.
func Join(op QueryOp, a, b *Query, distance int) (*Query, error) {
	if op == OpPhrase && (distance < 0 || distance > maxPos) {
		return nil, distanceError()
	}
	switch {
	case a == nil:
		return b, nil
	case b == nil:
		return a, nil
	}
	return &Query{Op: op, Distance: distance, Left: a, Right: b}, nil
}

// Not is tsquery_not.
func (q *Query) Not() *Query {
	if q == nil {
		return nil
	}
	return &Query{Op: OpNot, Right: q}
}

// Nodes is numnode.
func (q *Query) Nodes() int {
	if q == nil {
		return 0
	}
	return 1 + q.Left.Nodes() + q.Right.Nodes()
}

// Tree is querytree: the part of the query that an index can use.
func (q *Query) Tree() string {
	if q == nil {
		return ""
	}
	if q = q.withoutNot(); q == nil {
		return "T"
	}
	return q.String()
}

// withoutNot is clean_NOT_intree.
func (q *Query) withoutNot() *Query {
	switch q.Op {
	case opValue:
		return q
	case OpNot:
		return nil
	}
	l, r := q.Left.withoutNot(), q.Right.withoutNot()
	switch {
	case l != nil && r != nil:
		return &Query{Op: q.Op, Distance: q.Distance, Left: l, Right: r}
	case q.Op == OpOr:
		return nil
	case l == nil:
		return r
	}
	return l
}

// Send is tsquerysend.
func (q *Query) Send() []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(q.Nodes()))
	var add func(*Query)
	add = func(q *Query) {
		switch {
		case q == nil:
			return
		case q.Op == opValue:
			prefix := byte(0)
			if q.Prefix {
				prefix = 1
			}
			b = append(append(append(b, 1, q.Weights, prefix), q.Word...), 0)
			return
		}
		b = append(b, 2, byte(q.Op))
		if q.Op == OpPhrase {
			b = binary.BigEndian.AppendUint16(b, uint16(q.Distance))
		}
		add(q.Right)
		add(q.Left)
	}
	add(q)
	return b
}

// ReceiveQuery is tsqueryrecv.
func ReceiveQuery(b []byte) (*Query, error) {
	fail := func(m string) error { return &Error{Code: "XX000", Message: m} }
	short := &Error{Code: "08P01", Message: "insufficient data left in message"}
	take := func(n int) ([]byte, bool) {
		if len(b) < n {
			return nil, false
		}
		out := b[:n]
		b = b[n:]
		return out, true
	}
	h, ok := take(4)
	if !ok {
		return nil, short
	}
	left := binary.BigEndian.Uint32(h)
	if left > 0x3fffffff/12 {
		return nil, fail("invalid size of tsquery")
	}
	if left == 0 {
		return nil, nil
	}
	size := 0
	var read func() (*Query, error)
	read = func() (*Query, error) {
		if left == 0 {
			return nil, fail("malformed tsquery: operand not found")
		}
		left--
		kind, ok := take(2)
		if !ok {
			return nil, short
		}
		switch kind[0] {
		case 1:
			prefix, ok := take(1)
			end := slices.Index(b, 0)
			if !ok || end < 0 {
				return nil, short
			}
			word, _ := take(end + 1)
			switch {
			case kind[1] > 0xF:
				return nil, fail("invalid tsquery: invalid weight bitmap")
			case end > maxWordLen:
				return nil, fail("invalid tsquery: operand too long")
			case size > maxVectorLen:
				return nil, fail("invalid tsquery: total operand length exceeded")
			}
			size += end + 1
			return &Query{Word: string(word[:end]), Weights: kind[1], Prefix: prefix[0] != 0}, nil
		case 2:
		default:
			return nil, fail(fmt.Sprintf("unrecognized tsquery node type: %d", int8(kind[0])))
		}
		q := &Query{Op: QueryOp(kind[1])}
		switch q.Op {
		case OpNot, OpAnd, OpOr:
		case OpPhrase:
			d, ok := take(2)
			if !ok {
				return nil, short
			}
			q.Distance = int(binary.BigEndian.Uint16(d))
		default:
			return nil, fail(fmt.Sprintf("invalid tsquery: unrecognized operator type %d", int8(kind[1])))
		}
		if left == 0 {
			return nil, fail("invalid pointer to right operand")
		}
		var err error
		if q.Right, err = read(); err == nil && q.Op != OpNot {
			q.Left, err = read()
		}
		return q, err
	}
	q, err := read()
	if err == nil && left > 0 {
		err = fail("malformed tsquery: extra nodes")
	}
	return q, err
}
