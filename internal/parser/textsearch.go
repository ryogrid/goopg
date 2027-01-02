package parser

import "strings"

// parseCreateTextSearch reads what follows CREATE TEXT SEARCH.
func (p *parser) parseCreateTextSearch(pos int) (Stmt, error) {
	var kind string
	for _, k := range []string{"dictionary", "configuration", "parser", "template"} {
		if p.acceptIdentKeyword(k) {
			kind = k
			break
		}
	}
	if kind == "" {
		return nil, p.errSyntaxAtCur()
	}
	name, err := p.parseObjectName()
	if err != nil {
		return nil, err
	}
	s := &CompatNoopStmt{pos: pos, Tag: "CREATE TEXT SEARCH " + strings.ToUpper(kind), ObjType: "text search " + kind, ObjName: name}
	options, err := p.parseTSOptions()
	if err != nil {
		return nil, err
	}
	for _, opt := range options {
		switch {
		case !opt.HasValue:
			s.TSDictOptions = append(s.TSDictOptions, opt.TSDictOption)
		case kind == "dictionary" && opt.Key == "template":
			s.TSDictTemplate = opt.name
		case kind == "configuration" && opt.Key == "parser":
			s.TSConfigParser = opt.name
		case kind == "configuration" && opt.Key == "copy":
			s.TSConfigCopySource = opt.name
		case kind == "parser" || kind == "template":
			opt.Func = opt.name
			s.TSDictOptions = append(s.TSDictOptions, opt.TSDictOption)
		default:
			s.TSDictOptions = append(s.TSDictOptions, opt.TSDictOption)
		}
	}
	return s, nil
}

// tsOption is an element of a definition. name is its value read as the name of an object.
type tsOption struct {
	TSDictOption
	name ObjectName
}

// parseTSOptions reads a definition of gram.y, "(" key [ = value ] [, ...] ")".
func (p *parser) parseTSOptions() ([]tsOption, error) {
	if !p.acceptSymbol("(") {
		return nil, p.errSyntaxAtCur()
	}
	var options []tsOption
	for {
		key := p.cur()
		if key.Kind != TokenIdent && key.Kind != TokenQuotedIdent && key.Kind != TokenKeyword {
			return nil, p.errSyntaxAtCur()
		}
		p.advance()
		opt := tsOption{TSDictOption: TSDictOption{Key: identText(key)}}
		if c := p.cur(); (c.Kind == TokenSymbol || c.Kind == TokenOperator) && c.Value == "=" {
			p.advance()
			if err := p.parseTSOptionValue(&opt); err != nil {
				return nil, err
			}
		}
		options = append(options, opt)
		if p.acceptSymbol(",") {
			continue
		}
		if !p.acceptSymbol(")") {
			return nil, p.errSyntaxAtCur()
		}
		return options, nil
	}
}

func (p *parser) parseTSOptionValue(opt *tsOption) error {
	opt.HasValue = true
	sign := ""
	if c := p.cur(); (c.Kind == TokenSymbol || c.Kind == TokenOperator) && (c.Value == "-" || c.Value == "+") {
		sign = strings.TrimPrefix(c.Value, "+")
		p.advance()
		if k := p.cur().Kind; k != TokenIntLit && k != TokenNumericLit {
			return p.errSyntaxAtCur()
		}
	}
	switch v := p.cur(); v.Kind {
	case TokenIntLit, TokenNumericLit:
		opt.Value, opt.IsNumeric = sign+v.Value, true
		p.advance()
	case TokenStringLit:
		opt.Value, opt.name = v.Value, ObjectName{pos: v.Pos, Name: v.Value}
		p.advance()
	default:
		name, err := p.parseTSObjectNameLoose()
		if err != nil {
			return p.errSyntaxAtCur()
		}
		opt.Value, opt.name = name.String(), name
	}
	return nil
}

// parseAlterTextSearch reads what follows ALTER TEXT SEARCH.
func (p *parser) parseAlterTextSearch(pos int) (Stmt, error) {
	switch {
	case p.acceptIdentKeyword("configuration"):
		return p.parseAlterTSConfig(pos)
	case p.acceptIdentKeyword("dictionary"):
	default: // PARSER and TEMPLATE do nothing
		return p.parseSkipToSemicolon(pos)
	}
	name, err := p.parseObjectName()
	if err != nil {
		return nil, err
	}
	s := &AlterTSDictStmt{pos: pos, DictName: name}
	if c := p.cur(); c.Kind == TokenSymbol && c.Value == "(" {
		options, err := p.parseTSOptions()
		if err != nil {
			return nil, err
		}
		s.Action = "options"
		for _, opt := range options {
			s.Options = append(s.Options, opt.TSDictOption)
		}
		return s, nil
	}
	s.Action, err = p.parseTSObjectChange(&s.NewName, &s.NewOwner, &s.NewSchema)
	return s, err
}

// parseTSObjectChange reads RENAME TO, OWNER TO or SET SCHEMA.
func (p *parser) parseTSObjectChange(name, owner, schema *string) (action string, err error) {
	var into *string
	switch {
	case p.acceptIdentKeyword("rename"):
		action, into = "rename", name
	case p.acceptIdentKeyword("owner"):
		action, into = "owner", owner
	case p.acceptKeyword(KwSet) || p.acceptIdentKeyword("set"):
		if !p.acceptIdentKeyword("schema") {
			return "", p.errSyntaxAtCur()
		}
		action, into = "setschema", schema
	default:
		return "", p.errSyntaxAtCur()
	}
	if action != "setschema" {
		if _, err := p.expectKeyword(KwTo); err != nil {
			return "", err
		}
	}
	if action == "owner" && p.acceptIdentKeyword("current_user", "session_user", "current_role") {
		*into = "current_user"
		return action, nil
	}
	tok, err := p.parseIdent()
	*into = identText(tok)
	return action, err
}

func (p *parser) parseAlterTSConfig(pos int) (Stmt, error) {
	name, err := p.parseObjectName()
	if err != nil {
		return nil, err
	}
	s := &AlterTSConfigStmt{pos: pos, ConfigName: name}
	alter := false
	switch {
	case p.acceptKeyword(KwAdd):
		s.Action = "addmapping"
	case p.acceptKeyword(KwDrop):
		s.Action = "dropmapping"
	case p.acceptKeyword(KwAlter):
		s.Action, alter = "altermapping", true
	default:
		s.Action, err = p.parseTSObjectChange(&s.NewName, &s.NewOwner, &s.NewSchema)
		return s, err
	}
	if !p.acceptIdentKeyword("mapping") {
		return nil, p.errSyntaxAtCur()
	}
	if s.Action == "dropmapping" && p.acceptKeyword(KwIf) {
		if _, err := p.expectKeyword(KwExists); err != nil {
			return nil, err
		}
		s.IfExists = true
	}
	if p.acceptKeyword(KwFor) {
		for {
			tok, err := p.parseIdent()
			if err != nil {
				return nil, err
			}
			s.TokenTypes = append(s.TokenTypes, identText(tok))
			if !p.acceptSymbol(",") {
				break
			}
		}
	} else if !alter {
		return nil, p.errSyntaxAtCur()
	}
	if s.Action == "dropmapping" {
		return s, nil
	}
	if alter && p.acceptKeyword(KwReplace) {
		s.Action = "replacedict"
		if s.OldDict, err = p.parseObjectName(); err != nil {
			return nil, err
		}
	} else if len(s.TokenTypes) == 0 {
		return nil, p.errSyntaxAtCur()
	}
	if !p.acceptKeyword(KwWith) {
		return nil, p.errSyntaxAtCur()
	}
	if s.Action == "replacedict" {
		s.NewDict, err = p.parseObjectName()
		return s, err
	}
	for {
		dict, err := p.parseObjectName()
		if err != nil {
			return nil, err
		}
		s.Dictionaries = append(s.Dictionaries, dict)
		if !p.acceptSymbol(",") {
			return s, nil
		}
	}
}
