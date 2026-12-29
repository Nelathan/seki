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
	TokPipe     // |
	TokQuestion // ?
	TokAssign   // =
	TokEq       // ==
	TokNeq      // !=
	TokLt       // <
	TokLte      // <=
	TokGt       // >
	TokGte      // >=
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
	Kind TokenKind
	Text string
	Span Span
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

		// Newline
		if ch == '\n' {
			advance()
			tokens = append(tokens, Token{Kind: TokNewline, Text: "\n", Span: sp})
			continue
		}

		// Strings (double or single quoted)
		if ch == '"' || ch == '\'' {
			quote := advance()
			var sb strings.Builder
			closed := false
			for i < n {
				c := advance()
				if c == quote {
					closed = true
					break
				}
				if c == '\\' {
					if i >= n {
						return nil, fmt.Errorf("%s: unterminated escape sequence in string; close with %c", sp, quote)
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
				return nil, fmt.Errorf("%s: unterminated string literal; add closing %c", sp, quote)
			}
			tokens = append(tokens, Token{Kind: TokString, Text: sb.String(), Span: sp})
			continue
		}

		// Numbers (int or float, optional leading minus handled when followed by digit)
		if ch >= '0' && ch <= '9' {
			start := i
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
			tokens = append(tokens, Token{Kind: kind, Text: src[start:i], Span: sp})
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
			tokens = append(tokens, Token{Kind: TokIdent, Text: src[start:i], Span: sp})
			continue
		}

		// Two-char operators
		if i+1 < n {
			two := src[i : i+2]
			switch two {
			case "==":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokEq, Text: two, Span: sp})
				continue
			case "!=":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokNeq, Text: two, Span: sp})
				continue
			case "<=":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokLte, Text: two, Span: sp})
				continue
			case ">=":
				advance()
				advance()
				tokens = append(tokens, Token{Kind: TokGte, Text: two, Span: sp})
				continue
			}
		}

		// Single-char operators & punctuation
		advance()
		switch ch {
		case ';':
			tokens = append(tokens, Token{Kind: TokSemi, Text: ";", Span: sp})
		case '|':
			tokens = append(tokens, Token{Kind: TokPipe, Text: "|", Span: sp})
		case '?':
			tokens = append(tokens, Token{Kind: TokQuestion, Text: "?", Span: sp})
		case '=':
			tokens = append(tokens, Token{Kind: TokAssign, Text: "=", Span: sp})
		case '<':
			tokens = append(tokens, Token{Kind: TokLt, Text: "<", Span: sp})
		case '>':
			tokens = append(tokens, Token{Kind: TokGt, Text: ">", Span: sp})
		case '.':
			tokens = append(tokens, Token{Kind: TokDot, Text: ".", Span: sp})
		case ',':
			tokens = append(tokens, Token{Kind: TokComma, Text: ",", Span: sp})
		case ':':
			tokens = append(tokens, Token{Kind: TokColon, Text: ":", Span: sp})
		case '(':
			tokens = append(tokens, Token{Kind: TokLParen, Text: "(", Span: sp})
		case ')':
			tokens = append(tokens, Token{Kind: TokRParen, Text: ")", Span: sp})
		case '[':
			tokens = append(tokens, Token{Kind: TokLBracket, Text: "[", Span: sp})
		case ']':
			tokens = append(tokens, Token{Kind: TokRBracket, Text: "]", Span: sp})
		case '{':
			tokens = append(tokens, Token{Kind: TokLBrace, Text: "{", Span: sp})
		case '}':
			tokens = append(tokens, Token{Kind: TokRBrace, Text: "}", Span: sp})
		default:
			return nil, fmt.Errorf("%s: unexpected character %q", sp, ch)
		}
	}

	tokens = append(tokens, Token{Kind: TokEOF, Span: Span{Line: line, Col: col}})
	return tokens, nil
}
