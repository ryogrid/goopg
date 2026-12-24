package parser

import "strings"

// operatorArgType is LEFTARG or RIGHTARG of CREATE OPERATOR. A type modifier is
// read and dropped, as in PostgreSQL.
func (p *parser) operatorArgType() string {
	start := p.idx
	t, err := p.parseColumnType()
	if err != nil {
		p.idx = start
		return ""
	}
	quote := func(s string) string {
		if s == strings.ToLower(s) && !strings.ContainsAny(s, `".`) {
			return s
		}
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	name := quote(t.Name)
	if t.Name == "char" && len(t.Args) == 0 {
		name = `"char"`
	}
	if t.Schema != "" {
		name = quote(t.Schema) + "." + name
	}
	if t.IsArray {
		name += "[]"
	}
	return name
}

// operatorSymbol is one operator token, as gram.y's all_Op.
func (p *parser) operatorSymbol() (name string, ok bool) {
	t := p.cur()
	if t.Kind != TokenOperator && (t.Kind != TokenSymbol || t.Value != "*") {
		return "", false
	}
	if t.Value == "=>" {
		return "", false
	}
	p.advance()
	if t.Value == "!=" {
		return "<>", true
	}
	return t.Value, true
}

// parseOperatorWithArgs is operator_with_argtypes; a missing operand is "none".
func (p *parser) parseOperatorWithArgs() (ObjectName, []string, error) {
	name, err := p.parseOperatorName()
	if err != nil {
		return name, nil, err
	}
	if !p.acceptSymbol("(") {
		return name, nil, p.errSyntaxAtCur()
	}
	var args []string
	for _, end := range []string{",", ")"} {
		if p.acceptIdentKeyword("none") {
			args = append(args, "none")
		} else {
			t := p.operatorArgType()
			if t == "" {
				return name, nil, p.errSyntaxAtCur()
			}
			args = append(args, t)
		}
		if !p.acceptSymbol(end) {
			return name, nil, p.errSyntaxAtCur()
		}
	}
	return name, args, nil
}

// operatorDefinition is the definition list of CREATE OPERATOR.
func (p *parser) operatorDefinition(ns *CompatNoopStmt) error {
	ns.ArgTypes = []string{"", ""}
	if !p.acceptSymbol("(") {
		return p.errSyntaxAtCur()
	}
	for {
		t := p.cur()
		if t.Kind != TokenIdent && t.Kind != TokenKeyword && t.Kind != TokenQuotedIdent {
			return p.errSyntaxAtCur()
		}
		p.advance()
		key := t.Value
		if t.Kind != TokenQuotedIdent {
			key = strings.ToLower(key)
		}
		hasValue := p.cur().Value == "=" && (p.cur().Kind == TokenSymbol || p.cur().Kind == TokenOperator)
		if hasValue {
			p.advance()
		}
		if err := p.operatorAttribute(ns, key, hasValue); err != nil {
			return err
		}
		if p.acceptSymbol(")") {
			return nil
		}
		if !p.acceptSymbol(",") {
			return p.errSyntaxAtCur()
		}
	}
}

func (p *parser) operatorAttribute(ns *CompatNoopStmt, key string, hasValue bool) error {
	start := p.cur().Pos
	name := func(dst *ObjectName, parse func() (ObjectName, error)) (err error) {
		*dst, err = parse()
		return err
	}
	switch key {
	case "merges", "hashes":
		on := true
		if hasValue {
			switch strings.ToLower(p.cur().Value) {
			case "true", "on", "1":
			case "false", "off", "0":
				on = false
			default:
				return &SyntaxError{Pos: p.cur().Pos, Message: key + " requires a Boolean value", Raw: true}
			}
			p.advance()
		}
		if key == "merges" {
			ns.OpCanMerge = on
		} else {
			ns.OpCanHash = on
		}
		return nil
	case "leftarg", "rightarg", "function", "procedure", "restrict", "join", "commutator", "negator":
		if !hasValue {
			return p.errSyntaxAtCur()
		}
	}
	switch key {
	case "leftarg", "rightarg":
		typ := p.operatorArgType()
		if p.cur().Pos == start {
			return p.errSyntaxAtCur()
		}
		if key == "leftarg" {
			ns.ArgTypes[0] = typ
		} else {
			ns.ArgTypes[1] = typ
		}
		return nil
	case "function", "procedure":
		return name(&ns.OpFuncName, p.parseObjectName)
	case "restrict":
		return name(&ns.OpRestrictFuncName, p.parseObjectName)
	case "join":
		return name(&ns.OpJoinFuncName, p.parseObjectName)
	case "commutator":
		return name(&ns.OpCommutatorName, p.parseOperatorRefName)
	case "negator":
		return name(&ns.OpNegatorName, p.parseOperatorRefName)
	case "sort1", "sort2", "ltcmp", "gtcmp":
		ns.OpCanMerge = true
	}
	// The value of an obsolete or unknown attribute.
	for depth := 0; hasValue; p.advance() {
		t := p.cur()
		if t.Kind == TokenEOF {
			return p.errSyntaxAtCur()
		}
		if t.Kind == TokenSymbol {
			if depth == 0 && (t.Value == "," || t.Value == ")") {
				return nil
			}
			if t.Value == "(" {
				depth++
			} else if t.Value == ")" {
				depth--
			}
		}
	}
	return nil
}
