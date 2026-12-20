package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// Tools are handled in-process before falling back to the LLM, so simple
// maths and encyclopaedia lookups are instant and do not need a model.

func (s *Server) handleToolPrompt(prompt string) (string, bool) {
	if answer, ok := mathAnswer(prompt); ok {
		return answer, true
	}
	if topic, ok := wikipediaTopic(prompt); ok && s.wikiBase != "" {
		if answer, ok := fetchWikipediaSummary(s.httpClient, s.wikiBase, topic); ok {
			return answer, true
		}
	}
	return "", false
}

// ---- math ----

var mathPrefixes = []string{
	"what is ", "what's ", "whats ", "calculate ", "compute ", "solve ", "evaluate ",
}

func extractMathExpression(prompt string) (string, bool) {
	expr := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(prompt, "?")))
	for _, prefix := range mathPrefixes {
		if strings.HasPrefix(expr, prefix) {
			expr = strings.TrimSpace(expr[len(prefix):])
			break
		}
	}
	expr = strings.ReplaceAll(expr, "x", "*")
	for _, r := range expr {
		if unicode.IsDigit(r) || strings.ContainsRune("+-*/%^(). ", r) {
			continue
		}
		return "", false
	}
	hasDigit, hasOperator := false, false
	for _, r := range expr {
		if unicode.IsDigit(r) {
			hasDigit = true
		}
		if strings.ContainsRune("+-*/%^", r) {
			hasOperator = true
		}
	}
	if !hasDigit || !hasOperator {
		return "", false
	}
	return expr, true
}

func mathAnswer(prompt string) (string, bool) {
	expr, ok := extractMathExpression(prompt)
	if !ok {
		return "", false
	}
	value, err := parseExpression(expr)
	if err != nil {
		// Only well-formed expressions with a definite failure (1/0) are
		// answered directly; malformed input falls back to the LLM.
		if strings.Contains(err.Error(), "division by zero") {
			return "I cannot divide by zero. Please try a different sum.", true
		}
		return "", false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "I could not calculate that one. Please try again.", true
	}
	return "The answer is " + formatNumber(value) + ".", true
}

func formatNumber(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%g", v)
}

type expressionParser struct {
	input string
	pos   int
}

func parseExpression(input string) (float64, error) {
	p := &expressionParser{input: input}
	value, err := p.parseAdditive()
	if err != nil {
		return 0, err
	}
	p.skipSpaces()
	if p.pos != len(p.input) {
		return 0, fmt.Errorf("unexpected input %q", input[p.pos:])
	}
	return value, nil
}

func (p *expressionParser) skipSpaces() {
	for p.pos < len(p.input) && p.input[p.pos] == ' ' {
		p.pos++
	}
}

func (p *expressionParser) peek() (byte, bool) {
	p.skipSpaces()
	if p.pos >= len(p.input) {
		return 0, false
	}
	return p.input[p.pos], true
}

func (p *expressionParser) parseAdditive() (float64, error) {
	value, err := p.parseMultiplicative()
	if err != nil {
		return 0, err
	}
	for {
		op, ok := p.peek()
		if !ok || (op != '+' && op != '-') {
			return value, nil
		}
		p.pos++
		rhs, err := p.parseMultiplicative()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			value += rhs
		} else {
			value -= rhs
		}
	}
}

func (p *expressionParser) parseMultiplicative() (float64, error) {
	value, err := p.parsePower()
	if err != nil {
		return 0, err
	}
	for {
		op, ok := p.peek()
		if !ok || (op != '*' && op != '/' && op != '%') {
			return value, nil
		}
		p.pos++
		rhs, err := p.parsePower()
		if err != nil {
			return 0, err
		}
		switch op {
		case '*':
			value *= rhs
		case '/':
			if rhs == 0 {
				return 0, fmt.Errorf("division by zero")
			}
			value /= rhs
		case '%':
			if rhs == 0 {
				return 0, fmt.Errorf("division by zero")
			}
			value = math.Mod(value, rhs)
		}
	}
}

func (p *expressionParser) parsePower() (float64, error) {
	base, err := p.parseUnary()
	if err != nil {
		return 0, err
	}
	if op, ok := p.peek(); ok && op == '^' {
		p.pos++
		exponent, err := p.parsePower() // right-associative
		if err != nil {
			return 0, err
		}
		return math.Pow(base, exponent), nil
	}
	return base, nil
}

func (p *expressionParser) parseUnary() (float64, error) {
	if op, ok := p.peek(); ok && (op == '-' || op == '+') {
		p.pos++
		value, err := p.parseUnary()
		if err != nil {
			return 0, err
		}
		if op == '-' {
			return -value, nil
		}
		return value, nil
	}
	return p.parsePrimary()
}

func (p *expressionParser) parsePrimary() (float64, error) {
	p.skipSpaces()
	if p.pos >= len(p.input) {
		return 0, fmt.Errorf("unexpected end of expression")
	}
	if p.input[p.pos] == '(' {
		p.pos++
		value, err := p.parseAdditive()
		if err != nil {
			return 0, err
		}
		if op, ok := p.peek(); !ok || op != ')' {
			return 0, fmt.Errorf("missing closing parenthesis")
		}
		p.pos++
		return value, nil
	}
	start := p.pos
	for p.pos < len(p.input) && (p.input[p.pos] == '.' || (p.input[p.pos] >= '0' && p.input[p.pos] <= '9')) {
		p.pos++
	}
	if start == p.pos {
		return 0, fmt.Errorf("expected a number")
	}
	var value float64
	_, err := fmt.Sscanf(p.input[start:p.pos], "%g", &value)
	if err != nil {
		return 0, fmt.Errorf("bad number %q", p.input[start:p.pos])
	}
	return value, nil
}

// ---- Wikipedia ----

var wikipediaPrefixes = []string{
	"tell me about ", "search wikipedia for ", "look up ", "wikipedia: ",
	"wikipedia ", "what is ", "who is ", "who was ", "what was ",
}

func wikipediaTopic(prompt string) (string, bool) {
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(prompt), "?"))
	lower := strings.ToLower(trimmed)
	for _, prefix := range wikipediaPrefixes {
		if strings.HasPrefix(lower, prefix) {
			topic := strings.TrimSpace(trimmed[len(prefix):])
			topic = strings.TrimSuffix(topic, " on Wikipedia")
			topic = strings.Trim(topic, " .")
			if len(topic) >= 2 {
				return topic, true
			}
			return "", false
		}
	}
	return "", false
}

type wikipediaSummary struct {
	Title   string `json:"title"`
	Extract string `json:"extract"`
}

func fetchWikipediaSummary(client *http.Client, base, topic string) (string, bool) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	reqURL := strings.TrimSuffix(base, "/") + "/api/rest_v1/page/summary/" + url.PathEscape(topic)
	resp, err := client.Get(reqURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return "", false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", false
	}
	var summary wikipediaSummary
	if err := json.Unmarshal(body, &summary); err != nil || summary.Title == "" || summary.Extract == "" {
		return "", false
	}
	extract := summary.Extract
	if len(extract) > 1000 {
		extract = extract[:1000]
	}
	return fmt.Sprintf("According to Wikipedia, %s: %s", summary.Title, extract), true
}
