package handlers

//
// Several descriptions in docs/api/admin.openapi.yaml sit in flow mappings
// (`{ description: a, b, c }`). Written without quotes, YAML cuts such a
// description at its first comma: the parser keeps a truncated string and
// turns the rest of the sentence into extra entries, most of them empty.
//
// The guard below never reads the source text. yaml.v3 parses the document
// and the guard inspects the node tree, so quoting styles, comments, block
// scalars and folded plain scalars are judged by the parser alone.
//
// This is a heuristic that looks for the damage a cut leaves behind; it is
// not schema validation.
//
// Rule for a field-keyed object (an OpenAPI object such as a response, an
// operation or a schema):
//
//   - description and summary must be string scalars. Plain date and
//     date-time text such as 2026-12-05 counts as text: YAML 1.2, which
//     OpenAPI uses, resolves it to a string, and only the implicit
//     !!timestamp tag of yaml.v3 (a YAML 1.1 rule) sets it apart;
//   - no field may be empty. OpenAPI 3.0 gives its fixed fields JSON types
//     that exclude null, and an empty entry is what a cut leaves behind
//     (`{ description: a, b, c }` parses as the description "a" plus the
//     empty entries b and c). Only fields are judged by this rule; an entry
//     that is routed as a container or skipped as data is not a field.
//
// Keyword sets follow OpenAPI 3.0 (the document declares 3.0.3) and the
// JSON Schema draft keywords it adopts:
//
//   - name-keyed containers (paths, properties, responses, examples, ...)
//     hold entries named by arbitrary names; the names are never judged;
//   - arbitrary-value keywords (example, default, enum items, the value of
//     an example object) hold data rather than document fields and are
//     never entered;
//   - every x- extension is data as well: a field of any field-keyed
//     object, and a member of one of the four containers that hold
//     specification extensions next to their entries (the Components,
//     Paths, Responses and Callback Objects). The callbacks field of an
//     operation is not one of them: it is a name map that holds Callback
//     Objects, so a callback named x-notify is an ordinary name, like a
//     property, schema or header named x-id, and the object under it is
//     judged;
//   - the parameters and requestBody of a Link Object are arbitrary-value
//     keywords as well. Anywhere else they are walked as ordinary fields.
//
// patternProperties and const are not defined by OpenAPI 3.0; they are
// listed only so that a document which used them would be skipped the same
// way.
//
// Limits: a remainder that carries its own value (`{ description: a, b: c }`)
// looks like a field and is not reported. A remainder that consists of one
// keyword alone (`{ description: a, links }`) is read as structure, here a
// links container, and is not reported either. A remainder whose first
// word starts with x- (`{ description: Returns items, x-ray mode }`) is
// read as an extension and is not reported, in a field-keyed object and
// in the four containers above alike. An x- key of a Callback Object is
// read as an extension as well, and the Path Item Object under it is not
// entered. That matches the specification, whose callback key is a
// runtime expression; a callback written under such a key is therefore
// not checked. Duplicate keys are both kept by the yaml.v3 node parse,
// and the duplication itself is not reported. Only the first document of
// a multi-document stream is parsed. A key spelled as an alias stands for
// the scalar at the end of its chain; a key that is not a scalar, or an
// alias that leads to none, is read under an empty name. A value spelled
// as an alias is judged as if written in place.
//
// Three limits stop the walk: an alias that is already being followed on
// the same path, which leads back to a node that contains it; an alias
// chain of more than 8 links; and the follow budget: the walk expands at
// most 1000 alias references. Each is reported once per walk and kind, a
// key chain apart from a value chain, not once per alias met: the first
// finding says the document is over that limit. A refused alias is not
// followed, so what it stands for, and everything below it, is not
// judged at that place.

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// stringFieldFinding is one entry that breaks the rule: where it is (the
// last path segment is the entry's key) and what is wrong with its value.
type stringFieldFinding struct {
	path   string
	detail string
}

func (f stringFieldFinding) String() string { return f.path + ": " + f.detail }

// specObjectContext says how the keys of a mapping are read.
type specObjectContext int

const (
	specFieldObject           specObjectContext = iota // keys are fields and are judged
	specNameObject                                     // keys are names; each value is an object
	specNameOrExtensionObject                          // keys are names or x- extensions; each value is an object
	specGroupObject                                    // keys are groups; each value is name-keyed, except the links group
	specLinkNameObject                                 // keys are link names; each value is a Link Object
	specLinkObject                                     // keys are Link Object fields; parameters and requestBody are data
)

// specArbitraryValueKeyword reports keywords whose value is data, not
// document structure: Schema Object example/default/enum, Example Object
// value, an x- field and, inside a Link Object only, its parameters and
// requestBody. It is read for the fields of a field-keyed object; an x-
// member of the Components Object or of a container that allows extensions
// is left out by specExtensionMember instead. const is not defined by
// OpenAPI 3.0 and is listed defensively.
func specArbitraryValueKeyword(name string, ctx specObjectContext) bool {
	switch name {
	case "example", "default", "const", "enum", "value":
		return true
	case "parameters", "requestBody":
		return ctx == specLinkObject
	}
	return strings.HasPrefix(name, "x-")
}

// specNameKeyedContainer reports keywords whose entries are keyed by a name
// instead of a field: JSON Schema properties, OpenAPI paths, media types,
// response codes, headers, encodings, examples, callbacks, server variables
// and security schemes.
func specNameKeyedContainer(name string) bool {
	switch name {
	case "paths", "properties", "patternProperties", "examples", "callbacks",
		"content", "responses", "variables", "security", "headers", "encoding":
		return true
	}
	return false
}

// specNameObjectContext returns the context of a name-keyed container.
// OpenAPI 3.0.3 lets four of the containers the walker routes carry
// specification extensions next to their entries: the Components Object
// (specExtensionMember), the Paths and Responses Objects (here) and the
// Callback Object, which is field-keyed and so is covered by
// specArbitraryValueKeyword. The other containers cannot, so an x- key
// there is an ordinary name; the callbacks field of an operation is one of
// them, since its keys are the names of callbacks and each name holds a
// Callback Object.
func specNameObjectContext(name string) specObjectContext {
	switch name {
	case "paths", "responses":
		return specNameOrExtensionObject
	}
	return specNameObject
}

// specExtensionMember reports an x- member of a container that allows
// specification extensions: the Components Object and the containers that
// got specNameOrExtensionObject. Such a member is data and is never
// entered.
func specExtensionMember(name string, ctx specObjectContext) bool {
	return strings.HasPrefix(name, "x-") &&
		(ctx == specGroupObject || ctx == specNameOrExtensionObject)
}

// specWalk is the state of one walk over a document.
type specWalk struct {
	findings []stringFieldFinding
	aliases  map[*yaml.Node]bool // alias nodes followed from the root down to the current node
	follows  int                 // alias follows so far
	cycle    bool                // the cycle finding has been recorded
	refused  bool                // the budget finding has been recorded
	keyChain bool                // the key chain finding has been recorded
	valChain bool                // the value chain finding has been recorded
}

// specAliasFollowBudget bounds the alias follows of one walk. The shipped
// document follows none; anchors that alias themselves and one another
// multiply the follows per path, so a short snippet can cost more follows
// than a large document.
const specAliasFollowBudget = 1000

// specLimitFinding records that a limit was hit at path, once per walk and
// limit: the first finding says the document is over it.
func (w *specWalk) specLimitFinding(path, detail string, recorded *bool) {
	if *recorded {
		return
	}
	*recorded = true
	w.findings = append(w.findings, stringFieldFinding{path: path, detail: detail})
}

// openAPISpecStringFindings walks a parsed document and reports every entry
// that breaks the rule, in document order.
func openAPISpecStringFindings(doc *yaml.Node) []stringFieldFinding {
	w := &specWalk{aliases: map[*yaml.Node]bool{}}
	walkSpecStringFields(doc, "", specFieldObject, w)
	return w.findings
}

// walkSpecStringFields visits node with its inherited context. Sequence
// items share the context of the sequence; a mapping is routed by keyword.
func walkSpecStringFields(node *yaml.Node, path string, ctx specObjectContext, w *specWalk) {
	switch node.Kind {
	case yaml.AliasNode:
		if node.Alias != nil {
			w.followAlias(node, path, ctx)
		}
	case yaml.DocumentNode:
		if len(node.Content) > 0 {
			walkSpecStringFields(node.Content[0], path, ctx, w)
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			walkSpecStringFields(item, fmt.Sprintf("%s[%d]", path, i), ctx, w)
		}
	case yaml.MappingNode:
		walkSpecMapping(node, path, ctx, w)
	}
}

// followAlias walks what the alias node at path stands for and refuses
// the alias before anything is recursed into: it is already being
// followed on this path, its chain is over specAliasChainLimit, or the
// walk is out of follows. Each refusal is reported once per walk. The
// chain check is repeated here because a sequence item, a name-keyed
// entry or a non-leaf field reaches the walker past specFieldViolation.
func (w *specWalk) followAlias(node *yaml.Node, path string, ctx specObjectContext) {
	if w.aliases[node] {
		w.specLimitFinding(path, "alias cycle", &w.cycle)
		return
	}
	if _, ok := specChainEnd(node); !ok {
		w.specLimitFinding(path, "alias chain too long", &w.valChain)
		return
	}
	if w.follows >= specAliasFollowBudget {
		w.specLimitFinding(path, "alias follow budget exceeded", &w.refused)
		return
	}
	w.follows++
	w.aliases[node] = true
	walkSpecStringFields(node.Alias, path, ctx, w)
	delete(w.aliases, node)
}

// specAliasChainLimit bounds the alias links followed before a key, a
// field value or any other alias of the document is judged.
const specAliasChainLimit = 8

// specChainEnd returns the node an alias chain ends at and true, or the
// alias where it stopped and false once the chain is over
// specAliasChainLimit. The parser never produces an alias whose target is
// an alias, so only a hand-built tree reaches the limit.
func specChainEnd(node *yaml.Node) (*yaml.Node, bool) {
	for hops := 0; node.Kind == yaml.AliasNode && node.Alias != nil; hops++ {
		if hops >= specAliasChainLimit {
			return node, false
		}
		node = node.Alias
	}
	return node, true
}

// specKeyValue returns the text a mapping key stands for. An alias key
// stands for the scalar at the end of its chain; a chain over
// specAliasChainLimit is reported once per walk at the mapping that holds
// the key. Whatever is left, if it is not a scalar, is read under an empty
// name like any other complex key.
func (w *specWalk) specKeyValue(key *yaml.Node, path string) string {
	key, ok := specChainEnd(key)
	if !ok {
		w.specLimitFinding(path, "alias chain too long", &w.keyChain)
		return ""
	}
	if key.Kind != yaml.ScalarNode {
		return ""
	}
	return key.Value
}

// walkSpecMapping routes each entry of a mapping by context and keyword.
// An x- member of a container that allows specification extensions is left
// out first: it is data, whatever it holds.
func walkSpecMapping(node *yaml.Node, path string, ctx specObjectContext, w *specWalk) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		name := w.specKeyValue(key, path)
		if specExtensionMember(name, ctx) {
			continue
		}
		walkSpecEntry(value, path+"."+name, ctx, name, w)
	}
}

// walkSpecEntry walks the value of one entry of a mapping. The context of
// the enclosing mapping is read first: it says how the key is interpreted.
func walkSpecEntry(value *yaml.Node, path string, ctx specObjectContext, name string, w *specWalk) {
	switch {
	case ctx == specGroupObject:
		walkSpecStringFields(value, path, specGroupEntryContext(name), w)
	case ctx == specLinkNameObject:
		walkSpecStringFields(value, path, specLinkObject, w)
	case ctx == specNameObject, ctx == specNameOrExtensionObject:
		walkSpecStringFields(value, path, specFieldObject, w)
	case specArbitraryValueKeyword(name, ctx):
		// Arbitrary data: never entered.
	case name == "links":
		walkSpecStringFields(value, path, specLinkNameObject, w)
	case specNameKeyedContainer(name):
		walkSpecStringFields(value, path, specNameObjectContext(name), w)
	case name == "components":
		walkSpecStringFields(value, path, specGroupObject, w)
	default:
		walkSpecField(name, value, path, w)
	}
}

// specGroupEntryContext returns the context of the entries of a components
// group: the links group holds Link Objects, every other group holds
// ordinary field-keyed objects.
func specGroupEntryContext(name string) specObjectContext {
	if name == "links" {
		return specLinkNameObject
	}
	return specNameObject
}

// walkSpecField judges one field. A description or summary is a leaf of the
// document, so its value is not walked even when it is broken.
func walkSpecField(name string, value *yaml.Node, path string, w *specWalk) {
	if detail := w.specFieldViolation(name, value, path); detail != "" {
		w.findings = append(w.findings, stringFieldFinding{path: path, detail: detail})
	}
	if name != "description" && name != "summary" {
		walkSpecStringFields(value, path, specFieldObject, w)
	}
}

// specFieldViolation describes how a field breaks the rule, or returns "".
// A value alias is resolved through at most specAliasChainLimit links; a
// longer chain is reported once per walk and not judged. A defect inside
// an anchor that aliases itself is reported once per expansion path, since
// every follow judges the anchor again.
func (w *specWalk) specFieldViolation(name string, value *yaml.Node, path string) string {
	value, ok := specChainEnd(value)
	if !ok {
		w.specLimitFinding(path, "alias chain too long", &w.valChain)
		return ""
	}
	if value.Tag == "!!null" {
		return "empty value"
	}
	if (name == "description" || name == "summary") && !specStringScalar(value) {
		return "not a string: " + specNodeKind(value)
	}
	return ""
}

// specStringScalar reports whether node is a string scalar. A scalar tagged
// !!timestamp counts: yaml.v3 applies that YAML 1.1 implicit type to plain
// date text such as 2026-12-05, which YAML 1.2, the version OpenAPI uses,
// resolves to a string. The other implicit types are not strings.
func specStringScalar(value *yaml.Node) bool {
	if value.Kind != yaml.ScalarNode {
		return false
	}
	return value.Tag == "!!str" || value.Tag == "!!timestamp"
}

// specNodeKind names the kind and tag of a node for a finding.
func specNodeKind(node *yaml.Node) string {
	switch node.Kind {
	case yaml.MappingNode:
		return "!!map mapping"
	case yaml.SequenceNode:
		return "!!seq sequence"
	default:
		return node.ShortTag() + " scalar"
	}
}

// TestAdminOpenAPIDocumentStringFields runs the guard over the shipped
// document and prints every finding with its path.
func TestAdminOpenAPIDocumentStringFields(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	for _, finding := range openAPISpecStringFindings(doc) {
		t.Error(finding.String())
	}

	// Control: the same tree with one empty entry appended must be reported.
	empty := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}
	doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "control"}, empty)
	findings := openAPISpecStringFindings(doc)
	if len(findings) != 1 || findings[0].String() != ".control: empty value" {
		t.Errorf("appended empty entry: findings = %v, want exactly one", findings)
	}
}

// specSnippetFindings parses a snippet the parser accepts and returns its
// findings, one per line.
func specSnippetFindings(t *testing.T, source string) string {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
		t.Fatalf("snippet must parse: %v", err)
	}
	return specNodeFindings(&doc)
}

// specNodeFindings returns the findings of a parsed or hand-built tree,
// one per line.
func specNodeFindings(doc *yaml.Node) string {
	var lines []string
	for _, finding := range openAPISpecStringFindings(doc) {
		lines = append(lines, finding.String())
	}
	return strings.Join(lines, "\n")
}

func specText(text string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: text}
}

func specNull() *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"} }

// specAliasChain returns an alias chain of links aliases that ends at
// target.
func specAliasChain(target *yaml.Node, links int) *yaml.Node {
	for ; links > 0; links-- {
		target = &yaml.Node{Kind: yaml.AliasNode, Alias: target}
	}
	return target
}

// specKeyChainDocument holds, under one response, a key chain at
// specAliasChainLimit and two keys over it.
func specKeyChainDocument() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		specText("responses"), {Kind: yaml.MappingNode, Content: []*yaml.Node{
			specText("400"), {Kind: yaml.MappingNode, Content: []*yaml.Node{
				specAliasChain(specText("description"), specAliasChainLimit), specNull(),
				specAliasChain(specText("summary"), specAliasChainLimit+1), specText("x"),
				specAliasChain(specText("summary"), specAliasChainLimit+1), specText("x"),
			}},
		}},
	}}
}

// specValueChainDocument holds a value chain at specAliasChainLimit and
// two values over it.
func specValueChainDocument() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		specText("description"), specAliasChain(specNull(), specAliasChainLimit),
		specText("summary"), specAliasChain(specNull(), specAliasChainLimit+1),
		specText("summary"), specAliasChain(specNull(), specAliasChainLimit+1),
	}}
}

// specMixedChainDocument holds, under one response, a key chain and a
// value chain that are both one link over specAliasChainLimit.
func specMixedChainDocument() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		specText("responses"), {Kind: yaml.MappingNode, Content: []*yaml.Node{
			specText("400"), {Kind: yaml.MappingNode, Content: []*yaml.Node{
				specAliasChain(specText("summary"), specAliasChainLimit+1), specText("x"),
				specText("summary"), specAliasChain(specNull(), specAliasChainLimit+1),
			}},
		}},
	}}
}

// specBrokenContact is an object whose only defect is an empty
// description.
func specBrokenContact() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		specText("description"), specNull(),
	}}
}

// specFieldChainDocument holds the non-leaf field contact, whose alias
// chain is links long.
func specFieldChainDocument(links int) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		specText("contact"), specAliasChain(specBrokenContact(), links),
	}}
}

// specSequenceChainDocument holds, under parameters, one item whose alias
// chain is one link over specAliasChainLimit.
func specSequenceChainDocument() *yaml.Node {
	item := specAliasChain(specBrokenContact(), specAliasChainLimit+1)
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		specText("parameters"), {Kind: yaml.SequenceNode, Content: []*yaml.Node{item}},
	}}
}

// TestOpenAPIStringFields pins the rule on parsed snippets and on
// hand-built node trees, used for chains the parser cannot produce: an
// alias whose target is an alias. Every expectation is written out by
// hand: one line per finding, "<path>: <detail>", or "" when nothing
// is reported.
func TestOpenAPIStringFields(t *testing.T) {
	rows := []struct {
		name   string
		source string
		want   string
	}{
		// Broken documents: each cut, shape or empty value is reported.
		{name: "cut_description_wrapped_over_three_lines", source: `responses:
  "400": { description: The body has a
    "quoted label, # explanation?
    remainder }`,
			want: ".responses.400.remainder: empty value"},
		{name: "cut_whose_first_segment_is_not_text", source: `responses: { "400": { description: 400, bad request } }`,
			want: ".responses.400.description: not a string: !!int scalar\n.responses.400.bad request: empty value"},
		{name: "one_line_cut_leaves_two_empty_entries", source: `responses:
  "400": { description: Invalid scope, TTL, or subject type }`,
			want: ".responses.400.TTL: empty value\n.responses.400.or subject type: empty value"},
		{name: "description_is_a_mapping", source: `responses: { "400": { description: { text: nope } } }`,
			want: ".responses.400.description: not a string: !!map mapping"},
		{name: "description_is_a_sequence", source: `responses: { "400": { description: [ a, b ] } }`,
			want: ".responses.400.description: not a string: !!seq sequence"},
		{name: "description_is_empty", source: `responses: { "400": { description: } }`,
			want: ".responses.400.description: empty value"},
		{name: "link_description_is_empty", source: `responses: { "200": { links: { next: { description: } } } }`,
			want: ".responses.200.links.next.description: empty value"},
		{name: "link_description_is_not_a_string", source: `responses: { "200": { links: { next: { description: 400 } } } }`,
			want: ".responses.200.links.next.description: not a string: !!int scalar"},
		{name: "link_server_description_is_empty", source: `responses: { "200": { links: { next: { server: { description: null } } } } }`,
			want: ".responses.200.links.next.server.description: empty value"},
		{name: "component_link_description_is_empty", source: `components: { links: { next: { description: null } } }`,
			want: ".components.links.next.description: empty value"},
		{name: "request_body_description_is_empty_outside_a_link", source: `requestBody: { description: }`,
			want: ".requestBody.description: empty value"},
		{name: "parameter_description_is_empty_outside_a_link", source: `parameters: [{ name: mode, in: query, description: }]`,
			want: ".parameters[0].description: empty value"},
		{name: "description_aliased_to_a_null_anchor", source: `x-missing: &none null
info: { description: *none }`,
			want: ".info.description: empty value"},
		{name: "description_is_a_number", source: `info: { description: 1 }`,
			want: ".info.description: not a string: !!int scalar"},
		{name: "description_is_a_boolean", source: `info: { description: true }`,
			want: ".info.description: not a string: !!bool scalar"},
		{name: "cut_whose_first_segment_is_a_date", source: `info: { description: 2026-12-05, TTL }`,
			want: ".info.TTL: empty value"},
		{name: "property_named_x_id_with_an_empty_description", source: `schema: { properties: { x-id: { type: string, description: } } }`,
			want: ".schema.properties.x-id.description: empty value"},
		{name: "component_schema_named_x_id_with_a_non_string_description", source: `components: { schemas: { x-id: { type: string, description: 1 } } }`,
			want: ".components.schemas.x-id.description: not a string: !!int scalar"},
		{name: "response_header_named_x_trace_id_with_an_empty_description", source: `responses: { "400": { headers: { x-trace-id: { schema: { type: string }, description: } } } }`,
			want: ".responses.400.headers.x-trace-id.description: empty value"},
		{name: "callback_named_default_is_judged_like_any_other_name", source: `callbacks: { default: { post: { description: null } } }`,
			want: ".callbacks.default.post.description: empty value"},
		{name: "callback_named_x_notify_is_judged_like_any_other_name", source: `callbacks: { x-notify: { post: { description: null } } }`,
			want: ".callbacks.x-notify.post.description: empty value"},
		{name: "callback_named_x_notify_is_judged_above_a_runtime_expression_key", source: `callbacks: { x-notify: { "{$request.body#/url}": { post: { description: null } } } }`,
			want: ".callbacks.x-notify.{$request.body#/url}.post.description: empty value"},
		// Pin only: reached through its components group, so this row does
		// not depend on how the callbacks field of an operation is read.
		{name: "component_callback_named_x_id_is_judged_like_any_other_name", source: `components: { callbacks: { x-id: { "{$request.body#/url}": { post: { description: null } } } } }`,
			want: ".components.callbacks.x-id.{$request.body#/url}.post.description: empty value"},
		{name: "response_keyed_by_status_code_with_an_empty_body_is_not_judged", source: `responses: { "500": null }`,
			want: ""},

		// Well-formed documents: nothing is reported.
		{name: "vendor_extension_with_explicit_key_and_commented_null", source: `responses:
  "200":
    content:
      application/json:
        x-example: { status: "ready
          line # literally", ? # null until configured
          metadata
        }`,
			want: ""},
		{name: "vendor_extension_key_aliased_to_an_anchor_holding_the_name", source: `x-example-key: &extension-key x-example
responses:
  "200":
    content:
      application/json:
        *extension-key: { status: "ready
          line # literally", ? # null until configured
          metadata
        }`,
			want: ""},
		{name: "double_quoted_description_keeps_comma_comment_and_question_mark", source: `responses: { "400": { description: "Invalid scope, TTL, or subject type? # kept" } }`,
			want: ""},
		{name: "single_quoted_description_keeps_comma_comment_and_question_mark", source: `responses: { "400": { description: 'Invalid scope, TTL, or subject type? # kept' } }`,
			want: ""},
		{name: "block_scalar_description_keeps_comma_comment_and_question_mark", source: `responses:
  "400":
    description: |
      Invalid scope, TTL, or subject type? # kept`,
			want: ""},
		{name: "plain_description_folded_over_two_lines", source: `responses:
  "400":
    description: Invalid scope, TTL, or subject type
      folded over a second line`,
			want: ""},
		{name: "property_named_description", source: `schema: { properties: { description: { type: string } } }`,
			want: ""},
		{name: "description_inside_an_example_object", source: `responses: { "200": { example: { description: { a: b }, leftover } } }`,
			want: ""},
		{name: "description_inside_a_vendor_extension", source: `responses: { "200": { x-vendor: { description: { a: b }, leftover } } }`,
			want: ""},
		{name: "example_named_summary_holds_a_description_in_its_value", source: `content: { application/json: { examples: { summary: { value: { description: { a: b } } } } } }`,
			want: ""},
		{name: "response_keyed_by_status_code_with_a_string_description", source: `responses: { "400": { description: "Invalid scope, TTL, or subject type" } }`,
			want: ""},
		{name: "sequence_of_parameter_objects", source: `parameters: [{ name: mode, in: query, description: "shadow, or enforce (applied)" }, { name: labels, description: plain }]`,
			want: ""},
		{name: "security_scheme_named_description", source: `security: [{ description: [] }]`,
			want: ""},
		{name: "response_header_named_description", source: `responses: { "400": { headers: { description: { schema: { type: string } } } } }`,
			want: ""},
		{name: "link_parameters_hold_arbitrary_values", source: `responses:
  "200":
    links:
      next: { parameters: { status: null, description: 400, summary: [ a, b ] } }`,
			want: ""},
		{name: "link_request_body_holds_arbitrary_values", source: `responses: { "200": { links: { next: { requestBody: { filter: active, page: null } } } } }`,
			want: ""},
		{name: "component_link_holds_arbitrary_values", source: `components: { links: { next: { parameters: { status: null }, requestBody: { page: null } } } }`,
			want: ""},
		{name: "link_vendor_extension_holds_a_description", source: `responses: { "200": { links: { next: { x-note: { description: null } } } } }`,
			want: ""},
		{name: "multipart_encoding_header", source: `requestBody:
  content:
    multipart/form-data:
      encoding:
        file:
          headers:
            X-Custom: { description: Uploaded file, schema: { type: string } }`,
			want: ""},
		{name: "description_aliased_to_a_string_anchor", source: `x-wording: &text "Invalid scope, TTL, or subject type"
info: { description: *text }`,
			want: ""},
		// An alias that is already being followed on the path is reported
		// once per walk and not followed again.
		{name: "self_containing_value_alias_is_reported_once", source: `x-loop: &loop [*loop]
info: { contact: *loop }`,
			want: ".info.contact[0][0]: alias cycle"},
		// A shared alias is judged at every place that reaches it.
		{name: "shared_alias_is_judged_at_both_places_that_reach_it", source: `x-shared: &shared { description: null }
responses: { "400": *shared, "401": *shared }`,
			want: ".responses.400.description: empty value\n.responses.401.description: empty value"},
		// One alias node, reached through two aliases of the anchor that
		// holds it, is judged at both.
		{name: "alias_node_inside_an_anchor_aliased_twice_is_judged_at_both_expansions", source: `x-bad: &bad { description: null }
x-shared: &shared { parameters: [ *bad ] }
responses: { "400": *shared, "401": *shared }`,
			want: ".responses.400.parameters[0].description: empty value\n.responses.401.parameters[0].description: empty value"},
		{name: "alias_inside_a_sequence_reached_through_an_alias_is_judged", source: `x-none: &none null
x-seq: &seq [{ description: *none }]
parameters: *seq`,
			want: ".parameters[0].description: empty value"},
		// A defect inside an anchor that aliases itself is reported once per
		// expansion path; the alias that would be followed a second time is
		// reported once per walk.
		{name: "self_aliasing_mapping_is_judged_once_per_expansion_path", source: `x-m: &m { description: null, again: *m }
foo: *m`,
			want: ".foo.description: empty value\n.foo.again.description: empty value\n.foo.again.again: alias cycle"},
		// Anchors that alias themselves and the anchors before them multiply
		// the follows per path: the first alias that is already being
		// followed and the first that would exceed the budget are each
		// reported once and not followed.
		{name: "mutually_referencing_anchors_are_refused_at_the_follow_budget", source: `a0: &a0 [*a0]
a1: &a1 [*a0, *a1]
a2: &a2 [*a0, *a1, *a2]
a3: &a3 [*a0, *a1, *a2, *a3]
a4: &a4 [*a0, *a1, *a2, *a3, *a4]
a5: &a5 [*a0, *a1, *a2, *a3, *a4, *a5]
a6: &a6 [*a0, *a1, *a2, *a3, *a4, *a5, *a6]
a7: &a7 [*a0, *a1, *a2, *a3, *a4, *a5, *a6, *a7]
a8: &a8 [*a0, *a1, *a2, *a3, *a4, *a5, *a6, *a7, *a8]
a9: &a9 [*a0, *a1, *a2, *a3, *a4, *a5, *a6, *a7, *a8, *a9]
info: { contact: *a9 }`,
			want: ".a0[0][0]: alias cycle\n.a6[5][3][2]: alias follow budget exceeded"},
		{name: "paths_object_vendor_extension", source: `paths: { x-diagnostics: { description: null } }`,
			want: ""},
		{name: "responses_object_vendor_extension", source: `paths: { /status: { get: { responses: { "200": { description: ok }, x-diagnostics: { summary: 1 } } } } }`,
			want: ""},
		{name: "callbacks_object_vendor_extension", source: `callbacks: { cb: { x-diagnostics: { description: null }, post: { description: ok } } }`,
			want: ""},
		{name: "components_vendor_extension", source: `components: { x-diagnostics: { settings: { description: null } } }`,
			want: ""},
		{name: "plain_date_description", source: `info: { title: Demo, version: "1", description: 2026-12-05 }`,
			want: ""},
		{name: "plain_date_time_summary", source: `get: { summary: 2026-12-05T10:00:00Z }`,
			want: ""},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := specSnippetFindings(t, row.source); got != row.want {
				t.Errorf("findings =\n%s\nwant\n%s", got, row.want)
			}
		})
	}

	// A chain at specAliasChainLimit is judged; a longer one is reported
	// once per walk for a key and once for a value, and is neither judged
	// nor followed.
	chains := []struct {
		name string
		node *yaml.Node
		want string
	}{
		{name: "key_alias_chain_over_the_limit_is_reported_once", node: specKeyChainDocument(),
			want: ".responses.400.description: empty value\n.responses.400: alias chain too long"},
		{name: "value_alias_chain_over_the_limit_is_reported_once", node: specValueChainDocument(),
			want: ".description: empty value\n.summary: alias chain too long"},
		{name: "key_and_value_alias_chains_over_the_limit_are_reported_apart", node: specMixedChainDocument(),
			want: ".responses.400: alias chain too long\n.responses.400.summary: alias chain too long"},
		{name: "non_leaf_alias_chain_at_the_limit_is_followed", node: specFieldChainDocument(specAliasChainLimit),
			want: ".contact.description: empty value"},
		{name: "non_leaf_alias_chain_over_the_limit_is_not_followed", node: specFieldChainDocument(specAliasChainLimit + 1),
			want: ".contact: alias chain too long"},
		{name: "sequence_item_alias_chain_over_the_limit_is_not_followed", node: specSequenceChainDocument(),
			want: ".parameters[0]: alias chain too long"},
	}
	for _, row := range chains {
		t.Run(row.name, func(t *testing.T) {
			if got := specNodeFindings(row.node); got != row.want {
				t.Errorf("findings =\n%s\nwant\n%s", got, row.want)
			}
		})
	}
}

// TestOpenAPIStringFieldsParserRefusals pins that a second pair opened
// inside a plain value is not YAML at all: the parser refuses the document,
// and with it the test that loads the spec.
func TestOpenAPIStringFieldsParserRefusals(t *testing.T) {
	rows := []struct{ name, source string }{
		{"description_cut_into_a_second_pair", "responses:\n  \"400\":\n    description: status: ok, metadata"},
		{"summary_cut_into_a_second_pair", "get:\n  summary: a, b: c"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var doc yaml.Node
			err := yaml.Unmarshal([]byte(row.source), &doc)
			if err == nil || !strings.Contains(err.Error(), "mapping values are not allowed in this context") {
				t.Errorf("error = %v, want the parser to refuse a second pair inside a plain value", err)
			}
		})
	}
}
