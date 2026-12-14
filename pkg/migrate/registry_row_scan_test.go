package migrate

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The guard over the shipped up migrations (TestUpMigrationsNeverSeedOrDeleteRegistryRows)
// matches statement tokens, not text: a comment between two keywords, a quoted name or a
// TRUNCATE with several targets must not hide a statement that adds or removes registry rows.

// sqlTokenKind says what a token is. Keywords are unquoted identifiers, and
// every operator or punctuation character is one token.
type sqlTokenKind uint8

const (
	sqlIdent sqlTokenKind = iota
	sqlString
	sqlNumber
	sqlPunct
)

// sqlToken is one lexed token. text is the content between the quotes of a
// string or quoted identifier, and quoted tells the two identifier spellings
// apart.
type sqlToken struct {
	kind   sqlTokenKind
	text   string
	quoted bool
	line   int
}

// spells says whether an identifier names the given lower-case identifier: an
// unquoted name folds to lower case, a quoted one is exact.
func (t sqlToken) spells(name string) bool {
	if t.kind != sqlIdent {
		return false
	}
	if t.quoted {
		return t.text == name
	}
	return strings.EqualFold(t.text, name)
}

// sqlDollarTagRe matches a dollar-quote delimiter at the start of the text:
// $$ or $tag$, the tag starting on a letter or underscore.
var sqlDollarTagRe = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*)?\$`)

// sqlLexer reads tokens forward from one SQL text, counting lines for the
// reported positions.
type sqlLexer struct {
	src  string
	i    int
	line int
}

// lexSQL returns the tokens of SQL in order, without whitespace and comments.
func lexSQL(sql string) []sqlToken {
	l := &sqlLexer{src: sql, line: 1}
	var toks []sqlToken
	for {
		l.skipBlank()
		if l.i >= len(l.src) {
			return toks
		}
		toks = append(toks, l.token())
	}
}

// advance moves n bytes forward, never past the end, counting the newlines.
func (l *sqlLexer) advance(n int) {
	end := min(l.i+n, len(l.src))
	l.line += strings.Count(l.src[l.i:end], "\n")
	l.i = end
}

func (l *sqlLexer) has(prefix string) bool {
	return strings.HasPrefix(l.src[l.i:], prefix)
}

// skipBlank passes whitespace and both comment forms. Block comments nest.
func (l *sqlLexer) skipBlank() {
	for l.i < len(l.src) {
		switch {
		case l.has("--"):
			l.skipToLineEnd()
		case l.has("/*"):
			l.skipBlockComment()
		case strings.ContainsRune(" \t\r\n\f\v", rune(l.src[l.i])):
			l.advance(1)
		default:
			return
		}
	}
}

// skipToLineEnd passes a line comment and leaves its newline to be counted.
func (l *sqlLexer) skipToLineEnd() {
	n := strings.IndexByte(l.src[l.i:], '\n')
	l.advance(max(n, len(l.src)-l.i))
}

// skipBlockComment passes a block comment; an unterminated one runs to the
// end of the text.
func (l *sqlLexer) skipBlockComment() {
	l.advance(2)
	for depth := 1; depth > 0 && l.i < len(l.src); {
		switch {
		case l.has("/*"):
			depth++
			l.advance(2)
		case l.has("*/"):
			depth--
			l.advance(2)
		default:
			l.advance(1)
		}
	}
}

// token reads the token at the position, which is not blank.
func (l *sqlLexer) token() sqlToken {
	start := l.i
	switch c := l.src[l.i]; {
	case c == '\'':
		return l.quoted('\'', sqlString, false)
	case c == '"':
		tok := l.quoted('"', sqlIdent, false)
		tok.quoted = true
		return tok
	case c == '$' && sqlDollarTagRe.MatchString(l.src[l.i:]):
		return l.dollarQuoted()
	case isSQLIdentStart(c):
		return l.word()
	case isSQLDigit(c):
		return l.number()
	default:
		l.advance(1)
		return sqlToken{kind: sqlPunct, text: l.src[start:l.i], line: l.lineOf(start)}
	}
}

// quoted reads a string literal or a quoted identifier. Two quotes in a row
// are one quote of the content; with escapes a backslash escapes the next
// character (E'...'). An unterminated token runs to the end of the text.
func (l *sqlLexer) quoted(quote byte, kind sqlTokenKind, escapes bool) sqlToken {
	line := l.line
	l.advance(1)
	start := l.i
	for l.i < len(l.src) {
		if escapes && l.src[l.i] == '\\' {
			l.advance(2)
			continue
		}
		if l.atClose(quote) {
			break
		}
		l.advance(1)
	}
	end := l.i
	if end < len(l.src) {
		l.advance(1)
	}
	return sqlToken{kind: kind, text: l.src[start:end], line: line}
}

// atClose says whether the position holds the closing quote: the next byte is
// not the same quote, which would make the two one quote of the content.
func (l *sqlLexer) atClose(quote byte) bool {
	return l.src[l.i] == quote && (l.i+1 == len(l.src) || l.src[l.i+1] != quote)
}

// word reads an unquoted identifier or keyword; E'...' is a string literal
// with backslash escapes.
func (l *sqlLexer) word() sqlToken {
	start := l.i
	for l.i < len(l.src) && isSQLIdentPart(l.src[l.i]) {
		l.advance(1)
	}
	text := l.src[start:l.i]
	if strings.EqualFold(text, "E") && l.i < len(l.src) && l.src[l.i] == '\'' {
		return l.quoted('\'', sqlString, true)
	}
	return sqlToken{kind: sqlIdent, text: text, line: l.lineOf(start)}
}

// dollarQuoted reads $$...$$ or $tag$...$tag$ as one string token.
func (l *sqlLexer) dollarQuoted() sqlToken {
	line := l.line
	tag := sqlDollarTagRe.FindString(l.src[l.i:])
	l.advance(len(tag))
	start := l.i
	end := len(l.src)
	if n := strings.Index(l.src[start:], tag); n >= 0 {
		end = start + n
	}
	l.advance(end - start)
	if end < len(l.src) {
		l.advance(len(tag))
	}
	return sqlToken{kind: sqlString, text: l.src[start:end], line: line}
}

// number reads a numeric literal together with any adjacent unit letters,
// which no statement class reads.
func (l *sqlLexer) number() sqlToken {
	start := l.i
	for l.i < len(l.src) && isSQLNumberByte(l.src[l.i]) {
		l.advance(1)
	}
	return sqlToken{kind: sqlNumber, text: l.src[start:l.i], line: l.lineOf(start)}
}

// lineOf is the line a byte offset lies on, for a token that has been read.
func (l *sqlLexer) lineOf(offset int) int {
	return l.line - strings.Count(l.src[offset:l.i], "\n")
}

func isSQLIdentStart(c byte) bool {
	return c == '_' || c >= 0x80 || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func isSQLDigit(c byte) bool { return '0' <= c && c <= '9' }

func isSQLIdentPart(c byte) bool { return isSQLIdentStart(c) || isSQLDigit(c) }

func isSQLNumberByte(c byte) bool { return c == '.' || isSQLIdentPart(c) }

// sqlCursor reads the tokens after the keyword that starts a statement class.
type sqlCursor struct {
	toks []sqlToken
	i    int
}

// ident consumes an identifier and returns it.
func (c *sqlCursor) ident() (sqlToken, bool) {
	if c.i >= len(c.toks) || c.toks[c.i].kind != sqlIdent {
		return sqlToken{}, false
	}
	c.i++
	return c.toks[c.i-1], true
}

// keyword consumes the keyword when the next token is its unquoted spelling;
// any other token stays for the caller.
func (c *sqlCursor) keyword(word string) bool {
	if c.i >= len(c.toks) {
		return false
	}
	t := c.toks[c.i]
	if t.kind != sqlIdent || t.quoted || !strings.EqualFold(t.text, word) {
		return false
	}
	c.i++
	return true
}

// punct consumes one punctuation character.
func (c *sqlCursor) punct(p string) bool {
	if c.i >= len(c.toks) || c.toks[c.i].kind != sqlPunct || c.toks[c.i].text != p {
		return false
	}
	c.i++
	return true
}

// columnList consumes a parenthesized column list.
func (c *sqlCursor) columnList() {
	if !c.punct("(") {
		return
	}
	for c.i < len(c.toks) && !c.punct(")") {
		c.i++
	}
}

// registryName consumes models_registry, with or without the public schema,
// and returns the token that spells the table. Any other name is not the
// registry, and the cursor then stays where it was.
func (c *sqlCursor) registryName() (sqlToken, bool) {
	start := c.i
	name, ok := c.ident()
	if ok && name.spells("public") {
		if !c.punct(".") {
			ok = false
		} else {
			name, ok = c.ident()
		}
	}
	if !ok || !name.spells("models_registry") {
		c.i = start
		return sqlToken{}, false
	}
	return name, true
}

// registryTarget consumes the registry's name and returns it as the target.
func (c *sqlCursor) registryTarget() []sqlToken {
	if name, ok := c.registryName(); ok {
		return []sqlToken{name}
	}
	return nil
}

// registryRowClasses are the statement classes that add rows to
// models_registry or remove existing ones. Each reads the tokens after the
// class's first keyword and returns the tokens that name the registry among
// the statement's targets. COPY ... TO reads the table and is no match.
var registryRowClasses = []struct {
	class   string
	lead    string
	targets func(*sqlCursor) []sqlToken
}{
	{"INSERT INTO models_registry", "INSERT", insertInto},
	{"COPY models_registry FROM", "COPY", copyFrom},
	{"DELETE FROM models_registry", "DELETE", deleteFrom},
	{"TRUNCATE models_registry", "TRUNCATE", truncate},
}

func insertInto(c *sqlCursor) []sqlToken {
	if !c.keyword("INTO") {
		return nil
	}
	c.keyword("ONLY")
	return c.registryTarget()
}

func copyFrom(c *sqlCursor) []sqlToken {
	names := c.registryTarget()
	c.columnList()
	if len(names) == 0 || !c.keyword("FROM") {
		return nil
	}
	return names
}

func deleteFrom(c *sqlCursor) []sqlToken {
	if !c.keyword("FROM") {
		return nil
	}
	c.keyword("ONLY")
	return c.registryTarget()
}

// truncate reads every target, because the registry may follow another table.
func truncate(c *sqlCursor) []sqlToken {
	c.keyword("TABLE")
	var names []sqlToken
	for {
		c.keyword("ONLY")
		names = append(names, c.registryTarget()...)
		if !c.punct(",") {
			return names
		}
	}
}

// registryHit is one statement of a row class: its class and the line of the
// registry's name.
type registryHit struct {
	class string
	line  int
}

// registryRowHits reports the row statements in SQL. A string literal is read
// as SQL again: dynamic SQL that adds or removes registry rows is reported,
// not parsed.
func registryRowHits(sql string) []registryHit {
	toks := lexSQL(sql)
	var hits []registryHit
	for i, tok := range toks {
		if tok.kind == sqlIdent && !tok.quoted {
			hits = append(hits, statementHits(toks, i)...)
		}
		if tok.kind == sqlString {
			hits = append(hits, literalHits(tok)...)
		}
	}
	return hits
}

// statementHits reports the registry targets of the statement class whose
// first keyword is the token at i.
func statementHits(toks []sqlToken, i int) []registryHit {
	for _, class := range registryRowClasses {
		if !toks[i].spells(class.lead) {
			continue
		}
		var hits []registryHit
		for _, name := range class.targets(&sqlCursor{toks: toks, i: i + 1}) {
			hits = append(hits, registryHit{class: class.class, line: name.line})
		}
		return hits
	}
	return nil
}

// literalHits reads a string literal as SQL again and keeps its lines relative
// to the literal's own first line.
func literalHits(tok sqlToken) []registryHit {
	hits := registryRowHits(tok.text)
	for i := range hits {
		hits[i].line += tok.line - 1
	}
	return hits
}

// registryRowStatements returns the registry row-inserting or row-deleting
// statements in SQL, each as "class at line N".
//
// It reads statement tokens, so a comment between two keywords, a quoted name
// and a TRUNCATE with several targets do not hide a statement. Not seen: SQL
// assembled from pieces at runtime, a table of that name in another schema and
// Unicode-escaped identifiers (U&"...").
func registryRowStatements(sql string) []string {
	hits := registryRowHits(sql)
	statements := make([]string, 0, len(hits))
	for _, h := range hits {
		statements = append(statements, fmt.Sprintf("%s at line %d", h.class, h.line))
	}
	sort.Strings(statements)
	return statements
}

// registryRowViolations lists the seed/delete statements in the given up
// migrations, qualified by file name.
func registryRowViolations(ups []upMigration) []string {
	var violations []string
	for _, u := range ups {
		for _, hit := range registryRowStatements(u.content) {
			violations = append(violations, u.name+": "+hit)
		}
	}
	return violations
}
