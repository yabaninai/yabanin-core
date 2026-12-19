package profile

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/reireirei/yabanin/pkg/verticals"
)

type Finding struct {
	Type, Message, Hint string
	Code                int
}
type detection struct {
	Kind    string `json:"kind"`
	Source  string `json:"source"`
	Collect string `json:"collect"`
}
type substring struct {
	detection
	Fold    string   `json:"fold"`
	Terms   []string `json:"terms"`
	Type    string   `json:"type"`
	Message string   `json:"message"`
	Code    int      `json:"code"`
	markers []marker
}
type hint struct {
	Prefix  int    `json:"prefix_runes"`
	Through int    `json:"mask_all_through"`
	Suffix  string `json:"suffix"`
}
type expression struct {
	ID          string `json:"id"`
	Pattern     string `json:"pattern"`
	Replacement string `json:"replacement"`
	re          *regexp.Regexp
}
type detector struct {
	sub   *substring
	hint  hint
	rules []expression
}

func compileDetector(raw jsontext.Value) *detector {
	switch discriminator(raw, "kind") {
	case "substring":
		var s substring
		if !variant(raw, &s, "kind source collect fold terms type message code") || !s.valid() {
			return nil
		}
		return &detector{sub: &s}
	case "re2":
		return compileExpressions(raw)
	}
	return nil
}
func (s *substring) valid() bool {
	if s.Source != "prompt" && s.Source != "prompt_system" {
		return false
	}
	if s.Fold != "both" && s.Fold != "input_only" {
		return false
	}
	if s.Collect != "first_rule" && s.Collect != "all_rules" {
		return false
	}
	return token.MatchString(s.Type) && quotedMessage(s.Message) && s.compileTerms()
}

func (s *substring) compileTerms() bool {
	if len(s.Terms) == 0 || len(s.Terms) > 64 {
		return false
	}
	seen := map[string]bool{}
	for _, term := range s.Terms {
		probe := term
		if s.Fold == "both" {
			probe = strings.ToLower(term)
		}
		if !validText(term, 128) || seen[probe] {
			return false
		}
		seen[probe] = true
		s.markers = append(s.markers, marker{literal: term, folded: probe})
	}
	s.Terms = nil
	return true
}
func compileExpressions(raw jsontext.Value) *detector {
	var d struct {
		detection
		Hint  jsontext.Value   `json:"hint"`
		Rules []jsontext.Value `json:"rules"`
	}
	if strict(raw, &d) != nil || d.Source != "prompt" || d.Collect != "all_occurrences" {
		return nil
	}
	m := &detector{}
	if !variant(d.Hint, &m.hint, "prefix_runes mask_all_through suffix") || !m.hint.valid() {
		return nil
	}
	if len(d.Rules) == 0 || len(d.Rules) > 64 {
		return nil
	}
	if !m.compileRules(d.Rules) {
		return nil
	}
	return m
}
func (m *detector) compileRules(raw []jsontext.Value) bool {
	seen := map[string]bool{}
	for _, v := range raw {
		var r expression
		if !variant(v, &r, "id pattern replacement") || !r.compile() || seen[r.ID] {
			return false
		}
		seen[r.ID] = true
		m.rules = append(m.rules, r)
	}
	return true
}
func (r *expression) compile() bool {
	if !token.MatchString(r.ID) || len(r.Pattern) == 0 || len(r.Pattern) > 2048 || len(r.Replacement) > 256 {
		return false
	}
	var err error
	r.re, err = regexp.Compile(r.Pattern)
	return err == nil
}
func (h hint) valid() bool {
	return h.Prefix >= 0 && h.Prefix <= h.Through && h.Through <= 128 && len(h.Suffix) <= 128
}
func (h hint) project(s string) string {
	r := []rune(s)
	if len(r) <= h.Through {
		return strings.Repeat("*", len(r))
	}
	return string(r[:h.Prefix]) + h.Suffix
}
func (p *Program) Findings(name string, in verticals.Request) ([]Finding, error) {
	m := p.matchers[name]
	if m == nil {
		return nil, ErrCapability
	}
	return m.find(in), nil
}
func (m *detector) find(in verticals.Request) []Finding {
	if m.sub != nil {
		return m.sub.find(in)
	}
	var out []Finding
	for _, r := range m.rules {
		for _, s := range r.re.FindAllString(in.Prompt, -1) {
			out = append(out, Finding{Type: r.ID, Hint: m.hint.project(s)})
		}
	}
	return out
}
func (s *substring) find(in verticals.Request) []Finding {
	text := in.Prompt
	if s.Source == "prompt_system" {
		text += " " + in.SystemPrompt
	}
	text = strings.ToLower(text)
	var out []Finding
	for _, term := range s.markers {
		if strings.Contains(text, term.folded) {
			out = append(out, Finding{Type: s.Type, Message: fmt.Sprintf(s.Message, term.literal), Code: s.Code})
			if s.Collect == "first_rule" {
				break
			}
		}
	}
	return out
}

func (p *Program) Redact(name, text string) (string, []Finding, error) {
	m := p.matchers[name]
	if m == nil || m.sub != nil {
		return "", nil, ErrCapability
	}
	out, err := m.rewrite(text, rewriteLimit(text))
	if err != nil {
		return "", nil, err
	}
	return out, m.find(verticals.Request{Prompt: text}), nil
}

// The entire pipeline shares one expansion budget, even across repeated rewrite steps.
func rewriteLimit(original string) int { return max(1<<20, len(original)*4) }
func (m *detector) rewrite(text string, limit int) (string, error) {
	for _, r := range m.rules {
		var err error
		text, err = r.replace(text, limit)
		if err != nil {
			return "", err
		}
	}
	return text, nil
}
func (r expression) replace(text string, limit int) (string, error) {
	matches := r.re.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, nil
	}
	var b strings.Builder
	last := 0
	for _, span := range matches {
		if b.Len()+span[0]-last+len(r.Replacement) > limit {
			return "", errExpansion
		}
		b.WriteString(text[last:span[0]])
		b.WriteString(r.Replacement)
		last = span[1]
	}
	if b.Len()+len(text)-last > limit {
		return "", errExpansion
	}
	b.WriteString(text[last:])
	return b.String(), nil
}

var errExpansion = errors.New("vertical profile: rewrite expansion limit exceeded")
