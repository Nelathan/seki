package lang

import (
	"fmt"
	"strings"
	"unicode"
)

type TokenKind int

const (
	TokEOF TokenKind = iota
	TokNewline
	TokSemi
	TokIdent
	TokString
	TokInt
	TokFloat
	TokDuration
	TokAt       // @
	TokPipe     // |
	TokQuestion // ?
	TokAssign   // =
	TokArrow    // =>
	TokEq       // ==
	TokNeq      // !=
	TokLt       // <
	TokLte      // <=
	TokGt       // >
	TokGte      // >=
	TokAnd      // &&
	TokOr       // ||
	TokBang     // !
	TokPlus     // +
	TokMinus    // -
	TokStar     // *
	TokSlash    // /
	TokDot      // .
	TokComma    // ,
	TokColon    // :
	TokLParen   // (
	TokRParen   // )
	TokLBracket // [
	TokRBracket // ]
	TokLBrace   // {
	TokRBrace   // }
)

type Token struct {
	Kind   TokenKind
	Text   string
	Span   Span
	Offset int
}

func Tokenize(src string) ([]Token, error) {
	var tokens []Token
	line, col := 1, 1
	i := 0
	n := len(src)

	advance := func() byte {
		ch := src[i]
		i++
		if ch == '\n' {
			line++
			col = 1
		} else {
			col++
		}
		return ch
	}

	for i < n {
		ch := src[i]

		// Horizontal whitespace
		if ch == ' ' || ch == '\t' || ch == '\r' {
			advance()
			continue
		}

		// Comments
		if ch == '#' {
			for i < n && src[i] != '\n' {
				advance()
			}
			continue
		}

		sp := Span{Line: line, Col: col}
		tokStart := i

		// Newline
		if ch == '\n' {
			advance()
			tokens = append(tokens, Token{Kind: TokNewline, Text: "\n", Span: sp, Offset: tokStart})
			continue
		}

		// Raw string prefix: r"...", r'...', r"""...""", r'''...'''
		if ch == 'r' && i+1 < n && (src[i+1] == '"' || src[i+1] == '\'') {
			advance() // consume 'r'
			tok, err := lexString(src, &i, &line, &col, sp, true)
			if err != nil {
				return nil, err
			}
			tok.Offset = tokStart
			tokens = append(tokens, tok)
			continue
		}

		// Strings (double, single, triple-quoted multiline)
		if ch == '"' || ch == '\'' {
			tok, err := lexString(src, &i, &line, &col, sp, false)
			if err != nil {
				return nil, err
			}
			tok.Offset = tokStart
			tokens = append(tokens, tok)
			continue
		}

		// Backtick raw multiline strings (`...`)
		if ch == '`' {
			advance()
			start := i
			closed := false
			for i < n {
				if src[i] == '`' {
					closed = true
					break
				}
				advance()
			}
			if !closed {
				return nil, fmt.Errorf("%s: unterminated raw string literal; add closing '`'", sp)
			}
			text := src[start:i]
			advance() // consume closing '`'
			tokens = append(tokens, Token{Kind: TokString, Text: text, Span: sp, Offset: tokStart})
			continue
		}

		// Numbers (int or float, including optional leading minus when followed by digit
		// and not directly attached to a preceding value token like `a-1`).
		isNegLit := ch == '-' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9'
		if isNegLit && i > 0 && len(tokens) > 0 {
			prevByte := src[i-1]
			if prevByte != ' ' && prevByte != '\t' && prevByte != '\r' && prevByte != '\n' {
				switch tokens[len(tokens)-1].Kind {
				case TokIdent, TokInt, TokFloat, TokRParen, TokRBracket:
					isNegLit = false
				}
			}
		}
		if (ch >= '0' && ch <= '9') || isNegLit {
			start := i
			if ch == '-' {
				advance()
			}
			isFloat := false
			for i < n && src[i] >= '0' && src[i] <= '9' {
				advance()
			}
			if i+1 < n && src[i] == '.' && src[i+1] >= '0' && src[i+1] <= '9' {
				isFloat = true
				advance()
				for i < n && src[i] >= '0' && src[i] <= '9' {
					advance()
				}
			}
			kind := TokInt
			if isFloat {
				kind = TokFloat
			}
			// Positive duration literals: 500ms, 30s, 2m, 1h, 1.5s
			if ch != '-' && i < n {
				unitLen := 0
				if i+1 < n && src[i] == 'm' && src[i+1] == 's' {
					unitLen = 2
				} else if src[i] == 's' || src[i] == 'm' || src[i] == 'h' {
					unitLen = 1
				}
				if unitLen > 0 {
					afterUnit := i + unitLen
					if afterUnit >= n || !(src[afterUnit] == '_' || unicode.IsLetter(rune(src[afterUnit])) || unicode.IsDigit(rune(src[afterUnit]))) {
						for u := 0; u < unitLen; u++ {
							advance()
						}
						kind = TokDuration
					}
				}
			}
			tokens = append(tokens, Token{Kind: kind, Text: src[start:i], Span: sp, Offset: tokStart})
			continue
		}

		// Identifiers & keywords
		if ch == '_' || unicode.IsLetter(rune(ch)) {
			start := i
			for i < n && (src[i] == '_' || src[i] == '-' || unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i]))) {
				// Only allow '-' inside identifiers if followed by a letter/digit and not standalone?
				// Keep '-' disallowed in identifiers to avoid ambiguity with minus/flags.
				if src[i] == '-' {
					break
				}
				advance()
			}
			tokens = append(tokens, Token{Kind: TokIdent, Text: src[start:i], Span: sp, Offset: tokStart})
			continue
		}

		// Two-char operators
		if i+1 < n {
			two := src[i : i+2]
			switch two {
			case "=>":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokArrow, Text: two, Span: sp, Offset: tokStart})
				continue
			case "==":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokEq, Text: two, Span: sp, Offset: tokStart})
				continue
			case "!=":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokNeq, Text: two, Span: sp, Offset: tokStart})
				continue
			case "<=":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokLte, Text: two, Span: sp, Offset: tokStart})
				continue
			case ">=":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokGte, Text: two, Span: sp, Offset: tokStart})
				continue
			case "&&":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokAnd, Text: two, Span: sp, Offset: tokStart})
				continue
			case "||":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokOr, Text: two, Span: sp, Offset: tokStart})
				continue
			}
		}

		// Single-char operators & punctuation
		advance()
		switch ch {
		case ';':
			tokens = append(tokens, Token{Kind: TokSemi, Text: ";", Span: sp, Offset: tokStart})
		case '@':
			tokens = append(tokens, Token{Kind: TokAt, Text: "@", Span: sp, Offset: tokStart})
		case '|':
			tokens = append(tokens, Token{Kind: TokPipe, Text: "|", Span: sp, Offset: tokStart})
		case '?':
			tokens = append(tokens, Token{Kind: TokQuestion, Text: "?", Span: sp, Offset: tokStart})
		case '=':
			tokens = append(tokens, Token{Kind: TokAssign, Text: "=", Span: sp, Offset: tokStart})
		case '!':
			tokens = append(tokens, Token{Kind: TokBang, Text: "!", Span: sp, Offset: tokStart})
		case '+':
			tokens = append(tokens, Token{Kind: TokPlus, Text: "+", Span: sp, Offset: tokStart})
		case '-':
			tokens = append(tokens, Token{Kind: TokMinus, Text: "-", Span: sp, Offset: tokStart})
		case '*':
			tokens = append(tokens, Token{Kind: TokStar, Text: "*", Span: sp, Offset: tokStart})
		case '/':
			tokens = append(tokens, Token{Kind: TokSlash, Text: "/", Span: sp, Offset: tokStart})
		case '<':
			tokens = append(tokens, Token{Kind: TokLt, Text: "<", Span: sp, Offset: tokStart})
		case '>':
			tokens = append(tokens, Token{Kind: TokGt, Text: ">", Span: sp, Offset: tokStart})
		case '.':
			tokens = append(tokens, Token{Kind: TokDot, Text: ".", Span: sp, Offset: tokStart})
		case ',':
			tokens = append(tokens, Token{Kind: TokComma, Text: ",", Span: sp, Offset: tokStart})
		case ':':
			tokens = append(tokens, Token{Kind: TokColon, Text: ":", Span: sp, Offset: tokStart})
		case '(':
			tokens = append(tokens, Token{Kind: TokLParen, Text: "(", Span: sp, Offset: tokStart})
		case ')':
			tokens = append(tokens, Token{Kind: TokRParen, Text: ")", Span: sp, Offset: tokStart})
		case '[':
			tokens = append(tokens, Token{Kind: TokLBracket, Text: "[", Span: sp, Offset: tokStart})
		case ']':
			tokens = append(tokens, Token{Kind: TokRBracket, Text: "]", Span: sp, Offset: tokStart})
		case '{':
			tokens = append(tokens, Token{Kind: TokLBrace, Text: "{", Span: sp, Offset: tokStart})
		case '}':
			tokens = append(tokens, Token{Kind: TokRBrace, Text: "}", Span: sp, Offset: tokStart})
		default:
			return nil, fmt.Errorf("%s: unexpected character %q", sp, ch)
		}
	}

	tokens = append(tokens, Token{Kind: TokEOF, Span: Span{Line: line, Col: col}, Offset: n})
	return tokens, nil
}

func lexString(src string, idx, line, col *int, sp Span, raw bool) (Token, error) {
	n := len(src)
	advance := func() byte {
		ch := src[*idx]
		*idx++
		if ch == '\n' {
			*line++
			*col = 1
		} else {
			*col++
		}
		return ch
	}

	quote := advance()
	triple := false
	if *idx+1 < n && src[*idx] == quote && src[*idx+1] == quote {
		triple = true
		advance()
		advance()
		// Strip one optional immediate newline after opening triple-quote.
		if *idx < n && src[*idx] == '\r' && *idx+1 < n && src[*idx+1] == '\n' {
			advance()
			advance()
		} else if *idx < n && src[*idx] == '\n' {
			advance()
		}
	}

	var sb strings.Builder
	closed := false
	for *idx < n {
		if triple {
			if src[*idx] == quote && *idx+2 < n && src[*idx+1] == quote && src[*idx+2] == quote {
				advance()
				advance()
				advance()
				closed = true
				break
			}
		} else if src[*idx] == quote {
			advance()
			closed = true
			break
		}

		c := advance()
		if !raw && c == '\\' {
			if *idx >= n {
				return Token{}, fmt.Errorf("%s: unterminated escape sequence in string; close with %c", sp, quote)
			}
			esc := advance()
			switch esc {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'r':
				sb.WriteByte('\r')
			case '\\':
				sb.WriteByte('\\')
			case '"':
				sb.WriteByte('"')
			case '\'':
				sb.WriteByte('\'')
			default:
				sb.WriteByte('\\')
				sb.WriteByte(esc)
			}
			continue
		}
		sb.WriteByte(c)
	}
	if !closed {
		if triple {
			delim := string([]byte{quote, quote, quote})
			return Token{}, fmt.Errorf("%s: unterminated triple-quoted string literal; add closing %s", sp, delim)
		}
		return Token{}, fmt.Errorf("%s: unterminated string literal; add closing %c", sp, quote)
	}
	return Token{Kind: TokString, Text: sb.String(), Span: sp}, nil
}
