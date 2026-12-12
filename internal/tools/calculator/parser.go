package calculator

import (
	"errors"
	"math/big"
)

const maxExpression = 1024

type parser struct {
	text string
	pos  int
}

func evaluate(text string) (*big.Rat, error) {
	if len(text) > maxExpression {
		return nil, errors.New("expression exceeds 1024 bytes")
	}
	p := parser{text: text}
	value, err := p.expression(0)
	if err != nil {
		return nil, err
	}
	if p.peek() != 0 || p.pos != len(text) {
		return nil, errors.New("unexpected character in expression")
	}
	return value, nil
}

func (p *parser) peek() byte {
	for p.pos < len(p.text) {
		switch p.text[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return p.text[p.pos]
		}
	}
	return 0
}

func (p *parser) expression(depth int) (*big.Rat, error) {
	return p.binary(depth, p.term, '+', '-')
}

func (p *parser) term(depth int) (*big.Rat, error) {
	return p.binary(depth, p.factor, '*', '/')
}

func (p *parser) binary(depth int, next func(int) (*big.Rat, error), first, second byte) (*big.Rat, error) {
	left, err := next(depth)
	if err != nil {
		return nil, err
	}
	for op := p.peek(); op == first || op == second; op = p.peek() {
		p.pos++
		right, err := next(depth)
		if err != nil {
			return nil, err
		}
		switch op {
		case '+':
			left.Add(left, right)
		case '-':
			left.Sub(left, right)
		case '*':
			left.Mul(left, right)
		case '/':
			if right.Sign() == 0 {
				return nil, errors.New("division by zero")
			}
			left.Quo(left, right)
		}
		if left.Num().BitLen() > 4096 || left.Denom().BitLen() > 4096 {
			return nil, errors.New("calculation exceeds precision limit")
		}
	}
	return left, nil
}

func (p *parser) factor(depth int) (*big.Rat, error) {
	if depth >= 32 {
		return nil, errors.New("expression nesting limit reached")
	}
	switch p.peek() {
	case '-':
		p.pos++
		value, err := p.factor(depth + 1)
		if err != nil {
			return nil, err
		}
		return value.Neg(value), nil
	case '(':
		p.pos++
		value, err := p.expression(depth + 1)
		if err != nil {
			return nil, err
		}
		if p.peek() != ')' {
			return nil, errors.New("missing closing parenthesis")
		}
		p.pos++
		return value, nil
	}
	start := p.pos
	dot := false
	for p.pos < len(p.text) {
		c := p.text[p.pos]
		if c == '.' && !dot {
			dot = true
		} else if c < '0' || c > '9' {
			break
		}
		p.pos++
	}
	value, ok := new(big.Rat).SetString(p.text[start:p.pos])
	if !ok {
		return nil, errors.New("expected a decimal number or parenthesis")
	}
	return value, nil
}
