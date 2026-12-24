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
func (p *bodyParser) parseForeach() (*ForeachStmt, error) {
	s := &ForeachStmt{pos: p.advance().Pos}
	for {
		if !p.isPLVarNameToken(p.cur()) {
			return nil, p.errAtCur("loop variable of FOREACH must be a known variable or list of variables")
		}
		s.Targets = append(s.Targets, p.advance().Value)
		if !p.acceptSymbol(",") {
			break
		}
	}
	if err := p.checkAssignable(s.pos, s.Targets...); err != nil {
		return nil, err
	}
	if isWord(p.cur(), "slice") {
		p.advance()
		n, err := strconv.Atoi(p.cur().Value)
		if err != nil {
			return nil, p.errAtCur("syntax error at or near %q", p.cur().Value)
		}
		s.Slice = n
		p.advance()
	}
	if _, err := p.expectKeyword(parser.KwIn); err != nil {
		return nil, err
	}
	if !isWord(p.cur(), "array") {
		return nil, p.errAtCur("syntax error at or near %q", p.cur().Value)
	}
	p.advance()
	var err error
	if s.Array, err = p.scanExprToKeyword("FOREACH expression", parser.KwLoop); err != nil {
		return nil, err
	}
	p.advance() // LOOP
	if s.Body, err = p.parseStmtList(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwLoop); err != nil {
		return nil, err
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate FOREACH statement")
	}
	return s, nil
}
