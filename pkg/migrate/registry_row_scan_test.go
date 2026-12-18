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
// quoted identifier; quoted tells the two identifier spellings apart.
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

func (t sqlToken) isKeyword(word string) bool {
	return t.kind == sqlIdent && !t.quoted && asciiFold(t.text) == asciiFold(word)
}

func (t sqlToken) inKeywords(words map[string]bool) bool {
	return t.kind == sqlIdent && !t.quoted && words[asciiFold(t.text)]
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
	// escapes is set after an escape string (E'...') and stays set across the
	// bare strings that follow it directly; it does not check for a newline.
	escapes bool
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
	l.line += l.lineBreaks(l.i, end)
	l.i = end
}

// lineBreaks counts the line breaks from a to b: every LF, and every CR that
// no LF follows.
func (l *sqlLexer) lineBreaks(a, b int) int {
	n := strings.Count(l.src[a:b], "\n")
	for ; a < b; a++ {
		if l.src[a] == '\r' && (a+1 == len(l.src) || l.src[a+1] != '\n') {
			n++
		}
	}
	return n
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

// token reads the next token. A Unicode-escaped name or string (U&"...", U&'...')
// is one token; its escapes stay undecoded.
func (l *sqlLexer) token() sqlToken {
	start := l.i
	escapes := l.escapes
	l.escapes = false
	switch c := l.src[l.i]; {
	case c == '\'':
		tok := l.quoted('\'', sqlString, escapes)
		l.escapes = escapes
		return tok
	case c == '"':
		tok := l.quoted('"', sqlIdent, false)
		tok.quoted = true
		return tok
	case c == '$' && dollarTagLen(l.src[l.i:]) > 0:
		return l.dollarQuoted()
	case l.unicodeEscape() != 0:
		return l.unicodeQuoted()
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
// quotes are one, and in an escape string (E'...') a backslash escapes a quote
// or another backslash. Other escapes stay as written; an unterminated token
// runs to the end of the text.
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
		l.escapes = true
		return l.quoted('\'', sqlString, true)
	}
	return sqlToken{kind: sqlIdent, text: text, line: l.lineOf(start)}
}

// unicodeEscape returns the quote character of the Unicode-escaped name or
// string at the cursor, and 0 at any other token.
func (l *sqlLexer) unicodeEscape() byte {
	rest := l.src[l.i:]
	if len(rest) < 3 || !strings.EqualFold(rest[:2], "u&") {
		return 0
	}
	switch rest[2] {
	case '"', '\'':
		return rest[2]
	}
	return 0
}

func (l *sqlLexer) unicodeQuoted() sqlToken {
	quote := l.unicodeEscape()
	l.advance(len("U&"))
	tok := l.quoted(quote, sqlString, false)
	if quote == '"' {
		tok.kind, tok.quoted = sqlIdent, true
	}
	return tok
}

// dollarTagLen returns the length of the dollar-quote delimiter at the start
// of s — $$ or $tag$, the tag being an identifier without $ — or 0.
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

// sinceSemicolon returns the tokens from the start of the statement that
// holds i, after the previous semicolon, to the end of the tokens.
func sinceSemicolon(toks []sqlToken, i int) []sqlToken {
	for 0 < i && !toks[i-1].isPunct(";") {
		i--
	}
	return toks[i:]
}

// opensCopyData says whether the statement that just ended with the last
// token is COPY table [(columns)] FROM stdin, whose rows follow as text. A
// query in parentheses and a variable named copy are no such statement.
func opensCopyData(toks []sqlToken) bool {
	last := len(toks) - 1
	if last < 0 || !toks[last].isPunct(";") {
		return false
	}
	c := &sqlCursor{toks: sinceSemicolon(toks, last)}
	if !c.keyword("COPY") || len(c.dottedName()) == 0 {
		return false
	}
	if c.punct("(") {
		c.i = min(closeParen(c.toks, c.i-1)+1, len(c.toks))
	}
	return c.keyword("FROM") && c.keyword("stdin")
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

// keyword consumes the keyword; any other token stays for the caller.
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

func (c *sqlCursor) dotted() bool {
	return c.i+1 < len(c.toks) && c.toks[c.i].isPunct(".") && c.toks[c.i+1].kind == sqlIdent
}

// dottedName consumes identifiers separated by dots, each with its optional
// UESCAPE suffix; a dot without an identifier after it stays.
func (c *sqlCursor) dottedName() []sqlToken {
	tok, ok := c.ident()
	if !ok {
		return nil
	}
	parts := []sqlToken{tok}
	c.uescape()
	for c.dotted() {
		c.i += 2
		parts = append(parts, c.toks[c.i-1])
		c.uescape()
	}
	return parts
}

// uescape passes the UESCAPE '...' suffix that may follow a Unicode-escaped name.
func (c *sqlCursor) uescape() {
	if c.keyword("UESCAPE") {
		c.i = min(c.i+1, len(c.toks))
	}
}

// relation consumes one table reference — ONLY, a qualified name, an optional
// inheritance asterisk, and parentheses, which PostgreSQL allows after ONLY —
// and returns the table and whether its schema is public or none. The cursor
// does not move when there is no table.
func (c *sqlCursor) relation() (table sqlToken, inRegistrySchema bool, ok bool) {
	start := c.i
	paren := c.keyword("ONLY") && c.punct("(")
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
	class string
	lead  string
	// inParen says whether the class can open a statement in parentheses: a
	// CTE body or a rule action holds no COPY and no TRUNCATE.
	inParen bool
	targets func(*sqlCursor) []sqlToken
}{
	{"INSERT INTO models_registry", "INSERT", true, intoTarget},
	{"MERGE INTO models_registry", "MERGE", true, mergeInto},
	{"COPY models_registry FROM", "COPY", false, copyFrom},
	{"DELETE FROM models_registry", "DELETE", true, deleteFrom},
	{"TRUNCATE models_registry", "TRUNCATE", false, truncate},
}

func intoTarget(c *sqlCursor) []sqlToken {
	if !c.keyword("INTO") {
		return nil
	}
	return c.registryTarget()
}

// copyFrom matches no COPY ... TO, which reads the table.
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

// mergeInto reports the registry as a MERGE target unless every THEN it
// reads is followed by DO NOTHING.
func mergeInto(c *sqlCursor) []sqlToken {
	names := intoTarget(c)
	if len(names) == 0 || !mergeChangesRows(c.toks, c.i) {
		return nil
	}
	return names
}

// isName says whether the token at i is used as a name — the column of a
// dotted name, or the alias after AS — so a keyword there is no keyword.
func isName(toks []sqlToken, i int) bool {
	return i > 0 && (toks[i-1].isPunct(".") || toks[i-1].isKeyword("AS"))
}

// mergeChangesRows says whether a THEN at parenthesis depth zero from the
// token at i to the end of the statement is followed by other than DO NOTHING.
// A THEN inside a subquery or a CASE is no action.
func mergeChangesRows(toks []sqlToken, i int) bool {
	depth, quiet := 0, false
	for ; i < len(toks) && !toks[i].isPunct(";"); i++ {
		switch {
		case isName(toks, i):
		case nesting(toks[i]) == 1:
			depth++
		case nesting(toks[i]) == -1:
			depth--
		case depth < 1 && toks[i].isKeyword("THEN"):
			if isDoNothing(toks[i+1:]) {
				quiet = true
				continue
			}
			return true
		}
	}
	return !quiet
}

func nesting(t sqlToken) int {
	switch {
	case t.isPunct("(") || t.isKeyword("CASE"):
		return 1
	case t.isPunct(")") || t.isKeyword("END"):
		return -1
	}
	return 0
}

func isDoNothing(action []sqlToken) bool {
	return len(action) > 1 && action[0].isKeyword("DO") && action[1].isKeyword("NOTHING")
}

// truncate reads every target, because the registry may follow another table.
// Without a first target there is no statement.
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
// a semicolon: the blocks of a procedural language and the actions of a rule.
var sqlStatementOpeners = map[string]bool{
	"begin": true, "then": true, "else": true, "loop": true, "do": true, "atomic": true, "also": true, "instead": true,
}

// sqlParenOpeners are the keywords after which a parenthesis holds a statement
// or a statement list: the body of a CTE or the action of a rule.
var sqlParenOpeners = map[string]bool{"as": true, "materialized": true, "also": true, "instead": true}

// atStatementStart says whether the token at i begins a statement: nothing, a
// semicolon, a closing parenthesis or an opener keyword precedes it, or an
// opening parenthesis does that follows a paren opener. An identifier inside
// an expression is no statement.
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
			return i > 1 && toks[i-2].inKeywords(sqlParenOpeners)
		}
	case sqlIdent:
		return prev.inKeywords(sqlStatementOpeners)
	}
	return false
}

// registryRowHits reports the row statements in SQL. A string literal is read
// as SQL again; SQL assembled from expressions is not.
func registryRowHits(sql string) []registryHit {
	toks := lexSQL(sql)
	var hits []registryHit
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		switch {
		case tok.isKeyword("EXPLAIN") && atStatementStart(toks, i):
			i = explainedEnd(toks, i, &hits)
		case tok.kind == sqlIdent && !tok.quoted && atStatementStart(toks, i):
			hits = append(hits, statementHits(toks, i)...)
		case tok.kind == sqlString:
			end := stringRunEnd(toks, i)
			if !isCommentText(toks, i) {
				hits = append(hits, literalRun(toks, i, end)...)
			}
			i = end
		}
	}
	return hits
}

// explainedEnd appends the hits of the statement under the EXPLAIN at i when
// EXPLAIN runs it, and returns the index the scan continues after: a statement
// that is not run is passed over whole.
func explainedEnd(toks []sqlToken, i int, hits *[]registryHit) int {
	stmt, runs := explainPrefix(toks, i)
	switch {
	case !runs:
		return statementEnd(toks, stmt)
	case stmt < len(toks):
		*hits = append(*hits, statementHits(toks, stmt)...)
		return stmt
	}
	return i
}

// statementEnd returns the index of the semicolon that ends the statement
// holding i, or the end of the tokens.
func statementEnd(toks []sqlToken, i int) int {
	depth := 0
	for ; i < len(toks); i++ {
		switch {
		case toks[i].isPunct("("):
			depth++
		case toks[i].isPunct(")"):
			depth--
		case depth == 0 && toks[i].isPunct(";"):
			return i
		}
	}
	return len(toks)
}

// explainPrefix returns the index of the statement under the EXPLAIN at i — the
// end of the tokens when none follows — and whether EXPLAIN executes it.
// ANALYZE runs the statement unless its option value is false, off or 0.
func explainPrefix(toks []sqlToken, i int) (stmt int, runs bool) {
	j := i + 1
	if j < len(toks) && toks[j].isPunct("(") {
		groupEnd := min(closeParen(toks, j)+1, len(toks))
		runs = analyzeOption(toks, j, groupEnd)
		j = groupEnd
	}
	for ; j < len(toks) && isExplainModifier(toks[j]); j++ {
		runs = runs || toks[j].isKeyword("ANALYZE")
	}
	return j, runs
}

// analyzeOption says whether ANALYZE is on; given twice, its last value counts.
func analyzeOption(toks []sqlToken, open, end int) bool {
	runs := false
	for k := open; k < end; k++ {
		if toks[k].isKeyword("ANALYZE") {
			runs = k+1 >= end || !explainOff(toks[k+1])
		}
	}
	return runs
}

// explainOff says whether an EXPLAIN option value is the off spelling: false,
// off or zero, also quoted as a string.
func explainOff(t sqlToken) bool {
	if t.kind == sqlNumber {
		return strings.TrimLeft(t.text, "0") == ""
	}
	if t.kind == sqlString {
		t = sqlToken{kind: sqlIdent, text: t.text}
	}
	return t.isKeyword("FALSE") || t.isKeyword("OFF") || t.text == "0"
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

// isCommentText says whether the string at i is the text of a COMMENT
// statement: prose that may spell a statement.
func isCommentText(toks []sqlToken, i int) bool {
	if i == 0 || !toks[i-1].isKeyword("IS") {
		return false
	}
	stmt := sinceSemicolon(toks, i)
	return len(stmt) > 0 && stmt[0].isKeyword("COMMENT")
}

// stringRunEnd returns the index of the last of the string literals that
// follow i without another token between them.
func stringRunEnd(toks []sqlToken, i int) int {
	for i+1 < len(toks) && toks[i+1].kind == sqlString {
		i++
	}
	return i
}

// literalRun reads the literals from first to last as one, as PostgreSQL joins
// the literals a newline separates, without a byte between them, and returns
// their hits with the line of the first literal added.
func literalRun(toks []sqlToken, first, last int) []registryHit {
	var text strings.Builder
	for _, tok := range toks[first : last+1] {
		text.WriteString(tok.text)
	}
	var hits []registryHit
	for _, h := range registryRowHits(text.String()) {
		h.line += toks[first].line - 1
		hits = append(hits, h)
	}
	return hits
}

func statementHits(toks []sqlToken, i int) []registryHit {
	var hits []registryHit
	inParen := i > 0 && toks[i-1].isPunct("(")
	for _, class := range registryRowClasses {
		if !toks[i].isKeyword(class.lead) || inParen && !class.inParen {
			continue
		}
		for _, table := range class.targets(&sqlCursor{toks: toks, i: i + 1}) {
			hits = append(hits, registryHit{class: class.class, line: table.line})
		}
	}
	return hits
}

// registryRowStatements reads tokens, not a parse tree, and reports the INSERT, MERGE, COPY, DELETE and TRUNCATE
// statements that target models_registry unqualified or under public ("class at line N"); read-only SQL may be reported.
// A literal is read as SQL again, except COMMENT text opening its statement or one EXPLAIN does not run. Not read:
// expression-assembled SQL; PREPARE/EXECUTE of SQL (PL/pgSQL EXECUTE of a literal is read); a CTE's SEARCH/CYCLE tail;
// the source query of a PL/pgSQL loop; \x, \u, octal and U& escapes.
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
