package plpgsql

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

func isWord(t parser.Token, word string) bool {
	return (t.Kind == parser.TokenIdent || t.Kind == parser.TokenKeyword) && strings.EqualFold(t.Value, word)
}

// parseForeach is stmt_foreach_a of pl_gram.y.
func (p *bodyParser) parseForeach(label string) (*ForeachStmt, error) {
	s := &ForeachStmt{pos: p.advance().Pos, Label: label}
	names, positions := p.nameList()
	for i, name := range names {
		if d, _ := p.variable(name); d == nil && p.outer != nil && len(names) == 1 {
			names = nil
			break
		}
		t, err := p.targetName(positions[i], name)
		if err != nil {
			return nil, err
		}
		s.Targets = append(s.Targets, t)
	}
	if names == nil {
		return nil, &SyntaxError{Pos: positions[0], Code: "42601", Message: "loop variable of FOREACH must be a known variable or list of variables"}
	}
	if isWord(p.cur(), "slice") {
		p.advance()
		n, err := strconv.Atoi(p.cur().Value)
		if err != nil {
			return nil, p.unexpected()
		}
		s.Slice = n
		p.advance()
	}
	if _, err := p.expectKeyword(parser.KwIn); err != nil {
		return nil, err
	}
	if !isWord(p.cur(), "array") {
		return nil, p.unexpected()
	}
	p.advance()
	var err error
	if s.Array, err = p.scanExprToKeyword(parser.KwLoop); err != nil {
		return nil, err
	}
	p.advance() // LOOP
	s.Body, err = p.parseLoopBody(label)
	return s, err
}
