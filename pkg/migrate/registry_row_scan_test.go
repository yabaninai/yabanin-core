package migrate

import (
	"fmt"
	"slices"
	"strings"
)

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

// isKeyword says whether an unquoted identifier is the given keyword.
func (t sqlToken) isKeyword(word string) bool {
	return t.kind == sqlIdent && !t.quoted && asciiFold(t.text) == asciiFold(word)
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
		if opensCopyData(toks) {
			l.skipCopyData()
		}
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

// skipToLineEnd passes a line comment, which ends at LF or at a lone CR.
func (l *sqlLexer) skipToLineEnd() {
	l.advance(len(leadingLine(l.src[l.i:])))
}

// skipLine passes the rest of the current line and its line break.
func (l *sqlLexer) skipLine() {
	l.advance(len(leadingLine(l.src[l.i:])))
	if l.has("\r\n") {
		l.advance(2)
	} else if l.has("\n") || l.has("\r") {
		l.advance(1)
	}
}

func leadingLine(s string) string {
	if n := strings.IndexAny(s, "\r\n"); n >= 0 {
		return s[:n]
	}
	return s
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
	case c == '$' && dollarTagLen(l.src[l.i:]) > 0:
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

// dollarTagLen returns the length of the dollar-quote delimiter at the start
// of s — $$ or $tag$, the tag being an identifier — or 0.
func dollarTagLen(s string) int {
	if len(s) < 2 || s[0] != '$' {
		return 0
	}
	i := 1
	if isSQLIdentStart(s[1]) {
		for i++; i < len(s) && isSQLIdentPart(s[i]) && s[i] != '$'; i++ {
		}
	}
	if i < len(s) && s[i] == '$' {
		return i + 1
	}
	return 0
}

func (l *sqlLexer) dollarQuoted() sqlToken {
	line := l.line
	tag := l.src[l.i : l.i+dollarTagLen(l.src[l.i:])]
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

// opensCopyData says whether the statement that just ended with the last
// token is COPY ... FROM stdin, whose rows follow as text.
func opensCopyData(toks []sqlToken) bool {
	last := len(toks) - 1
	if last < 0 || !toks[last].isPunct(";") {
		return false
	}
	start := last
	for start > 0 && !toks[start-1].isPunct(";") {
		start--
	}
	toks = toks[start:last]
	if len(toks) == 0 || !toks[0].isKeyword("COPY") {
		return false
	}
	for i := 1; i+1 < len(toks); i++ {
		if toks[i].isKeyword("FROM") && toks[i+1].isKeyword("stdin") {
			return true
		}
	}
	return false
}

// skipCopyData passes the rows of a COPY ... FROM stdin block: the rest of the
// header line, then every line up to the "\." that ends the data. The rows
// are text, so one may hold any quote or statement.
func (l *sqlLexer) skipCopyData() {
	l.skipLine()
	for l.i < len(l.src) && leadingLine(l.src[l.i:]) != `\.` {
		l.skipLine()
	}
	l.skipLine()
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
	if c.i >= len(c.toks) || !c.toks[c.i].isKeyword(word) {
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
// identifier before the cursor part of a qualified name.
func (c *sqlCursor) dotted() bool {
	return c.i+1 < len(c.toks) && c.toks[c.i].isPunct(".") && c.toks[c.i+1].kind == sqlIdent
}

// dottedName consumes identifiers separated by dots and leaves a dot that is
// not followed by an identifier.
func (c *sqlCursor) dottedName() []sqlToken {
	tok, ok := c.ident()
	if !ok {
		return nil
	}
	parts := []sqlToken{tok}
	for c.dotted() {
		c.i += 2
		parts = append(parts, c.toks[c.i-1])
	}
	return parts
}

// relation consumes one table reference — ONLY, optionally in parentheses, an
// optional schema or database and schema, the table and an optional
// inheritance asterisk — and returns the table token and whether its schema is
// the registry's (none, or public). The cursor does not move when there is no
// table.
func (c *sqlCursor) relation() (table sqlToken, inRegistrySchema bool, ok bool) {
	start := c.i
	c.keyword("ONLY")
	paren := c.punct("(")
	parts := c.dottedName()
	ok = len(parts) > 0
	inRegistrySchema = ok && (len(parts) == 1 || parts[len(parts)-2].spells("public"))
	c.punct("*")
	if ok && paren && !c.punct(")") {
		ok = false
	}
	if !ok {
		c.i = start
		return sqlToken{}, false, false
	}
	return parts[len(parts)-1], inRegistrySchema, true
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
	{"MERGE INTO models_registry", "MERGE", mergeInto},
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

// mergeInto reports the registry as a MERGE target only when an action of the
// statement changes rows.
func mergeInto(c *sqlCursor) []sqlToken {
	names := intoTarget(c)
	if len(names) == 0 || !mergeChangesRows(c.toks, c.i) {
		return nil
	}
	return names
}

// mergeChangesRows says whether a WHEN ... THEN action from the token at i to
// the end of the statement updates, inserts or deletes. An action it cannot
// read changes rows, so a condition that holds a THEN of its own counts.
func mergeChangesRows(toks []sqlToken, i int) bool {
	depth, quiet := 0, false
	for ; i < len(toks) && !toks[i].isPunct(";"); i++ {
		switch t := toks[i]; {
		case t.isPunct("("):
			depth++
		case t.isPunct(")"):
			depth--
		case depth == 0 && t.isKeyword("THEN"):
			if !isDoNothing(toks[i+1:]) {
				return true
			}
			quiet = true
		}
	}
	return !quiet
}

func isDoNothing(action []sqlToken) bool {
	return len(action) > 1 && action[0].isKeyword("DO") && action[1].isKeyword("NOTHING")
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
var sqlStatementOpeners = map[string]bool{"begin": true, "then": true, "else": true, "loop": true, "do": true, "atomic": true}

// atStatementStart says whether the token at i begins a statement: nothing, a
// semicolon, a closing parenthesis (the main statement of a WITH) or a block
// keyword precedes it, or an opening parenthesis that follows AS or
// MATERIALIZED (the body of a CTE). An identifier inside an expression is no
// statement.
func atStatementStart(toks []sqlToken, i int) bool {
	if i == 0 {
		return true
	}
	prev := toks[i-1]
	switch prev.kind {
	case sqlPunct:
		switch prev.text {
		case ";", ")":
			return true
		case "(":
			return i > 1 && (toks[i-2].isKeyword("AS") || toks[i-2].isKeyword("MATERIALIZED"))
		}
	case sqlIdent:
		return !prev.quoted && sqlStatementOpeners[asciiFold(prev.text)]
	}
	return false
}

// statementLead returns the index of the first token of the statement that
// holds the token at i.
func statementLead(toks []sqlToken, i int) int {
	for ; i > 0 && !atStatementStart(toks, i); i-- {
	}
	return i
}

// registryRowHits reports the row statements in SQL. A string literal is read
// as SQL again: dynamic SQL that adds or removes registry rows is reported,
// not parsed.
func registryRowHits(sql string) []registryHit {
	toks := lexSQL(sql)
	var hits []registryHit
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		switch {
		case tok.isKeyword("EXPLAIN") && atStatementStart(toks, i):
			stmt, runs := explainPrefix(toks, i)
			if runs {
				hits = append(hits, statementHits(toks, stmt)...)
			}
			i = stmt
		case tok.kind == sqlIdent && !tok.quoted && atStatementStart(toks, i):
			hits = append(hits, statementHits(toks, i)...)
		case tok.kind == sqlString && !isCommentText(toks, i):
			i += literalHits(toks, i, &hits)
		}
	}
	return hits
}

// explainPrefix returns the index of the statement under the EXPLAIN at i and
// whether EXPLAIN executes it: ANALYZE stands before the statement or among
// its options; a plain EXPLAIN runs nothing.
func explainPrefix(toks []sqlToken, i int) (stmt int, runs bool) {
	j := i + 1
	if j < len(toks) && toks[j].isPunct("(") {
		runs = containsKeyword(toks[j:closeParen(toks, j)], "ANALYZE")
		j = closeParen(toks, j) + 1
	}
	for ; j < len(toks) && isExplainModifier(toks[j]); j++ {
		runs = runs || toks[j].isKeyword("ANALYZE")
	}
	return j, runs
}

func isExplainModifier(t sqlToken) bool {
	return t.isKeyword("ANALYZE") || t.isKeyword("VERBOSE")
}

// closeParen returns the index of the parenthesis that closes the one at
// open, or the end of the tokens.
func closeParen(toks []sqlToken, open int) int {
	depth := 0
	for i := open; i < len(toks); i++ {
		switch {
		case toks[i].isPunct("("):
			depth++
		case toks[i].isPunct(")"):
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}

func containsKeyword(toks []sqlToken, word string) bool {
	return slices.ContainsFunc(toks, func(t sqlToken) bool { return t.isKeyword(word) })
}

// isCommentText says whether the string at i is the text of a COMMENT
// statement: prose that may spell a statement.
func isCommentText(toks []sqlToken, i int) bool {
	return i > 0 && toks[i-1].isKeyword("IS") && toks[statementLead(toks, i)].isKeyword("COMMENT")
}

// literalHits reads the run of string literals from i — PostgreSQL joins the
// literals that a newline separates — as SQL again and appends the hits with
// the line of the first literal added. It returns the index of the run's last
// literal relative to i.
func literalHits(toks []sqlToken, i int, hits *[]registryHit) int {
	end := i
	for end+1 < len(toks) && toks[end+1].kind == sqlString {
		end++
	}
	texts := make([]string, 0, end-i+1)
	for _, tok := range toks[i : end+1] {
		texts = append(texts, tok.text)
	}
	for _, h := range registryRowHits(strings.Join(texts, "\n")) {
		h.line += toks[i].line - 1
		*hits = append(*hits, h)
	}
	return end - i
}

func statementHits(toks []sqlToken, i int) []registryHit {
	var hits []registryHit
	for _, class := range registryRowClasses {
		if !toks[i].isKeyword(class.lead) {
			continue
		}
		for _, table := range class.targets(&sqlCursor{toks: toks, i: i + 1}) {
			hits = append(hits, registryHit{class: class.class, line: table.line})
		}
	}
	return hits
}

// registryRowStatements lists the INSERT, MERGE, COPY FROM, DELETE and TRUNCATE
// statements that target models_registry, each as "class at line N". It reads
// tokens, not a parse tree: an unqualified name is the registry under any
// search_path, a literal that spells a statement is reported, and
// Unicode-escape identifiers and \x or \u string escapes are not decoded.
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
