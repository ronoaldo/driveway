package fakedrive

import (
	"fmt"
	"slices"
	"strings"
)

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokLParen
	tokRParen
	tokString
	tokOp
	tokWord
)

type queryToken struct {
	kind tokenKind
	val  string
}

func tokenizeQuery(q string) ([]queryToken, error) {
	var tokens []queryToken
	for i := 0; i < len(q); {
		c := q[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		switch c {
		case '(':
			tokens = append(tokens, queryToken{kind: tokLParen, val: "("})
			i++
		case ')':
			tokens = append(tokens, queryToken{kind: tokRParen, val: ")"})
			i++
		case '=':
			tokens = append(tokens, queryToken{kind: tokOp, val: "="})
			i++
		case '!':
			if i+1 < len(q) && q[i+1] == '=' {
				tokens = append(tokens, queryToken{kind: tokOp, val: "!="})
				i += 2
			} else {
				return nil, fmt.Errorf("unexpected '!' at position %d", i)
			}
		case '\'':
			var b strings.Builder
			i++
			closed := false
			for i < len(q) {
				if q[i] == '\\' && i+1 < len(q) {
					b.WriteByte(q[i+1])
					i += 2
					continue
				}
				if q[i] == '\'' {
					closed = true
					i++
					break
				}
				b.WriteByte(q[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string literal in query %q", q)
			}
			tokens = append(tokens, queryToken{kind: tokString, val: b.String()})
		default:
			start := i
			for i < len(q) {
				ch := q[i]
				if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' ||
					ch == '(' || ch == ')' || ch == '=' || ch == '!' || ch == '\'' {
					break
				}
				i++
			}
			tokens = append(tokens, queryToken{kind: tokWord, val: q[start:i]})
		}
	}
	tokens = append(tokens, queryToken{kind: tokEOF})
	return tokens, nil
}

type fileMatcher func(*StoredFile) bool

type queryParser struct {
	tokens []queryToken
	pos    int
}

func compileQuery(q string) (fileMatcher, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return func(*StoredFile) bool { return true }, nil
	}
	tokens, err := tokenizeQuery(q)
	if err != nil {
		return nil, err
	}
	p := &queryParser{tokens: tokens}
	fn, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, fmt.Errorf("unexpected token %q in query %q", p.peek().val, q)
	}
	return fn, nil
}

func (p *queryParser) peek() queryToken {
	if p.pos >= len(p.tokens) {
		return queryToken{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *queryParser) next() queryToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *queryParser) matchWord(word string) bool {
	tok := p.peek()
	if tok.kind == tokWord && strings.EqualFold(tok.val, word) {
		p.pos++
		return true
	}
	return false
}

func (p *queryParser) parseOr() (fileMatcher, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.matchWord("or") {
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l, r := left, right
		left = func(f *StoredFile) bool { return l(f) || r(f) }
	}
	return left, nil
}

func (p *queryParser) parseAnd() (fileMatcher, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.matchWord("and") {
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l, r := left, right
		left = func(f *StoredFile) bool { return l(f) && r(f) }
	}
	return left, nil
}

func (p *queryParser) parseNot() (fileMatcher, error) {
	if p.matchWord("not") {
		inner, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return func(f *StoredFile) bool { return !inner(f) }, nil
	}
	return p.parsePrimary()
}

func (p *queryParser) parsePrimary() (fileMatcher, error) {
	tok := p.peek()
	if tok.kind == tokLParen {
		p.next()
		inner, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.peek().kind != tokRParen {
			return nil, fmt.Errorf("expected ')' in query")
		}
		p.next()
		return inner, nil
	}

	// '<id>' in parents
	if tok.kind == tokString {
		val := p.next().val
		if !p.matchWord("in") {
			return nil, fmt.Errorf("expected 'in' after string literal %q", val)
		}
		field := p.next()
		if field.kind != tokWord || !strings.EqualFold(field.val, "parents") {
			return nil, fmt.Errorf("unsupported 'in' target %q", field.val)
		}
		return func(f *StoredFile) bool {
			return slices.Contains(f.Parents, val)
		}, nil
	}

	if tok.kind != tokWord {
		return nil, fmt.Errorf("unexpected token %q", tok.val)
	}
	field := strings.ToLower(p.next().val)

	// Bare boolean field: sharedWithMe (equivalent to sharedWithMe = true)
	if field == "sharedwithme" && p.peek().kind != tokOp {
		return func(f *StoredFile) bool { return f.Shared }, nil
	}

	// Field operator value
	opTok := p.next()
	switch field {
	case "trashed":
		b, err := p.parseBoolValue()
		if err != nil {
			return nil, err
		}
		switch opTok.val {
		case "=":
			return func(f *StoredFile) bool { return f.Trashed == b }, nil
		case "!=":
			return func(f *StoredFile) bool { return f.Trashed != b }, nil
		default:
			return nil, fmt.Errorf("unsupported operator %q for trashed", opTok.val)
		}

	case "sharedwithme":
		b, err := p.parseBoolValue()
		if err != nil {
			return nil, err
		}
		switch opTok.val {
		case "=":
			return func(f *StoredFile) bool { return f.Shared == b }, nil
		case "!=":
			return func(f *StoredFile) bool { return f.Shared != b }, nil
		default:
			return nil, fmt.Errorf("unsupported operator %q for sharedWithMe", opTok.val)
		}

	case "mimetype":
		valTok := p.next()
		if valTok.kind != tokString {
			return nil, fmt.Errorf("expected string literal for mimeType, got %q", valTok.val)
		}
		switch opTok.val {
		case "=":
			return func(f *StoredFile) bool { return f.MimeType == valTok.val }, nil
		case "!=":
			return func(f *StoredFile) bool { return f.MimeType != valTok.val }, nil
		default:
			return nil, fmt.Errorf("unsupported operator %q for mimeType", opTok.val)
		}

	case "name":
		valTok := p.next()
		if valTok.kind != tokString {
			return nil, fmt.Errorf("expected string literal for name, got %q", valTok.val)
		}
		if opTok.kind == tokWord && strings.EqualFold(opTok.val, "contains") {
			needle := strings.ToLower(valTok.val)
			return func(f *StoredFile) bool {
				return strings.Contains(strings.ToLower(f.Name), needle)
			}, nil
		}
		switch opTok.val {
		case "=":
			return func(f *StoredFile) bool { return f.Name == valTok.val }, nil
		case "!=":
			return func(f *StoredFile) bool { return f.Name != valTok.val }, nil
		default:
			return nil, fmt.Errorf("unsupported operator %q for name", opTok.val)
		}

	default:
		return nil, fmt.Errorf("unsupported query field %q", field)
	}
}

func (p *queryParser) parseBoolValue() (bool, error) {
	valTok := p.next()
	if valTok.kind != tokWord {
		return false, fmt.Errorf("expected boolean literal, got %q", valTok.val)
	}
	switch strings.ToLower(valTok.val) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean literal %q", valTok.val)
	}
}
