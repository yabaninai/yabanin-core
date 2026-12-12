package handlers

//
// Document-integrity gate for docs/api/admin.openapi.yaml. Inside a YAML flow
// mapping a plain scalar ends at its first comma, so an unquoted
// `description: a, b` is cut after "a" and the rest is read as keyless entries
// of the mapping: parsers and generators get a truncated description plus junk
// keys. TestAdminOpenAPIDocumentHasNoKeylessEntries walks the whole parsed
// document and fails on each keyless entry of a flow mapping that the source
// of the entry tells apart from a key with no value. Two neighbouring defects
// are outside this check: a remainder that itself contains `: ` becomes an
// ordinary keyed pair, and the items of a flow sequence are not judged.
//

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// keylessEntry is one keyless entry of a flow mapping.
type keylessEntry struct {
	Line  int
	Path  string // dotted keys from the document root to the flow mapping
	Key   string // key of the plain scalar before the entry, "" when none precedes it
	Cut   string // text the parser kept of that scalar
	Stray string // text read as a key instead
}

// String names the plain scalar before the entry and the text read as a key.
func (e keylessEntry) String() string {
	if e.Key == "" {
		return fmt.Sprintf("line %d: %s: keyless entry %q in a flow mapping", e.Line, e.Path, e.Stray)
	}
	return fmt.Sprintf("line %d: %s.%s: a comma ends the unquoted value at %q and %q is read as a keyless entry of the mapping — double-quote the whole value",
		e.Line, e.Path, e.Key, e.Cut, e.Stray)
}

// isImplicitEmpty reports whether node is the empty value a mapping entry
// gets when nothing follows its key: a plain, untagged, textless null. The
// text a comma cuts out of an unquoted scalar becomes exactly such an entry; a
// null that is tagged or quoted is spelled out and keeps its style.
func isImplicitEmpty(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null" && node.Value == "" && node.Style == 0
}

// byteOffset returns the byte offset of the 1-based line and column the
// parser reports for a node; the parser counts columns in runes.
func byteOffset(text string, line, column int) int {
	start := 0
	for ; line > 1; line-- {
		start += strings.IndexByte(text[start:], '\n') + 1
	}
	last := text[start:]
	if end := strings.IndexByte(last, '\n'); end >= 0 {
		last = last[:end]
	}
	return start + len(string([]rune(last)[:column-1]))
}

// isBlank reports whether c is a space or a tab.
func isBlank(c byte) bool {
	return c == ' ' || c == '\t'
}

// plainScalarEndsAt reports whether the character at index i of line ends
// the plain scalar it belongs to: a flow indicator does, and so does a ':'
// followed by a blank or the end of the line (`x: y`); `x:` glued to text
// (`3:4`) does not. '?' is deliberately not one of them. The scanner ends a
// plain scalar at a '?' inside a flow collection too and takes it for the key
// indicator, so a flow collection with plain text glued to '?' does not
// parse and the guard never reads it. In a document that does parse, plain
// text glued to '?' belongs to a block key or to a quoted scalar that spans
// lines, where the '?' is not a key indicator.
func plainScalarEndsAt(line string, i int) bool {
	if strings.ContainsRune(",[]{}", rune(line[i])) {
		return true
	}
	return line[i] == ':' && (i+1 == len(line) || isBlank(line[i+1]))
}

// betweenTokensAfter reports whether the scanner is between tokens once the
// character at index i of line is read: it was between tokens or the
// character ends a plain scalar, and the character is a blank or a flow
// indicator rather than the start of a plain scalar.
func betweenTokensAfter(between bool, line string, i int) bool {
	if !between && !plainScalarEndsAt(line, i) {
		return false
	}
	return isBlank(line[i]) || strings.ContainsRune(",[]{}?:", rune(line[i]))
}

// skipQuoted returns the index just past the quoted scalar that opens at
// index i of line. Inside a double-quoted scalar a backslash escapes the
// next character; inside a single-quoted scalar two quotes stand for one. A
// scalar left open on the line runs to the end of the line.
func skipQuoted(line string, i int) int {
	quote := line[i]
	for i++; i < len(line); i++ {
		switch {
		case quote == '"' && line[i] == '\\':
			i++
		case line[i] == quote:
			if quote == '\'' && i+1 < len(line) && line[i+1] == quote {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(line)
}

// commentStart returns the index of the '#' that opens a comment in line, or
// -1 when line has none. A '#' opens a comment where a token starts or after
// a blank: after a flow indicator (`?#`, `,#`) and glued to the closing
// quote of a quoted scalar (`"x"# y`) as well. A quote opens a quoted scalar
// only where a token starts: inside a plain scalar (`it's`, `say "hi`) it is
// plain text, and nothing inside a quoted scalar opens a comment.
//
// Detection limit: line is read on its own; no quote state is carried over
// from the line before. In a quoted scalar that spans lines the text of an
// inner line is read as if it stood between tokens: in `a: {b: "x\ny? # z",
// \n c}` the `?` of the inner line is taken for a key indicator and the bare
// entry `c` is not reported.
func commentStart(line string) int {
	between := true // whether the character at i starts a token
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '#' && (between || isBlank(line[i-1])):
			return i
		case between && (c == '\'' || c == '"'):
			i = skipQuoted(line, i) - 1
		default:
			between = betweenTokensAfter(between, line, i)
		}
	}
	return -1
}

// precededByKeyIndicator reports whether the first character before the
// position of node that is neither blank nor comment is the `?` that marks an
// explicit key.
func precededByKeyIndicator(text string, node *yaml.Node) bool {
	i := byteOffset(text, node.Line, node.Column)
	for i > 0 {
		if strings.ContainsRune(" \t\r\n", rune(text[i-1])) {
			i--
			continue
		}
		start := strings.LastIndexByte(text[:i], '\n') + 1
		if c := commentStart(text[start:i]); c >= 0 {
			i = start + c
			continue
		}
		return text[i-1] == '?'
	}
	return false
}

// isPlainScalar reports whether node is an untagged plain scalar: a value
// written without quotes, which a comma inside it cuts. A tagged plain scalar
// (`!!str x`) is cut by a comma as well but is not recognized here, so an
// entry after it is reported without a name.
func isPlainScalar(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Style == 0
}

// isKeyColonPair reports whether node is the one-pair mapping a flow sequence
// makes of `key: `. Such a pair is written without braces, so the mapping
// starts where its key starts.
func isKeyColonPair(node *yaml.Node) bool {
	if node.Kind != yaml.MappingNode || len(node.Content) != 2 {
		return false
	}
	key, val := node.Content[0], node.Content[1]
	return isImplicitEmpty(val) && key.Line == node.Line && key.Column == node.Column
}

// isWrittenWithoutKey reports whether the entry key → val of a flow mapping
// was written without a key, val being its implicit empty value. The parser
// places that value on the ',' or '}' that ends the entry, so the source from
// the start of key up to val is the key's own spelling for a keyless entry
// and `spelling: ` for a key with nothing after its colon. Reading that source
// again as a sequence item tells the two apart for an ordinary key; an alias
// key cannot be read on its own and is judged by the separator written after
// its name.
func isWrittenWithoutKey(text string, key, val *yaml.Node) bool {
	if precededByKeyIndicator(text, key) {
		return false
	}
	span := text[byteOffset(text, key.Line, key.Column):byteOffset(text, val.Line, val.Column)]
	if key.Kind == yaml.AliasNode {
		return !isAliasKeyed(span, key.Value)
	}
	var entry yaml.Node
	if err := yaml.Unmarshal([]byte("["+span+"]"), &entry); err != nil {
		return !strings.HasSuffix(strings.TrimRight(span, " \t\r\n"), ":")
	}
	items := entry.Content[0].Content
	return len(items) != 1 || !isKeyColonPair(items[0])
}

// isAliasKeyed reports whether span, the source from an alias key `*name` on,
// writes that alias with its key separator: a ':' right after the name and
// optional blanks, followed by a blank, a flow indicator or the end of the
// span. An alias cannot be read on its own, so its separator is read from the
// source.
func isAliasKeyed(span, name string) bool {
	rest, ok := strings.CutPrefix(span, "*"+name)
	if !ok {
		return false
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	if !strings.HasPrefix(rest, ":") {
		return false
	}
	return len(rest) == 1 || strings.ContainsRune(" \t\r\n,[]{}", rune(rest[1]))
}

// keylessEntries lists every keyless entry of the flow mappings under node;
// path is the dotted keys (sequence items as [i]) that lead to node and text
// is the YAML source node was parsed from.
func keylessEntries(node *yaml.Node, path, text string) []keylessEntry {
	var out []keylessEntry
	switch node.Kind {
	case yaml.MappingNode:
		if node.Style&yaml.FlowStyle != 0 {
			out = append(out, flowMappingKeylessEntries(node, path, text)...)
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, val := node.Content[i], node.Content[i+1]
			out = append(out, keylessEntries(val, path+"."+key.Value, text)...)
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			out = append(out, keylessEntries(item, fmt.Sprintf("%s[%d]", path, i), text)...)
		}
	}
	return out
}

// flowMappingKeylessEntries lists the keyless entries of one flow mapping.
// An entry is tied to the nearest earlier entry that has a value only when
// that value is an untagged plain scalar, which a comma cuts; otherwise it is
// reported on its own.
func flowMappingKeylessEntries(mapping *yaml.Node, path, text string) []keylessEntry {
	var out []keylessEntry
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, val := mapping.Content[i], mapping.Content[i+1]
		if !isImplicitEmpty(val) || !isWrittenWithoutKey(text, key, val) {
			continue
		}
		cut := i - 2
		for cut >= 0 && isImplicitEmpty(mapping.Content[cut+1]) {
			cut -= 2
		}
		entry := keylessEntry{Line: key.Line, Path: path, Stray: key.Value}
		if cut >= 0 && isPlainScalar(mapping.Content[cut+1]) {
			entry.Key = mapping.Content[cut].Value
			entry.Cut = mapping.Content[cut+1].Value
		}
		out = append(out, entry)
	}
	return out
}

// parseSpecSource parses raw into a document node the way loadSpecDocument
// parses a spec file, and returns the node with the text it was parsed from.
func parseSpecSource(t *testing.T, raw []byte) (string, *yaml.Node) {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		t.Fatalf("spec did not parse into a document")
	}
	return string(raw), doc.Content[0]
}

// TestAdminOpenAPIDocumentHasNoKeylessEntries fails on each flow-mapping
// entry of the admin spec that was written without a key and that the source
// of the entry tells apart from a key with no value — normally text a comma
// cut out of an unquoted scalar.
func TestAdminOpenAPIDocumentHasNoKeylessEntries(t *testing.T) {
	raw, err := os.ReadFile(adminOpenAPISpec)
	if err != nil {
		t.Fatalf("read spec %s: %v", adminOpenAPISpec, err)
	}
	text, doc := parseSpecSource(t, raw)
	for _, entry := range keylessEntries(doc, "", text) {
		t.Errorf("%s: %s", adminOpenAPISpec, entry)
	}
}

// TestKeylessEntries pins the detector in both directions: quoted values,
// plain scalars in a block mapping and explicitly spelled nulls stay silent,
// and so does a key with nothing after its colon, whatever comment stands next
// to it; a bare entry of a flow mapping — text a comma cut out of an unquoted
// scalar or otherwise — is reported, naming the plain scalar before it only
// when a comma could have cut that scalar.
func TestKeylessEntries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		snippet string
		want    []keylessEntry
	}{
		{
			name:    "double-quoted value produces no finding",
			snippet: `responses: {"400": {description: "a, b, c"}}`,
		},
		{
			name:    "a plain scalar in a block mapping produces no finding",
			snippet: "responses:\n  \"400\":\n    description: a, b, c",
		},
		{
			name:    "explicitly spelled nulls, an empty string and an empty sequence produce no findings",
			snippet: `a: {b: null, c: ~, d: "", e: []}`,
		},
		{
			name:    "a key with nothing after its colon produces no finding",
			snippet: `a: {b: present, metadata: }`,
		},
		{
			name:    "a key with an explicitly tagged null produces no finding",
			snippet: `a: {b: present, metadata: !!null ""}`,
		},
		{
			name:    "an explicit key with no value produces no finding",
			snippet: `a: {? metadata, b: present}`,
		},
		{
			name:    "an explicit key with a comment before the key produces no finding",
			snippet: "a: {? # why\n metadata, b: present}",
		},
		{
			name:    "a comment glued to the explicit key indicator produces no finding",
			snippet: "a: {?# why\n metadata, b: present}",
		},
		{
			name:    "a quote inside a plain scalar does not hide the explicit key indicator",
			snippet: "a: {b: it's, ? # why\n metadata}",
		},
		{
			name:    "an alias used as a key with no value produces no finding",
			snippet: "a: &none 1\nb: {c: *none, *none: }",
		},
		{
			name:    "an alias key with a comment in place of its value produces no finding",
			snippet: "a: &field metadata\nb: {status: ok, *field: # null until configured\n}",
		},
		{
			name:    "an alias key with its colon at the end of the line produces no finding",
			snippet: "a: &field metadata\nb: {status: ok, *field:\n}",
		},
		{
			name:    "unquoted description is cut at every comma",
			snippet: `responses: {"400": {description: a, b, c}}`,
			want: []keylessEntry{
				{Line: 1, Path: ".responses.400", Key: "description", Cut: "a", Stray: "b"},
				{Line: 1, Path: ".responses.400", Key: "description", Cut: "a", Stray: "c"},
			},
		},
		{
			name:    "a quoted value is not named as cut",
			snippet: `responses: {"400": {description: "a", b, c}}`,
			want: []keylessEntry{
				{Line: 1, Path: ".responses.400", Stray: "b"},
				{Line: 1, Path: ".responses.400", Stray: "c"},
			},
		},
		{
			name:    "a question mark inside a comment does not mark an explicit key",
			snippet: "a: {b: 1, # ok?\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Key: "b", Cut: "1", Stray: "c"},
			},
		},
		{
			name:    "a comment glued to the comma does not hide a bare entry",
			snippet: "a: {b: 1,# ok?\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Key: "b", Cut: "1", Stray: "c"},
			},
		},
		{
			name:    "a quote inside a plain scalar does not hide the comment before a bare entry",
			snippet: "a: {b: it's, # ok?\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Key: "b", Cut: "it's", Stray: "c"},
			},
		},
		{
			name:    "a double quote inside a plain scalar does not hide the comment before a bare entry",
			snippet: "a: {b: say \"hi, # ok?\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Key: "b", Cut: `say "hi`, Stray: "c"},
			},
		},
		{
			name:    "a quoted scalar holding a question mark and a hash is not a comment",
			snippet: "a: {b: \"x? # y\",\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Stray: "c"},
			},
		},
		{
			name:    "an escaped double quote does not end a double-quoted scalar",
			snippet: "a: {b: \"x\\\"? # y\",\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Stray: "c"},
			},
		},
		{
			name:    "two single quotes inside a single-quoted scalar do not end it",
			snippet: "a: {b: 'it''s? # y',\n c}",
			want: []keylessEntry{
				{Line: 2, Path: ".a", Stray: "c"},
			},
		},
		{
			name:    "a question mark glued to text in a block key is not a key indicator",
			snippet: `x?# y: {c, d}`,
			want: []keylessEntry{
				{Line: 1, Path: ".x?# y", Stray: "c"},
				{Line: 1, Path: ".x?# y", Stray: "d"},
			},
		},
		{
			name:    "a question mark glued to a hash inside a quoted scalar spanning lines does not hide a bare entry",
			snippet: "a: {b: \"x\n y?# z\",\n c}",
			want: []keylessEntry{
				{Line: 3, Path: ".a", Stray: "c"},
			},
		},
		{
			name:    "stray text may itself contain a colon",
			snippet: `a: {description: x, 3:4, note:}`,
			want: []keylessEntry{
				{Line: 1, Path: ".a", Key: "description", Cut: "x", Stray: "3:4"},
				{Line: 1, Path: ".a", Key: "description", Cut: "x", Stray: "note:"},
			},
		},
		{
			name:    "a bare alias is reported",
			snippet: "a: &none 1\nb: {c: 1, *none}",
			want: []keylessEntry{
				{Line: 2, Path: ".b", Key: "c", Cut: "1", Stray: "none"},
			},
		},
		{
			name:    "a bare mapping is reported",
			snippet: `a: {description: x, {note: }}`,
			want: []keylessEntry{
				{Line: 1, Path: ".a", Key: "description", Cut: "x", Stray: ""},
			},
		},
		{
			name:    "a bare entry in a mapping inside a sequence is reported",
			snippet: "parameters: [{name: x, summary: a, b, schema: {type: string}}]",
			want: []keylessEntry{
				{Line: 1, Path: ".parameters[0]", Key: "summary", Cut: "a", Stray: "b"},
			},
		},
		{
			name:    "a colon glued to the comma is part of the stray text",
			snippet: `a: {description:, schema: {type: string}}`,
			want: []keylessEntry{
				{Line: 1, Path: ".a", Stray: "description:"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, doc := parseSpecSource(t, []byte(tc.snippet))
			got := keylessEntries(doc, "", text)
			if len(got) != len(tc.want) {
				t.Fatalf("keylessEntries = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("keylessEntries[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
	if !strings.Contains(keylessEntry{Line: 7, Path: "responses.400", Key: "description", Cut: "a", Stray: "b"}.String(), `double-quote the whole value`) {
		t.Errorf("the report must tell the author to double-quote the value")
	}
}
