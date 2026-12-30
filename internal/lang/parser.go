package lang

import (
	"fmt"
	"strconv"
	"time"
)

type parser struct {
	src    string
	tokens []Token
	pos    int
}

func ParseCell(src string) (*Cell, error) {
	tokens, err := Tokenize(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: src, tokens: tokens}
	cell := &Cell{}
	p.skipSep()
	for p.peek().Kind != TokEOF {
		stmt, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		cell.Stmts = append(cell.Stmts, stmt)
		// Expect statement separator or EOF.
		if p.peek().Kind == TokNewline || p.peek().Kind == TokSemi {
			p.skipSep()
		} else if p.peek().Kind != TokEOF {
			return nil, fmt.Errorf("%s: unexpected token %q after statement; separate statements with a newline or ';'", p.peek().Span, p.peek().Text)
		}
	}
	return cell, nil
}

func (p *parser) peek() Token {
	if p.pos >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[p.pos]
}

func (p *parser) peekAt(offset int) Token {
	idx := p.pos + offset
	if idx >= len(p.tokens) {
		return p.tokens[len(p.tokens)-1]
	}
	return p.tokens[idx]
}

func (p *parser) next() Token {
	t := p.peek()
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
	return t
}

func (p *parser) skipSep() {
	for p.peek().Kind == TokNewline || p.peek().Kind == TokSemi {
		p.next()
	}
}

func (p *parser) skipNewlines() {
	for p.peek().Kind == TokNewline {
		p.next()
	}
}

func (p *parser) parseStmt() (Stmt, error) {
	sp := p.peek().Span

	// Agent-gated DX hints for common Python/bash statement habits.
	if p.peek().Kind == TokIdent && p.peekAt(1).Kind != TokAssign && p.peekAt(1).Kind != TokDot && p.peekAt(1).Kind != TokLParen {
		switch p.peek().Text {
		case "for":
			return nil, fmt.Errorf("%s: seki has no 'for' loops; use `| map x => ...` or `| each x => ...`", sp)
		case "import":
			return nil, fmt.Errorf("%s: seki has no 'import' statements; json(), jsonl(), csv(), and tsv() are built in", sp)
		}
	}

	// Named L2 recipe definition: `fn name(p1, p2) { ... }`
	if p.peek().Kind == TokIdent && p.peek().Text == "fn" && p.peekAt(1).Kind == TokIdent && p.peekAt(2).Kind == TokLParen {
		return p.parseFnStmt()
	}

	// Optional `let` keyword alias for agent DX (`let h1 = ...`).
	if p.peek().Kind == TokIdent && p.peek().Text == "let" && p.peekAt(1).Kind == TokIdent && p.peekAt(2).Kind == TokAssign {
		p.next() // consume `let`
	}

	if p.peek().Kind == TokIdent && p.peekAt(1).Kind == TokAssign {
		nameTok := p.next()
		p.next() // consume '='
		expr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		return &AssignStmt{Span: sp, Name: nameTok.Text, Expr: expr}, nil
	}

	expr, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	return &ExprStmt{Span: sp, Expr: expr}, nil
}

func (p *parser) parseFnStmt() (*FnStmt, error) {
	fnTok := p.next() // consume `fn`
	nameTok := p.next()
	p.next() // consume '('
	p.skipNewlines()
	var params []string
	seen := make(map[string]bool)
	for p.peek().Kind != TokRParen {
		if p.peek().Kind == TokEOF {
			return nil, fmt.Errorf("%s: unclosed '(' in fn %s parameter list", fnTok.Span, nameTok.Text)
		}
		ptok := p.peek()
		if ptok.Kind != TokIdent {
			return nil, fmt.Errorf("%s: expected parameter name in fn %s, got %q", ptok.Span, nameTok.Text, ptok.Text)
		}
		if seen[ptok.Text] {
			return nil, fmt.Errorf("%s: duplicate parameter %q in fn %s", ptok.Span, ptok.Text, nameTok.Text)
		}
		seen[ptok.Text] = true
		params = append(params, ptok.Text)
		p.next()
		p.skipNewlines()
		if p.peek().Kind == TokComma {
			p.next()
			p.skipNewlines()
		} else if p.peek().Kind != TokRParen {
			return nil, fmt.Errorf("%s: expected ',' or ')' in fn %s parameter list, got %q", p.peek().Span, nameTok.Text, p.peek().Text)
		}
	}
	p.next() // consume ')'
	p.skipNewlines()
	if p.peek().Kind != TokLBrace {
		return nil, fmt.Errorf("%s: expected '{' to start fn %s body, got %q", p.peek().Span, nameTok.Text, p.peek().Text)
	}
	p.next() // consume '{'
	p.skipSep()
	var body []Stmt
	for p.peek().Kind != TokRBrace {
		if p.peek().Kind == TokEOF {
			return nil, fmt.Errorf("%s: unclosed '{' in fn %s body; add '}'", fnTok.Span, nameTok.Text)
		}
		stmt, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		if _, isNestedFn := stmt.(*FnStmt); isNestedFn {
			return nil, fmt.Errorf("%s: nested fn definitions are not allowed; define recipes at top level", stmt.Pos())
		}
		body = append(body, stmt)
		if p.peek().Kind == TokNewline || p.peek().Kind == TokSemi {
			p.skipSep()
		} else if p.peek().Kind != TokRBrace {
			return nil, fmt.Errorf("%s: unexpected token %q in fn %s body; separate statements with newline or ';'", p.peek().Span, p.peek().Text, nameTok.Text)
		}
	}
	endTok := p.next() // consume '}'
	if len(body) == 0 {
		return nil, fmt.Errorf("%s: fn %s body cannot be empty", fnTok.Span, nameTok.Text)
	}
	src := ""
	if fnTok.Offset >= 0 && endTok.Offset+len(endTok.Text) <= len(p.src) {
		src = p.src[fnTok.Offset : endTok.Offset+len(endTok.Text)]
	}
	return &FnStmt{
		Span:   fnTok.Span,
		Name:   nameTok.Text,
		Params: params,
		Body:   body,
		Source: src,
	}, nil
}

func (p *parser) parseExpr() (Expr, error) {
	return p.parseFallback()
}

func (p *parser) parseFallback() (Expr, error) {
	left, err := p.parsePipe()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind == TokQuestion {
		q := p.next()
		p.skipNewlines()
		right, err := p.parseFallback()
		if err != nil {
			return nil, err
		}
		return &FallbackExpr{Span: q.Span, Left: left, Right: right}, nil
	}
	return left, nil
}

func (p *parser) parsePipe() (Expr, error) {
	input, err := p.parseLambda()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TokPipe {
		return input, nil
	}
	pipe := &PipeExpr{Span: input.Pos(), Input: input}
	for p.peek().Kind == TokPipe {
		p.next() // consume '|'
		p.skipNewlines()
		stage, err := p.parsePipeStage()
		if err != nil {
			return nil, err
		}
		pipe.Stages = append(pipe.Stages, stage)
	}
	return pipe, nil
}

func (p *parser) parsePipeStage() (PipeStage, error) {
	verbTok := p.peek()
	if verbTok.Kind != TokIdent {
		return PipeStage{}, fmt.Errorf("%s: expected pipeline verb after '|', got %q", verbTok.Span, verbTok.Text)
	}
	p.next()
	stage := PipeStage{Span: verbTok.Span, Verb: verbTok.Text}

	// Allow parenthesized call syntax: `| tail(20)` or `| grep("OOM")`.
	if p.peek().Kind == TokLParen {
		args, err := p.parseArgList()
		if err != nil {
			return PipeStage{}, err
		}
		stage.Args = args
		return stage, nil
	}

	// Space-separated Nushell-style stage args until '|', '?', newline, ';', ')', ']', '}', EOF.
	for !p.atStageEnd() {
		// Keyword arg inside stage: key=val
		if p.peek().Kind == TokIdent && p.peekAt(1).Kind == TokAssign {
			keyTok := p.next()
			p.next() // '='
			valExpr, err := p.parseLambda()
			if err != nil {
				return PipeStage{}, err
			}
			stage.Args = append(stage.Args, Arg{Span: keyTok.Span, Name: keyTok.Text, Value: valExpr})
		} else {
			argExpr, err := p.parseLambda()
			if err != nil {
				return PipeStage{}, err
			}
			stage.Args = append(stage.Args, Arg{Span: argExpr.Pos(), Value: argExpr})
		}
		if p.peek().Kind == TokComma {
			p.next()
		}
	}
	return stage, nil
}

func (p *parser) atStageEnd() bool {
	switch p.peek().Kind {
	case TokEOF, TokNewline, TokSemi, TokPipe, TokQuestion, TokRParen, TokRBracket, TokRBrace:
		return true
	default:
		return false
	}
}

func (p *parser) parseLambda() (Expr, error) {
	if p.peek().Kind == TokIdent && p.peekAt(1).Kind == TokArrow {
		paramTok := p.next()
		p.next() // consume '=>'
		p.skipNewlines()
		body, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		return &LambdaExpr{Span: paramTok.Span, Param: paramTok.Text, Body: body}, nil
	}
	return p.parseOr()
}

func (p *parser) parseOr() (Expr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for {
		if p.peek().Kind == TokIdent && p.peek().Text == "or" {
			return nil, fmt.Errorf("%s: use '||' instead of 'or' in boolean expressions", p.peek().Span)
		}
		if p.peek().Kind != TokOr {
			break
		}
		tok := p.next()
		p.skipNewlines()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Span: tok.Span, Op: "||", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseAnd() (Expr, error) {
	left, err := p.parseComparison()
	if err != nil {
		return nil, err
	}
	for {
		if p.peek().Kind == TokIdent && p.peek().Text == "and" {
			return nil, fmt.Errorf("%s: use '&&' instead of 'and' in boolean expressions", p.peek().Span)
		}
		if p.peek().Kind != TokAnd {
			break
		}
		tok := p.next()
		p.skipNewlines()
		right, err := p.parseComparison()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Span: tok.Span, Op: "&&", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseComparison() (Expr, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	tok := p.peek()
	op := ""
	switch tok.Kind {
	case TokEq, TokNeq, TokLt, TokLte, TokGt, TokGte:
		op = tok.Text
	case TokIdent:
		if tok.Text == "contains" || tok.Text == "matches" {
			op = tok.Text
		} else if tok.Text == "not" && p.peekAt(1).Kind == TokIdent && (p.peekAt(1).Text == "contains" || p.peekAt(1).Text == "matches") {
			p.next() // consume "not"
			op = "not " + p.peek().Text
		}
	}
	if op == "" {
		return left, nil
	}
	p.next()
	right, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	return &BinaryExpr{Span: tok.Span, Op: op, Left: left, Right: right}, nil
}

func (p *parser) parseAdditive() (Expr, error) {
	left, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}
	for p.peek().Kind == TokPlus || p.peek().Kind == TokMinus {
		tok := p.next()
		right, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Span: tok.Span, Op: tok.Text, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseMultiplicative() (Expr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().Kind == TokStar || p.peek().Kind == TokSlash {
		tok := p.next()
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Span: tok.Span, Op: tok.Text, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseUnary() (Expr, error) {
	if p.peek().Kind == TokAt {
		atTok := p.next()
		nameTok := p.peek()
		if nameTok.Kind != TokIdent {
			return nil, fmt.Errorf("%s: expected effect class after '@' (ro, readonly, compensable, or irreversible), got %q", nameTok.Span, nameTok.Text)
		}
		p.next()
		var eff string
		switch nameTok.Text {
		case "ro", "readonly":
			eff = "@readonly"
		case "compensable":
			eff = "@compensable"
		case "irreversible":
			eff = "@irreversible"
		default:
			return nil, fmt.Errorf("%s: unknown effect annotation @%s; use @ro, @readonly, @compensable, or @irreversible", nameTok.Span, nameTok.Text)
		}
		operand, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &EffectExpr{Span: atTok.Span, Effect: eff, Expr: operand}, nil
	}
	if p.peek().Kind == TokBang || p.peek().Kind == TokMinus {
		tok := p.next()
		operand, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Span: tok.Span, Op: tok.Text, Expr: operand}, nil
	}
	return p.parsePostfix()
}

func (p *parser) parsePostfix() (Expr, error) {
	expr, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		switch p.peek().Kind {
		case TokDot:
			p.next()
			fieldTok := p.peek()
			if fieldTok.Kind != TokIdent {
				return nil, fmt.Errorf("%s: expected field or method name after '.', got %q", fieldTok.Span, fieldTok.Text)
			}
			p.next()
			expr = &FieldExpr{Span: fieldTok.Span, Object: expr, Field: fieldTok.Text}
		case TokLParen:
			args, err := p.parseArgList()
			if err != nil {
				return nil, err
			}
			expr = &CallExpr{Span: expr.Pos(), Callee: expr, Args: args}
		case TokLBracket:
			lb := p.next()
			var startExpr, endExpr Expr
			isSlice := false
			if p.peek().Kind == TokColon {
				isSlice = true
				p.next() // consume ':'
				if p.peek().Kind != TokRBracket {
					endExpr, err = p.parseExpr()
					if err != nil {
						return nil, err
					}
				}
			} else {
				firstExpr, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				if p.peek().Kind == TokColon {
					isSlice = true
					startExpr = firstExpr
					p.next() // consume ':'
					if p.peek().Kind != TokRBracket {
						endExpr, err = p.parseExpr()
						if err != nil {
							return nil, err
						}
					}
				} else {
					startExpr = firstExpr
				}
			}
			if p.peek().Kind != TokRBracket {
				return nil, fmt.Errorf("%s: expected ']' after index/slice expression", p.peek().Span)
			}
			p.next()
			if isSlice {
				expr = &SliceExpr{Span: lb.Span, Object: expr, Start: startExpr, End: endExpr}
			} else {
				expr = &IndexExpr{Span: lb.Span, Object: expr, Index: startExpr}
			}
		default:
			return expr, nil
		}
	}
}

func (p *parser) parseArgList() ([]Arg, error) {
	if p.peek().Kind != TokLParen {
		return nil, fmt.Errorf("%s: expected '('", p.peek().Span)
	}
	p.next()
	p.skipNewlines()
	var args []Arg
	for p.peek().Kind != TokRParen {
		if p.peek().Kind == TokEOF {
			return nil, fmt.Errorf("%s: unclosed '(' in argument list; add ')'", p.peek().Span)
		}
		if p.peek().Kind == TokIdent && p.peekAt(1).Kind == TokAssign {
			keyTok := p.next()
			p.next() // '='
			p.skipNewlines()
			valExpr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			args = append(args, Arg{Span: keyTok.Span, Name: keyTok.Text, Value: valExpr})
		} else {
			valExpr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			args = append(args, Arg{Span: valExpr.Pos(), Value: valExpr})
		}
		p.skipNewlines()
		if p.peek().Kind == TokComma {
			p.next()
			p.skipNewlines()
		} else if p.peek().Kind != TokRParen {
			return nil, fmt.Errorf("%s: expected ',' or ')' in argument list, got %q", p.peek().Span, p.peek().Text)
		}
	}
	p.next() // consume ')'
	return args, nil
}

func (p *parser) parsePrimary() (Expr, error) {
	tok := p.peek()
	switch tok.Kind {
	case TokIdent:
		p.next()
		switch tok.Text {
		case "true":
			return &BoolLit{Span: tok.Span, Value: true}, nil
		case "false":
			return &BoolLit{Span: tok.Span, Value: false}, nil
		case "null":
			return &NullLit{Span: tok.Span}, nil
		default:
			return &IdentExpr{Span: tok.Span, Name: tok.Text}, nil
		}
	case TokString:
		p.next()
		return &StringLit{Span: tok.Span, Value: tok.Text}, nil
	case TokInt:
		p.next()
		n, err := strconv.ParseInt(tok.Text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid integer %q", tok.Span, tok.Text)
		}
		return &IntLit{Span: tok.Span, Value: n}, nil
	case TokFloat:
		p.next()
		f, err := strconv.ParseFloat(tok.Text, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid float %q", tok.Span, tok.Text)
		}
		return &FloatLit{Span: tok.Span, Value: f}, nil
	case TokDuration:
		p.next()
		d, err := time.ParseDuration(tok.Text)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid duration literal %q; use e.g. 500ms, 30s, 2m, 1h", tok.Span, tok.Text)
		}
		return &DurationLit{Span: tok.Span, Text: tok.Text, Value: d}, nil
	case TokLParen:
		p.next()
		p.skipNewlines()
		inner, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		p.skipNewlines()
		if p.peek().Kind != TokRParen {
			return nil, fmt.Errorf("%s: expected ')' to close expression", p.peek().Span)
		}
		p.next()
		return inner, nil
	case TokLBracket:
		return p.parseListLit()
	case TokLBrace:
		return p.parseRecordLit()
	default:
		return nil, fmt.Errorf("%s: unexpected token %q in expression", tok.Span, tok.Text)
	}
}

func (p *parser) parseListLit() (Expr, error) {
	lb := p.next()
	p.skipNewlines()
	var items []Expr
	for p.peek().Kind != TokRBracket {
		if p.peek().Kind == TokEOF {
			return nil, fmt.Errorf("%s: unclosed '[' in list literal; add ']'", lb.Span)
		}
		item, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		p.skipNewlines()
		if p.peek().Kind == TokComma {
			p.next()
			p.skipNewlines()
		} else if p.peek().Kind != TokRBracket {
			return nil, fmt.Errorf("%s: expected ',' or ']' in list literal, got %q", p.peek().Span, p.peek().Text)
		}
	}
	p.next()
	return &ListLit{Span: lb.Span, Items: items}, nil
}

func (p *parser) parseRecordLit() (Expr, error) {
	lb := p.next()
	p.skipNewlines()
	var entries []RecordEntry
	for p.peek().Kind != TokRBrace {
		if p.peek().Kind == TokEOF {
			return nil, fmt.Errorf("%s: unclosed '{' in record literal; add '}'", lb.Span)
		}
		keyTok := p.peek()
		if keyTok.Kind != TokIdent && keyTok.Kind != TokString {
			return nil, fmt.Errorf("%s: expected field name in record literal, got %q", keyTok.Span, keyTok.Text)
		}
		p.next()
		if p.peek().Kind != TokColon {
			return nil, fmt.Errorf("%s: expected ':' after record key %q", p.peek().Span, keyTok.Text)
		}
		p.next()
		p.skipNewlines()
		valExpr, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		entries = append(entries, RecordEntry{Key: keyTok.Text, Value: valExpr})
		p.skipNewlines()
		if p.peek().Kind == TokComma {
			p.next()
			p.skipNewlines()
		} else if p.peek().Kind != TokRBrace {
			return nil, fmt.Errorf("%s: expected ',' or '}' in record literal, got %q", p.peek().Span, p.peek().Text)
		}
	}
	p.next()
	return &RecordLit{Span: lb.Span, Entries: entries}, nil
}
