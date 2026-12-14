package migrate

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The guard over the shipped up migrations (TestUpMigrationsNeverSeedOrDeleteRegistryRows)
// reads statement tokens, not text.

type sqlTokenKind uint8

const (
	sqlIdent sqlTokenKind = iota
	sqlString
	sqlNumber
	sqlPunct
)

// sqlToken is one lexed token. text is the decoded content of a string or a
// quoted identifier, and quoted tells the two identifier spellings apart.
type sqlToken struct {
	kind   sqlTokenKind
	text   string
	quoted bool
	line   int
}

// spells says whether an identifier names the given lower-case identifier: an
// unquoted name folds its ASCII letters, as PostgreSQL does, and a quoted one
// is exact.
func (t sqlToken) spells(name string) bool {
	if t.kind != sqlIdent {
		return false
	}
	if t.quoted {
		return t.text == name
	}
	return asciiFold(t.text) == asciiFold(name)
}

func (t sqlToken) isPunct(p string) bool { return t.kind == sqlPunct && t.text == p }

func asciiFold(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// sqlDollarTagRe matches a dollar-quote delimiter at the start of the text:
// $$ or $tag$, the tag starting on a letter or underscore.
var sqlDollarTagRe = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*)?\$`)

type sqlLexer struct {
	src  string
	i    int
	line int
}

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

func (l *sqlLexer) skipToLineEnd() {
	if n := strings.IndexByte(l.src[l.i:], '\n'); n >= 0 {
		l.advance(n)
		return
	}
	l.advance(len(l.src) - l.i)
}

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

// quoted reads a string literal or a quoted identifier and decodes it: two
// quotes are one, and in an escape string (E'...') a backslash escapes a
// quote or another backslash; other escape sequences stay as written. An
// unterminated token runs to the end of the text.
func (l *sqlLexer) quoted(quote byte, kind sqlTokenKind, escapes bool) sqlToken {
	line := l.line
	l.advance(1)
	start := l.i
	for l.i < len(l.src) && !l.atClose(quote) {
		if l.atDoubled(quote) || escapes && l.src[l.i] == '\\' {
			l.advance(2)
			continue
		}
		l.advance(1)
	}
	end := l.i
	if end < len(l.src) {
		l.advance(1)
	}
	return sqlToken{kind: kind, text: decodeQuoted(l.src[start:end], quote, escapes), line: line}
}

func (l *sqlLexer) atDoubled(quote byte) bool {
	return l.has(string([]byte{quote, quote}))
}

func (l *sqlLexer) atClose(quote byte) bool {
	return l.src[l.i] == quote && !l.atDoubled(quote)
}

func decodeQuoted(raw string, quote byte, escapes bool) string {
	q := string(quote)
	text := strings.ReplaceAll(raw, q+q, q)
	if escapes {
		text = strings.ReplaceAll(text, `\`+q, q)
		text = strings.ReplaceAll(text, `\"`, `"`)
		text = strings.ReplaceAll(text, `\\`, `\`)
	}
	return text
}

func (l *sqlLexer) word() sqlToken {
	start := l.i
	for l.i < len(l.src) && isSQLIdentPart(l.src[l.i]) {
		l.advance(1)
	}
	text := l.src[start:l.i]
	if (text == "E" || text == "e") && l.i < len(l.src) && l.src[l.i] == '\'' {
		return l.quoted('\'', sqlString, true)
	}
	return sqlToken{kind: sqlIdent, text: text, line: l.lineOf(start)}
}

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

func (l *sqlLexer) number() sqlToken {
	start := l.i
	for l.i < len(l.src) && (l.src[l.i] == '.' || isSQLIdentPart(l.src[l.i])) {
		l.advance(1)
	}
	return sqlToken{kind: sqlNumber, text: l.src[start:l.i], line: l.lineOf(start)}
}

func (l *sqlLexer) lineOf(offset int) int {
	return l.line - strings.Count(l.src[offset:l.i], "\n")
}

func isSQLIdentStart(c byte) bool {
	return c == '_' || c >= 0x80 || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || isSQLDigit(c) || c == '$'
}

func isSQLDigit(c byte) bool { return '0' <= c && c <= '9' }

// sqlCopyFromStdinRe matches the pg_dump line that opens a COPY data block.
var sqlCopyFromStdinRe = regexp.MustCompile(`(?i)^\s*COPY\s+.*\sFROM\s+stdin\s*;\s*(?:--.*)?$`)

// blankCopyData empties the data lines of every COPY ... FROM stdin block and
// keeps the line breaks: pg_dump writes the rows as text up to the "\." line,
// and a row may spell any statement.
func blankCopyData(sql string) string {
	lines := strings.SplitAfter(sql, "\n")
	for i := 0; i < len(lines); i++ {
		if !sqlCopyFromStdinRe.MatchString(lineText(lines[i])) {
			continue
		}
		for i++; i < len(lines) && lineText(lines[i]) != `\.`; i++ {
			lines[i] = blanks(lines[i])
		}
		if i < len(lines) {
			lines[i] = blanks(lines[i])
		}
	}
	return strings.Join(lines, "")
}

func lineText(line string) string { return strings.TrimRight(line, "\r\n") }

func blanks(line string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return r
		}
		return ' '
	}, line)
}

// sqlCursor reads the tokens after the keyword that starts a statement class.
type sqlCursor struct {
	toks []sqlToken
	i    int
}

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
	if c.i >= len(c.toks) || c.toks[c.i].quoted || !c.toks[c.i].spells(word) {
		return false
	}
	c.i++
	return true
}

func (c *sqlCursor) punct(p string) bool {
	if c.i >= len(c.toks) || !c.toks[c.i].isPunct(p) {
		return false
	}
	c.i++
	return true
}

// dotted says whether a dot and an identifier follow, which makes the
// identifier before the cursor a schema.
func (c *sqlCursor) dotted() bool {
	return c.i+1 < len(c.toks) && c.toks[c.i].isPunct(".") && c.toks[c.i+1].kind == sqlIdent
}

// relation consumes one table reference — ONLY, optionally in parentheses, an
// optional schema, the table and an optional inheritance asterisk — and
// returns the table token and whether its schema is the registry's (none, or
// public). The cursor does not move when there is no table.
func (c *sqlCursor) relation() (table sqlToken, inRegistrySchema bool, ok bool) {
	start := c.i
	c.keyword("ONLY")
	paren := c.punct("(")
	table, ok = c.ident()
	inRegistrySchema = ok
	if ok && c.dotted() {
		inRegistrySchema = table.spells("public")
		table = c.toks[c.i+1]
		c.i += 2
	}
	c.punct("*")
	if ok && paren && !c.punct(")") {
		ok = false
	}
	if !ok {
		c.i = start
	}
	return table, inRegistrySchema, ok
}

// registryRelation consumes one table reference and returns its token when
// it is the registry.
func (c *sqlCursor) registryRelation() (sqlToken, bool) {
	table, inSchema, ok := c.relation()
	if !ok || !inSchema || !table.spells("models_registry") {
		return sqlToken{}, false
	}
	return table, true
}

func (c *sqlCursor) registryTarget() []sqlToken {
	if table, ok := c.registryRelation(); ok {
		return []sqlToken{table}
	}
	return nil
}

func (c *sqlCursor) columnList() {
	if !c.punct("(") {
		return
	}
	for c.i < len(c.toks) && !c.punct(")") {
		c.i++
	}
}

// registryRowClasses are the statement classes that add rows to
// models_registry or remove existing ones. Each reads the tokens after the
// class's first keyword and returns the tokens that name the registry among
// the statement's targets.
var registryRowClasses = []struct {
	class   string
	lead    string
	targets func(*sqlCursor) []sqlToken
}{
	{"INSERT INTO models_registry", "INSERT", intoTarget},
	{"MERGE INTO models_registry", "MERGE", intoTarget},
	{"COPY models_registry FROM", "COPY", copyFrom},
	{"DELETE FROM models_registry", "DELETE", deleteFrom},
	{"TRUNCATE models_registry", "TRUNCATE", truncate},
}

func intoTarget(c *sqlCursor) []sqlToken {
	if !c.keyword("INTO") {
		return nil
	}
	return c.registryTarget()
}

// copyFrom reads the pg_dump form as well; COPY ... TO reads the table and is
// no match.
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
	return c.registryTarget()
}

// truncate reads every target, because the registry may follow another table.
// A first target is required: an expression's identifier is no statement.
func truncate(c *sqlCursor) []sqlToken {
	c.keyword("TABLE")
	var names []sqlToken
	for {
		start := c.i
		if table, ok := c.registryRelation(); ok {
			names = append(names, table)
		}
		if start == c.i && len(names) == 0 {
			return nil
		}
		if !c.punct(",") {
			return names
		}
	}
}

type registryHit struct {
	class string
	line  int
}

// sqlStatementOpeners are the keywords after which a statement starts without
// a semicolon (the blocks of a procedural language).
var sqlStatementOpeners = map[string]bool{"begin": true, "then": true, "else": true, "loop": true, "do": true}

// atStatementStart says whether the token at i begins a statement: nothing, a
// semicolon, a parenthesis (a WITH body or a data-modifying CTE) or a block
// keyword precedes it. An identifier inside an expression is no statement.
func atStatementStart(toks []sqlToken, i int) bool {
	if i == 0 {
		return true
	}
	prev := toks[i-1]
	switch prev.kind {
	case sqlPunct:
		return prev.text == ";" || prev.text == "(" || prev.text == ")"
	case sqlIdent:
		return !prev.quoted && sqlStatementOpeners[asciiFold(prev.text)]
	}
	return false
}

// registryRowHits reports the row statements in SQL. A string literal is read
// as SQL again: dynamic SQL that adds or removes registry rows is reported,
// not parsed.
func registryRowHits(sql string) []registryHit {
	toks := lexSQL(blankCopyData(sql))
	var hits []registryHit
	for i, tok := range toks {
		if tok.kind == sqlIdent && !tok.quoted && atStatementStart(toks, i) {
			hits = append(hits, statementHits(toks, i)...)
		}
		if tok.kind == sqlString {
			hits = append(hits, literalHits(tok)...)
		}
	}
	return hits
}

func statementHits(toks []sqlToken, i int) []registryHit {
	var hits []registryHit
	for _, class := range registryRowClasses {
		if !toks[i].spells(class.lead) {
			continue
		}
		for _, table := range class.targets(&sqlCursor{toks: toks, i: i + 1}) {
			hits = append(hits, registryHit{class: class.class, line: table.line})
		}
	}
	return hits
}

func literalHits(tok sqlToken) []registryHit {
	hits := registryRowHits(tok.text)
	for i := range hits {
		hits[i].line += tok.line - 1
	}
	return hits
}

// registryRowStatements returns the registry row-inserting or row-deleting
// statements in SQL, each as "class at line N". It reads tokens, so comments,
// quoted names and multi-target TRUNCATE hide none, and it reads every string
// literal as SQL again. It is not a parser: the classes count only at a
// statement start, an unqualified name is the registry whatever the
// search_path selects, and escapes other than the quote and the backslash
// stay undecoded.
func registryRowStatements(sql string) []string {
	hits := registryRowHits(sql)
	statements := make([]string, 0, len(hits))
	for _, h := range hits {
		statements = append(statements, fmt.Sprintf("%s at line %d", h.class, h.line))
	}
	slices.Sort(statements)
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
