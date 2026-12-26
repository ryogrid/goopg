// Package tsearch is the full text search of PostgreSQL: the default parser, the
// dictionaries, and the types tsvector and tsquery (src/backend/tsearch, utils/adt/ts*.c).
// It knows no catalog: the caller gives it a Config.
package tsearch

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Error is an error of the statement.
type Error struct{ Code, Message, Detail string }

func (e *Error) Error() string { return e.Message }

type (
	parserState uint8
	parserTest  uint8
	parserFlags uint8
)

const (
	always parserTest = iota
	isEOF
	iseqC
	isalnum
	isnotalnum
	isalpha
	isdigit
	isxdigit
	isspace
	isasclet
	isspecial
	isurlchar
	isstophost
	isignore
	ishost
	isURLPath
)

const aNext parserFlags = 0

const (
	aBingo parserFlags = 1 << iota
	aPop
	aPush
	aRerun
	aClear
	aMerge
	aClrall
)

const (
	specialTags = iota + 1
	specialFURL
	specialHyphen
	specialVerVersion
)

// parserRule is TParserStateActionItem.
type parserRule struct {
	test    parserTest
	c       byte
	flags   parserFlags
	to      parserState
	token   int
	special uint8
}

// Token types that the code asks for.
const (
	tokenHost    = 6
	tokenURLPath = 18
)

// position is TParserPosition. pushed is the number of the rule that pushed it, plus 1.
type position struct {
	at, charLen       int
	tokenLen, tokenCh int
	state             parserState
	pushed            int
	prev              *position
}

// Parser splits a text into tokens.
type Parser struct {
	text             string
	pos              *position
	ignore, wantHost bool
	token            int // where it starts
	tokenLen         int
	kind             int
}

func NewParser(text string) *Parser { return &Parser{text: text, pos: &position{}} }

// Next returns the next token and its type, or 0 at the end.
func (p *Parser) Next() (kind int, token string) {
	if !p.get() {
		return 0, ""
	}
	return p.kind, p.text[p.token : p.token+p.tokenLen]
}

func (p *Parser) push(state parserState) {
	q := *p.pos
	q.prev, q.pushed, q.state = p.pos, 0, state
	p.pos = &q
}

// get is TParserGet.
func (p *Parser) get() bool {
	if p.pos.at >= len(p.text) {
		return false
	}
	p.token, p.pos.pushed = p.pos.at, 0
	var rule *parserRule
	for p.pos.at <= len(p.text) {
		_, p.pos.charLen = utf8.DecodeRuneInString(p.text[p.pos.at:])
		// After a pop the test after the one that pushed is next.
		rules, i := parserTable[p.pos.state], p.pos.pushed
		p.pos.pushed = 0
		for rules[i].test != always && !p.holds(rules[i].test, rules[i].c) {
			i++
		}
		rule = &rules[i]
		p.runSpecial(rule.special)
		pos := p.pos
		if rule.flags&aBingo != 0 {
			p.tokenLen, p.kind = pos.tokenLen, rule.token
			pos.tokenLen, pos.tokenCh = 0, 0
		}
		switch {
		case rule.flags&aPop != 0:
			p.pos = pos.prev
		case rule.flags&aPush != 0:
			pos.pushed = i + 1
			p.push(pos.state)
		case rule.flags&aClear != 0:
			pos.prev = pos.prev.prev
		case rule.flags&aClrall != 0:
			pos.prev = nil
		case rule.flags&aMerge != 0:
			p.pos = pos.prev
			p.pos.at, p.pos.charLen = pos.at, pos.charLen
			p.pos.tokenLen, p.pos.tokenCh = pos.tokenLen, pos.tokenCh
		}
		pos = p.pos
		if rule.to != sNull {
			pos.state = rule.to
		}
		if rule.flags&aBingo != 0 || pos.at >= len(p.text) && rule.flags&aRerun == 0 {
			break
		}
		if rule.flags&(aRerun|aPop) != 0 {
			continue
		}
		if pos.charLen > 0 {
			pos.at += pos.charLen
			pos.tokenLen += pos.charLen
			pos.tokenCh++
		}
	}
	return rule != nil && rule.flags&aBingo != 0
}

// holds tells whether the current character passes a test (the p_is functions).
func (p *Parser) holds(test parserTest, c byte) bool {
	pos := p.pos
	switch test {
	case isEOF:
		return pos.charLen == 0
	case isstophost:
		want := p.wantHost
		p.wantHost = false
		return want
	case isignore:
		return p.ignore
	case ishost:
		sub := NewParser(p.text[pos.at:])
		sub.wantHost = true
		return p.take(sub, tokenHost)
	case isURLPath:
		sub := NewParser(p.text[pos.at:])
		sub.push(sInURLPathFirst)
		return p.take(sub, tokenURLPath)
	}
	if pos.charLen == 0 {
		return test == isnotalnum
	}
	b := p.text[pos.at]
	if b < utf8.RuneSelf {
		letter := b|0x20 >= 'a' && b|0x20 <= 'z'
		digit := b >= '0' && b <= '9'
		switch test {
		case iseqC:
			return b == c
		case isalnum:
			return letter || digit
		case isnotalnum:
			return !letter && !digit
		case isalpha, isasclet:
			return letter
		case isdigit:
			return digit
		case isxdigit:
			return digit || letter && b|0x20 <= 'f'
		case isspace:
			return b == ' ' || b >= '\t' && b <= '\r'
		case isurlchar: // what RFC 3986 allows
			return b > ' ' && b < 0x7F && strings.IndexByte("\"<>\\^`{|}", b) < 0
		}
		return false // no ASCII character has no width but 0
	}
	r, _ := utf8.DecodeRuneInString(p.text[pos.at:])
	switch test {
	case isalnum, isalpha:
		return isWideAlpha(r)
	case isnotalnum:
		return !isWideAlpha(r)
	case isspace:
		return unicode.IsSpace(r) && r != 0x85 && r != 0xA0 && r != 0x2007 && r != 0x202F
	case isspecial:
		return isZeroWidth(r) || isStrangeLetter(r)
	}
	return false
}

// isWideAlpha is iswalpha of glibc for a character that is not ASCII. Digits of other
// scripts are letters for it.
func isWideAlpha(r rune) bool {
	return unicode.In(r, unicode.L, unicode.Nl, unicode.Nd, unicode.Other_Alphabetic)
}

func isZeroWidth(r rune) bool {
	_, found := slices.BinarySearchFunc(nonspacing, r, func(x [2]rune, r rune) int {
		switch {
		case r < x[0]:
			return 1
		case r > x[1]:
			return -1
		}
		return 0
	})
	return found
}

func isStrangeLetter(r rune) bool {
	_, found := slices.BinarySearch(strangeLetters, r)
	return found
}

// take moves over the first token of sub, which starts here, if it is of the kind.
func (p *Parser) take(sub *Parser, kind int) bool {
	if !sub.get() || sub.kind != kind {
		return false
	}
	pos := p.pos
	pos.at += sub.tokenLen
	pos.tokenLen += sub.tokenLen
	pos.tokenCh += utf8.RuneCountInString(sub.text[:sub.tokenLen])
	pos.charLen = sub.pos.charLen
	return true
}

func (p *Parser) runSpecial(special uint8) {
	pos := p.pos
	switch special {
	case specialTags: // the text of a script or style is no text
		switch tag := p.text[p.token:min(pos.at+pos.charLen, len(p.text))]; pos.tokenCh {
		case 8:
			if hasPrefixFold(tag, "</script") {
				p.ignore = false
			}
		case 7:
			if hasPrefixFold(tag, "</style") {
				p.ignore = false
			} else if hasPrefixFold(tag, "<script") {
				p.ignore = true
			}
		case 6:
			if hasPrefixFold(tag, "<style") {
				p.ignore = true
			}
		}
	case specialFURL:
		p.wantHost = true
		pos.at -= pos.tokenLen
	case specialHyphen:
		pos.at -= pos.tokenLen
	case specialVerVersion:
		pos.at -= pos.tokenLen
		pos.tokenLen, pos.tokenCh = 0, 0
	}
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}
