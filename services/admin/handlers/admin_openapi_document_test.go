package handlers

//
// Document-integrity gate for docs/api/admin.openapi.yaml. Inside a YAML flow
// mapping a plain scalar ends at its first comma, so an unquoted
// `description: a, b` is cut after "a" and the rest is read as keyless entries
// of the mapping: parsers and generators get a truncated description plus junk
// keys. None of the other spec gates reads description values, so they stay
// green over it. TestAdminOpenAPIDocumentHasNoKeylessEntries walks the whole
// parsed document and fails on every keyless entry, wherever it appears.
//

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// keylessEntry is one keyless entry of a flow mapping.
type keylessEntry struct {
	Line  int
	Path  string // dotted keys from the document root to the flow mapping
	Key   string // key of the scalar the comma cut, "" when no valued entry precedes it
	Cut   string // text the parser kept of that scalar
	Stray string // text read as a key instead
}

// String names the cut scalar and the text it lost.
func (e keylessEntry) String() string {
	if e.Key == "" {
		return fmt.Sprintf("line %d: %s: keyless entry %q in a flow mapping", e.Line, e.Path, e.Stray)
	}
	return fmt.Sprintf("line %d: %s.%s: a comma ends the unquoted value at %q and %q is read as a keyless entry of the mapping — double-quote the whole value",
		e.Line, e.Path, e.Key, e.Cut, e.Stray)
}

// isImplicitEmpty reports whether node is the empty value a mapping entry
// gets when nothing follows its key. The text a comma cuts out of an
// unquoted scalar becomes exactly such an entry; an explicit null is
// spelled out and keeps its text.
func isImplicitEmpty(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null" && node.Value == ""
}

// keylessEntries lists every keyless entry of the flow mappings under node;
// path is the dotted keys (sequence items as [i]) that lead to node.
func keylessEntries(node *yaml.Node, path string) []keylessEntry {
	var out []keylessEntry
	switch node.Kind {
	case yaml.MappingNode:
		if node.Style&yaml.FlowStyle != 0 {
			out = append(out, flowMappingKeylessEntries(node, path)...)
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, val := node.Content[i], node.Content[i+1]
			out = append(out, keylessEntries(val, path+"."+key.Value)...)
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			out = append(out, keylessEntries(item, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return out
}

// flowMappingKeylessEntries lists the keyless entries of one flow mapping,
// each tied to the scalar the comma cut: the nearest earlier entry that has
// a value.
func flowMappingKeylessEntries(mapping *yaml.Node, path string) []keylessEntry {
	var out []keylessEntry
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, val := mapping.Content[i], mapping.Content[i+1]
		if !isImplicitEmpty(val) {
			continue
		}
		cut := i - 2
		for cut >= 0 && isImplicitEmpty(mapping.Content[cut+1]) {
			cut -= 2
		}
		entry := keylessEntry{Line: key.Line, Path: path, Stray: key.Value}
		if cut >= 0 {
			entry.Key = mapping.Content[cut].Value
			entry.Cut = mapping.Content[cut+1].Value
		}
		out = append(out, entry)
	}
	return out
}

// parseSpecSnippet parses a small YAML fragment the way loadSpecDocument
// parses a spec file.
func parseSpecSnippet(t *testing.T, snippet string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(snippet), &doc); err != nil {
		t.Fatalf("parse snippet: %v", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		t.Fatalf("snippet did not parse into a document")
	}
	return doc.Content[0]
}

// TestAdminOpenAPIDocumentHasNoKeylessEntries fails on every flow-mapping
// entry the parser read without a value — normally text a comma cut out of
// an unquoted scalar of the admin spec.
func TestAdminOpenAPIDocumentHasNoKeylessEntries(t *testing.T) {
	for _, entry := range keylessEntries(loadSpecDocument(t, adminOpenAPISpec), "") {
		t.Errorf("%s: %s", adminOpenAPISpec, entry)
	}
}

// TestKeylessEntries pins the detector in both directions: a quoted value, a
// block-style value and explicit nulls stay silent, while every unquoted
// scalar a comma cuts — description or not — is reported with the text it
// lost.
func TestKeylessEntries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		snippet string
		want    []keylessEntry
	}{
		{
			name:    "quoted value keeps its commas",
			snippet: `responses: {"400": {description: "a, b, c"}}`,
		},
		{
			name:    "block-style value keeps its commas",
			snippet: "responses:\n  \"400\":\n    description: a, b, c",
		},
		{
			name:    "explicit nulls are values",
			snippet: `a: {b: null, c: ~, d: "", e: []}`,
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
			name:    "any plain scalar is covered, inside sequences too",
			snippet: "parameters: [{name: x, summary: a, b, schema: {type: string}}]",
			want: []keylessEntry{
				{Line: 1, Path: ".parameters[0]", Key: "summary", Cut: "a", Stray: "b"},
			},
		},
		{
			name:    "a key without any value is read as keyless text",
			snippet: `a: {description:, schema: {type: string}}`,
			want: []keylessEntry{
				{Line: 1, Path: ".a", Stray: "description:"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keylessEntries(parseSpecSnippet(t, tc.snippet), "")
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
