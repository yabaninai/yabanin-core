package profile

import (
	"encoding/json/jsontext"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"

	"github.com/reireirei/yabanin/pkg/verticals"
)

// Finding carries a match classification and the detector's message or masked hint.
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
	restart     *regexp.Regexp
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
	tree, err := syntax.Parse(r.Pattern, syntax.Perl)
	if err != nil || expansionSize(tree) > 4096 {
		return false
	}
	// The restart prefix consumes one rune instruction in addition to the original program.
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil || len(prog.Inst)+1 > 4096 {
		return false
	}
	r.re, err = regexp.Compile(r.Pattern)
	if err != nil {
		return false
	}
	// Consume one preceding rune so anchors and word boundaries see the original context on restart.
	r.restart, err = regexp.Compile(`(?s:.)(?:` + tree.String() + `)`)
	return err == nil
}

func expansionSize(r *syntax.Regexp) int {
	if r.Op == syntax.OpLiteral {
		return len(r.Rune)
	}
	n := 0
	for _, sub := range r.Sub {
		n = min(4097, n+expansionSize(sub))
	}
	if r.Op == syntax.OpRepeat {
		n *= max(r.Min, r.Max)
	}
	return max(1, n)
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

// Findings runs the named detector under the program's input and matching limits.
func (p *Program) Findings(name string, in verticals.Request) ([]Finding, error) {
	m := p.matchers[name]
	if m == nil {
		return nil, ErrCapability
	}
	w, err := newWork(in)
	if err != nil {
		return nil, err
	}
	return m.find(in, &w)
}
func (m *detector) find(in verticals.Request, w *workBudget) ([]Finding, error) {
	if m.sub != nil {
		return m.sub.find(in, w)
	}
	groups := make([][][]int, len(m.rules))
	for i, r := range m.rules {
		spans, err := w.spans(r, in.Prompt)
		if err != nil {
			return nil, err
		}
		groups[i] = spans
	}
	var out []Finding
	for i, spans := range groups {
		for _, s := range spans {
			out = append(out, Finding{Type: m.rules[i].ID, Hint: m.hint.project(in.Prompt[s[0]:s[1]])})
		}
	}
	return out, nil
}
func (s *substring) find(in verticals.Request, w *workBudget) ([]Finding, error) {
	text := in.Prompt
	if s.Source == "prompt_system" {
		text += " " + in.SystemPrompt
	}
	text = strings.ToLower(text)
	var out []Finding
	for _, term := range s.markers {
		if err := w.charge(len(text)); err != nil {
			return nil, err
		}
		if strings.Contains(text, term.folded) {
			if w.matches == 0 {
				return nil, ErrLimit
			}
			w.matches--
			out = append(out, Finding{Type: s.Type, Message: fmt.Sprintf(s.Message, term.literal), Code: s.Code})
			if s.Collect == "first_rule" {
				break
			}
		}
	}
	return out, nil
}

// Redact applies the named regex detector's rewrites and returns findings from the original text.
func (p *Program) Redact(name, text string) (string, []Finding, error) {
	m := p.matchers[name]
	if m == nil || m.sub != nil {
		return "", nil, ErrCapability
	}
	in := verticals.Request{Prompt: text}
	w, err := newWork(in)
	if err != nil {
		return "", nil, err
	}
	f, err := m.find(in, &w)
	if err != nil {
		return "", nil, err
	}
	out, err := m.rewrite(text, &w)
	if err != nil {
		return "", nil, err
	}
	var mandatory []expression
	if p.pipeline.Effect == "mandatory" {
		mandatory = p.pipeline.rewrites
	}
	if err := verifyResidual(out, &w, m.rules, mandatory); err != nil {
		return "", nil, err
	}
	return out, f, nil
}

// The entire pipeline shares one expansion budget, even across repeated rewrite steps.
func (m *detector) rewrite(text string, w *workBudget) (string, error) {
	for _, r := range m.rules {
		var err error
		text, err = r.replace(text, w)
		if err != nil {
			return "", err
		}
	}
	return text, nil
}
func (r expression) replace(text string, w *workBudget) (string, error) {
	matches, err := w.spans(r, text)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return text, nil
	}
	var b strings.Builder
	last := 0
	limit := min(maxText, w.bytes)
	for _, span := range matches {
		gap := span[0] - last
		if gap > limit-b.Len() || len(r.Replacement) > limit-b.Len()-gap {
			return "", ErrLimit
		}
		b.WriteString(text[last:span[0]])
		b.WriteString(r.Replacement)
		last = span[1]
	}
	if len(text)-last > limit-b.Len() {
		return "", ErrLimit
	}
	b.WriteString(text[last:])
	return b.String(), w.charge(b.Len())
}
