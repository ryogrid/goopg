// Package regex is PostgreSQL's regular expression engine (Henry Spencer's
// package, postgres/src/backend/regex) in Go. The functions keep the names
// they have there, so that both can be read side by side. Differences:
//
//   - Errors of compilation and execution travel as a panic with a regError up
//     to Compile and Exec; the C code tests a field after every step.
//   - The storage of states, arcs and trees belongs to the garbage collector;
//     its size is still counted, since it is what limits a pattern.
//   - A text that is pure ASCII is matched as it is, without widening.
//   - The automatons built while matching stay with the compiled expression
//     and serve the next execution.
//
// The notice of the original:
//
// Copyright (c) 1998, 1999 Henry Spencer.  All rights reserved.
//
// Development of this software was funded, in part, by Cray Research Inc.,
// UUNET Communications Services Inc., Sun Microsystems Inc., and Scriptics
// Corporation, none of whom are responsible for the results.  The author
// thanks all of them.
//
// Redistribution and use in source and binary forms -- with or without
// modification -- are permitted for any purpose, provided that
// redistributions in source form retain this entire copyright notice and
// indicate the origin and nature of any modifications.
//
// I'd appreciate being given credit for this package in the documentation
// of software which uses it, but that is not a requirement.
//
// THIS SOFTWARE IS PROVIDED “AS IS” AND ANY EXPRESS OR IMPLIED WARRANTIES,
// INCLUDING, BUT NOT LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY
// AND FITNESS FOR A PARTICULAR PURPOSE ARE DISCLAIMED.  IN NO EVENT SHALL
// HENRY SPENCER BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL,
// EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO,
// PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS;
// OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY,
// WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR
// OTHERWISE) ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF
// ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
package regex

import (
	"errors"
	"sync"
	"unicode/utf8"
)

type (
	chr   = int32
	color = int16
)

// Compile flags (regex.h).
const (
	Basic    = 0o000000
	Extended = 0o000001
	advF     = 0o000002
	Advanced = 0o000003
	Quote    = 0o000004
	ICase    = 0o000010
	NoSub    = 0o000020
	Expanded = 0o000040
	NLStop   = 0o000100
	NLAnch   = 0o000200
	Newline  = 0o000300
)

// Facts about a pattern (re_info in regex.h). The others are only of interest
// to the test suite of the original.
const (
	uBackref    = 0o000001
	uEmptyMatch = 0o004000
	uImpossible = 0o010000
)

// Error codes (regex.h).
type errCode int

const (
	regBadPat   errCode = 2
	regECollate errCode = 3
	regECtype   errCode = 4
	regEEscape  errCode = 5
	regESubreg  errCode = 6
	regEBrack   errCode = 7
	regEParen   errCode = 8
	regEBrace   errCode = 9
	regBadBr    errCode = 10
	regERange   errCode = 11
	regBadRpt   errCode = 13
	regAssert   errCode = 15
	regInvArg   errCode = 16
	regBadOpt   errCode = 18
	regETooBig  errCode = 19
	regEColors  errCode = 20
)

// The texts of regerrs.h.
var errText = map[errCode]string{
	regBadPat:   "invalid regexp (reg version 0.8)",
	regECollate: "invalid collating element",
	regECtype:   "invalid character class",
	regEEscape:  "invalid escape \\ sequence",
	regESubreg:  "invalid backreference number",
	regEBrack:   "brackets [] not balanced",
	regEParen:   "parentheses () not balanced",
	regEBrace:   "braces {} not balanced",
	regBadBr:    "invalid repetition count(s)",
	regERange:   "invalid character range",
	regBadRpt:   "quantifier operand invalid",
	regAssert:   "\"cannot happen\" -- you found a bug",
	regInvArg:   "invalid argument to regex function",
	regBadOpt:   "invalid embedded option",
	regETooBig:  "regular expression is too complex",
	regEColors:  "too many colors",
}

// regError is an error of the engine, with the text of pg_regerror.
type regError struct{ code errCode }

func (e *regError) Error() string { return errText[e.code] }

// IsRegexError tells an error of the engine from one of an interrupt.
func IsRegexError(err error) bool {
	var re *regError
	return errors.As(err, &re)
}

func fail(code errCode) { panic(&regError{code}) }

// Interrupter tells whether the work is to be given up; a context.Context is one.
type Interrupter interface{ Err() error }

// interrupted carries the error of a query that was cancelled while the engine
// was at work.
type interrupted struct{ err error }

func recoverError(err *error) {
	switch r := recover().(type) {
	case nil:
	case *regError:
		*err = r
	case interrupted:
		*err = r.err
	default:
		panic(r)
	}
}

// Regex is a compiled expression (regex_t with its struct guts). It can be used
// by several goroutines at the same time.
type Regex struct {
	NSub    int // number of capturing parentheses
	flags   int
	info    int
	tree    *subre
	search  cnfa // for the fast preliminary search
	ntree   int  // number of subres, plus one
	cm      *colormap
	lacons  []*subre // lookaround constraints; slot 0 is not used
	ctype   *Ctype
	lit     literal
	size    int
	matcher sync.Pool // *matcher
}

// Size is about the memory that the compiled expression takes.
func (re *Regex) Size() int { return re.size }

func (re *Regex) measure() int {
	size := 4096 + re.search.size()
	var tree func(t *subre)
	tree = func(t *subre) {
		if t != nil {
			size += 128 + t.cnfa.size()
			tree(t.child)
			tree(t.sibling)
		}
	}
	tree(re.tree)
	for _, l := range re.lacons {
		tree(l)
	}
	return size
}

func (c *cnfa) size() int {
	n := 24 * len(c.states)
	for _, arcs := range c.states {
		n += 8 * len(arcs)
	}
	return n
}

// Span is a match in characters; both are -1 for a group that took no part.
type Span struct{ So, Eo int }

// Text is a string prepared for matching. Positions count characters.
type Text struct {
	s    string // the text, when it is pure ASCII
	r    []chr  // otherwise its characters
	wide bool
	n    int
	orig string
	off  []int // byte offset of every character of a wide text, made on demand
}

// NewText prepares s, which must be valid in the encoding of the database.
func NewText(s string) *Text {
	t := &Text{}
	t.set(s)
	return t
}

func isASCII(s string) bool {
	for ; len(s) >= 8; s = s[8:] {
		if (uint64(s[0])|uint64(s[1])<<8|uint64(s[2])<<16|uint64(s[3])<<24|
			uint64(s[4])<<32|uint64(s[5])<<40|uint64(s[6])<<48|uint64(s[7])<<56)&0x8080808080808080 != 0 {
			return false
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func (t *Text) set(s string) {
	t.orig, t.off = s, nil
	if t.wide = !isASCII(s); !t.wide {
		t.s, t.n = s, len(s)
		return
	}
	t.r = t.r[:0]
	for _, c := range s {
		t.r = append(t.r, c)
	}
	t.n = len(t.r)
}

// Len is the length in characters.
func (t *Text) Len() int { return t.n }

// Slice gives the characters from so up to eo.
func (t *Text) Slice(so, eo int) string {
	if !t.wide {
		return t.orig[so:eo]
	}
	if t.off == nil {
		t.off = make([]int, 0, t.n+1)
		for i := range t.orig {
			t.off = append(t.off, i)
		}
		t.off = append(t.off, len(t.orig))
	}
	return t.orig[t.off[so]:t.off[eo]]
}

func (t *Text) at(i int) chr {
	if t.wide {
		return t.r[i]
	}
	return chr(t.s[i])
}
