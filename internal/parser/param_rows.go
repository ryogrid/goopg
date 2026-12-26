package parser

import "strconv"

// A bulk INSERT, as a foreign table makes it, has thousands of rows of
// parameters, `($1, $2), ($3, $4), …`. The grammar takes a dozen reductions
// for each of them, so all rows but the first are read here.

// cutParamRows takes the rows after the first out of an INSERT whose VALUES
// are only parameters and DEFAULT. It returns the tokens unchanged for any
// other statement.
func cutParamRows(toks []Token) ([]Token, [][]Expr) {
	if len(toks) < 64 || !eqFold(toks[0].Value, "insert") || !isWordTok(toks[0]) {
		return toks, nil
	}
	at, depth := 0, 0
	for i, t := range toks {
		if t.Kind == TokenSymbol && t.Value == "(" {
			depth++
		} else if t.Kind == TokenSymbol && t.Value == ")" {
			depth--
		} else if depth == 0 && t.Kind == TokenKeyword && eqFold(t.Value, "values") {
			at = i + 1
			break
		} else if t.Kind == TokenKeyword && eqFold(t.Value, "select") {
			return toks, nil
		}
	}
	symbol := func(i int, s string) bool {
		return i < len(toks) && toks[i].Kind == TokenSymbol && toks[i].Value == s
	}
	if at == 0 {
		return toks, nil
	}
	params := make([]ParamRef, 0, (len(toks)-at)/2)
	var rows [][]Expr
	first, width := 0, 0 // the end of the first row and its length
	i := at
	for {
		if !symbol(i, "(") {
			return toks, nil
		}
		row := make([]Expr, 0, width)
		for {
			i++
			if i >= len(toks) {
				return toks, nil
			}
			switch t := toks[i]; {
			case t.Kind == TokenParam && len(t.Value) <= 5:
				n, err := strconv.Atoi(t.Value)
				if err != nil {
					return toks, nil
				}
				params = append(params, ParamRef{pos: t.Pos, Number: n})
				row = append(row, &params[len(params)-1])
			case t.Kind == TokenKeyword && eqFold(t.Value, "default"):
				row = append(row, NewDefaultMarker(t.Pos))
			default:
				return toks, nil
			}
			i++
			if symbol(i, ")") {
				i++
				break
			}
			if !symbol(i, ",") {
				return toks, nil
			}
		}
		if first == 0 {
			first, width = i, len(row)
		} else {
			rows = append(rows, row)
		}
		if !symbol(i, ",") {
			break
		}
		i++
	}
	// What follows has to leave the rows an operand of nothing else.
	if len(rows) == 0 || i < len(toks) && toks[i].Kind != TokenEOF && !symbol(i, ";") &&
		(toks[i].Kind != TokenKeyword || !eqFold(toks[i].Value, "on") && !eqFold(toks[i].Value, "returning")) {
		return toks, nil
	}
	return append(toks[:first:first], toks[i:]...), rows
}

// addParamRows gives the parsed statement the rows of cutParamRows.
func addParamRows(stmts []Stmt, rows [][]Expr) bool {
	if len(stmts) != 1 {
		return false
	}
	x, ok := stmts[0].(*InsertStmt)
	if !ok || len(x.Rows) != 1 {
		return false
	}
	x.Rows = append(x.Rows, rows...)
	return true
}
