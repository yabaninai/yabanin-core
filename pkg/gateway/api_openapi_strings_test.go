package cli

// An unquoted description inside a flow mapping is cut at its first comma:
// `{ description: a, b }` parses as the description "a" plus an empty
// entry b. The guard parses docs/api/openapi.yaml and judges the node tree,
// never the source text, so quoting styles and block scalars are left to
// the parser. It looks for the damage a cut leaves behind; it is not
// schema validation, and a remainder that parses as a field, as structure
// or as data stays invisible (the limit rows of TestGatewayOpenAPIStringFields).
//
// Rules. A text field (description, summary, title, operationId) must be a
// string scalar, and no field may be null. A scalar << tagged !!merge is a
// merge key as it is written, before an alias is followed: an alias to one
// is the member name "<<", as a quoted "<<" is. A scalar key written twice
// in one mapping is reported at that mapping, in every mapping of the first
// YAML document, data included. Merged members are judged where they are
// written, not as the effective merged object.

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// specStringFinding is one entry that breaks the rule: where it is (the
// last path segment is the entry's key) and what is wrong with its value.
type specStringFinding struct {
	path   string
	detail string
}

func (f specStringFinding) String() string {
	if f.path == "" {
		return "$: " + f.detail
	}
	return f.path + ": " + f.detail
}

// specObjectContext says how the keys of a mapping are read.
type specObjectContext int

const (
	specFieldObject           specObjectContext = iota // keys are fields and are judged
	specNameObject                                     // keys are names; each value is an object
	specNameOrExtensionObject                          // keys are names or x- extensions; each value is an object
	specGroupObject                                    // keys are components groups
	specLinkNameObject                                 // keys are link names; each value is a Link Object
	specLinkObject                                     // keys are Link Object fields; parameters and requestBody are data
)

// specAliasChainLimit bounds the alias links followed before a key, a field
// value or any other alias of the document is judged.
const specAliasChainLimit = 8

// specAliasFollowBudget bounds the alias follows of one walk: anchors that
// alias themselves and one another multiply the follows per path.
const specAliasFollowBudget = 1000

// The limit findings of a walk. Each is recorded once per walk, a key chain
// apart from a value chain; a refused alias is not followed, so what it
// stands for is not judged at that place.
const (
	specCycleFinding      = "alias cycle"
	specBudgetFinding     = "alias follow budget exceeded"
	specKeyChainFinding   = "alias chain too long for a key"
	specValueChainFinding = "alias chain too long for a value"
)

// specWalk is the state of one walk over a document.
type specWalk struct {
	findings []specStringFinding
	judged   int                 // text fields judged
	reported map[string]bool     // limits already reported
	aliases  map[*yaml.Node]bool // alias nodes followed from the root down to the current node
	follows  int                 // alias follows so far
}

// specStringAudit walks a parsed document and returns the state of the walk:
// its findings, those of the strict pass first and the rest in document
// order, and the number of text fields judged.
func specStringAudit(doc *yaml.Node) *specWalk {
	w := &specWalk{reported: map[string]bool{}, aliases: map[*yaml.Node]bool{}}
	w.findings = specStrictFindings(doc, "", w.findings)
	walkSpecNode(doc, "", specFieldObject, w)
	return w
}

// limit records that the limit named by detail was hit at path, once per
// walk: the first finding says the document is over that limit.
func (w *specWalk) limit(detail, path string) {
	if w.reported[detail] {
		return
	}
	w.reported[detail] = true
	w.findings = append(w.findings, specStringFinding{path: path, detail: detail})
}

// walkSpecNode visits node with its inherited context. Sequence items share
// the context of the sequence; a mapping is routed by keyword.
func walkSpecNode(node *yaml.Node, path string, ctx specObjectContext, w *specWalk) {
	switch node.Kind {
	case yaml.AliasNode:
		w.followAlias(node, path, ctx)
	case yaml.DocumentNode:
		if len(node.Content) > 0 {
			walkSpecNode(node.Content[0], path, ctx, w)
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			walkSpecNode(item, fmt.Sprintf("%s[%d]", path, i), ctx, w)
		}
	case yaml.MappingNode:
		walkSpecMapping(node, path, ctx, w)
	}
}

// followAlias walks what the alias node at path stands for and refuses the
// alias before anything is recursed into: it is already being followed on
// this path, which leads back to a node that contains it; its chain is over
// specAliasChainLimit; or the walk is out of follows.
func (w *specWalk) followAlias(node *yaml.Node, path string, ctx specObjectContext) {
	if node.Alias == nil {
		return
	}
	if w.aliases[node] {
		w.limit(specCycleFinding, path)
		return
	}
	if _, ok := specChainEnd(node); !ok {
		w.limit(specValueChainFinding, path)
		return
	}
	if w.follows >= specAliasFollowBudget {
		w.limit(specBudgetFinding, path)
		return
	}
	w.follows++
	w.aliases[node] = true
	walkSpecNode(node.Alias, path, ctx, w)
	delete(w.aliases, node)
}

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

// walkSpecMapping routes each entry of a mapping by context and keyword.
// An x- member of a container that allows specification extensions is left
// out first: it is data, whatever it holds.
func walkSpecMapping(node *yaml.Node, path string, ctx specObjectContext, w *specWalk) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode, value := node.Content[i], node.Content[i+1]
		key := w.specReadKey(keyNode, path)
		if specExtensionMember(key.name, ctx) {
			continue
		}
		walkSpecEntry(value, path+"."+key.name, ctx, key, w)
	}
}

// specKey is a mapping key as the walk reads it.
type specKey struct {
	name  string // the text the key stands for
	merge bool   // the key is a merge key
}

// specMergeTag is the tag of a merge key.
const specMergeTag = "!!merge"

// specMergeKey reports whether a mapping key is a merge key as it is
// written: a scalar << tagged !!merge, as in the yaml.v3 rule for merges
// (decode.go, isMerge). A plain << resolves to this tag and an explicitly
// tagged !!merge << keeps it, while a quoted "<<" is !!str and !!merge on
// any other name leaves an ordinary member. yaml.v3 applies the rule to
// the key before it follows an alias, so the walk does too: an alias to <<
// is the member name "<<", not a merge.
func specMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" && key.Tag == specMergeTag
}

// specReadKey returns a mapping key as the walk reads it: a merge key as it
// is written, else the name the key stands for. An alias key stands for
// the scalar at the end of its chain; a key that is not a scalar, or a
// chain that reaches none within specAliasChainLimit links, is read under
// an empty name.
func (w *specWalk) specReadKey(key *yaml.Node, path string) specKey {
	if specMergeKey(key) {
		return specKey{name: key.Value, merge: true}
	}
	key, ok := specChainEnd(key)
	if !ok {
		w.limit(specKeyChainFinding, path)
		return specKey{}
	}
	if key.Kind != yaml.ScalarNode {
		return specKey{}
	}
	return specKey{name: key.Value}
}

// specExtensionMember reports an x- member of a container that allows
// specification extensions. Such a member is data and is never entered.
func specExtensionMember(name string, ctx specObjectContext) bool {
	return strings.HasPrefix(name, "x-") &&
		(ctx == specGroupObject || ctx == specNameOrExtensionObject)
}

// walkSpecEntry walks the value of one entry of a mapping. The context of
// the enclosing mapping is read first; it says how the key is interpreted
// (specEntryContext). Then come the keywords whose value is data and is
// never entered; every other key is a field.
func walkSpecEntry(value *yaml.Node, path string, ctx specObjectContext, key specKey, w *specWalk) {
	if context, ok := specEntryContext(ctx, key); ok {
		walkSpecNode(value, path, context, w)
		return
	}
	if specArbitraryValueKeyword(key.name, ctx) {
		return
	}
	walkSpecField(key.name, value, path, w)
}

// specEntryContext returns the context the value of an entry is walked in
// when the key is not a field, and false when it is one. A merge key takes
// the context of its own object, because the merged members belong to it.
// A name takes the context of the object it names: the links group of the
// components holds Link Objects, every other group and every name-keyed
// container holds ordinary objects.
func specEntryContext(ctx specObjectContext, key specKey) (specObjectContext, bool) {
	switch {
	case key.merge:
		return ctx, true
	case ctx == specGroupObject:
		return specGroupEntryContext(key.name), true
	case ctx == specLinkNameObject:
		return specLinkObject, true
	case ctx == specNameObject, ctx == specNameOrExtensionObject:
		return specFieldObject, true
	}
	return specContainerContext(key.name)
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

// specArbitraryValueKeyword reports keywords whose value is data, not
// document structure. const is not defined by OpenAPI 3.0 and is listed
// only so that a document which used it would be skipped the same way.
func specArbitraryValueKeyword(name string, ctx specObjectContext) bool {
	switch name {
	case "example", "default", "const", "enum", "value":
		return true
	case "parameters", "requestBody":
		return ctx == specLinkObject
	}
	return strings.HasPrefix(name, "x-")
}

// specContainerContext returns the context of the entries of a container
// keyword, or false for any other key. The Paths and Responses Objects allow
// specification extensions next to their names and the links of a response
// hold Link Objects; the other name-keyed containers (properties, media
// types, headers, ...) hold ordinary objects, whatever their names are.
func specContainerContext(name string) (specObjectContext, bool) {
	switch name {
	case "paths", "responses":
		return specNameOrExtensionObject, true
	case "links":
		return specLinkNameObject, true
	case "components":
		return specGroupObject, true
	case "properties", "patternProperties", "examples", "callbacks", "content",
		"variables", "security", "headers", "encoding":
		return specNameObject, true
	}
	return specFieldObject, false
}

// walkSpecField judges one field of an OpenAPI object: no field may be
// empty, and a text field must be a string scalar. A text field is a leaf
// of the document, so its value is not walked.
func walkSpecField(name string, value *yaml.Node, path string, w *specWalk) {
	if detail := w.specFieldViolation(name, value, path); detail != "" {
		w.findings = append(w.findings, specStringFinding{path: path, detail: detail})
	}
	if specTextField(name) {
		w.judged++
		return
	}
	walkSpecNode(value, path, specFieldObject, w)
}

// specFieldViolation describes how a field breaks the rule, or returns "".
// A value alias is resolved through at most specAliasChainLimit links; a
// longer chain is reported once per walk and not judged.
func (w *specWalk) specFieldViolation(name string, value *yaml.Node, path string) string {
	value, ok := specChainEnd(value)
	if !ok {
		w.limit(specValueChainFinding, path)
		return ""
	}
	if value.Tag == "!!null" {
		return "empty value"
	}
	if specTextField(name) && !specStringScalar(value) {
		return "not a string: " + specNodeKind(value)
	}
	return ""
}

// specTextField reports whether the field holds human-readable text. In
// OpenAPI 3.0.3 description, summary and operationId are strings, and so
// is the title of the info and schema objects; deprecated is a Boolean and
// is not one of them.
func specTextField(name string) bool {
	switch name {
	case "description", "summary", "title", "operationId":
		return true
	}
	return false
}

// specStringScalar reports whether node is a string scalar. Plain date
// text such as 2026-12-05 counts: YAML 1.2, which OpenAPI uses, resolves
// it to a string, and only the YAML 1.1 implicit type of yaml.v3 tags it
// !!timestamp. A tag written in the document is not read that way: the
// parser marks it with yaml.TaggedStyle, and an explicit !!timestamp is a
// non-string type, as !!int or !!bool are.
func specStringScalar(value *yaml.Node) bool {
	if value.Kind != yaml.ScalarNode {
		return false
	}
	if value.Tag == "!!str" {
		return true
	}
	return value.Tag == "!!timestamp" && value.Style&yaml.TaggedStyle == 0
}

// specNodeKind names the kind and tag of a node for a finding.
func specNodeKind(node *yaml.Node) string {
	switch node.Kind {
	case yaml.MappingNode:
		return "!!map mapping"
	case yaml.SequenceNode:
		return "!!seq sequence"
	}
	return node.ShortTag() + " scalar"
}

// specStrictFindings walks the tree as written, before the rule is applied,
// and reports a scalar key that is written twice in one mapping, at that
// mapping.
// Decoding into nodes keeps both keys where decoding into values refuses
// them, so the walk alone could judge each copy and pass. Every mapping is
// read, data included. An alias is not entered: what a merge key brings is
// not a key of the mapping that merges it.
func specStrictFindings(node *yaml.Node, path string, findings []specStringFinding) []specStringFinding {
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) > 0 {
			findings = specStrictFindings(node.Content[0], path, findings)
		}
	case yaml.SequenceNode:
		for i, item := range node.Content {
			findings = specStrictFindings(item, fmt.Sprintf("%s[%d]", path, i), findings)
		}
	case yaml.MappingNode:
		findings = specStrictEntries(node, path, findings)
	}
	return findings
}

// specStrictEntries reads the entries of a mapping for specStrictFindings.
func specStrictEntries(mapping *yaml.Node, path string, findings []specStringFinding) []specStringFinding {
	findings = specRepeatedKeys(mapping, path, findings)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		findings = specStrictFindings(mapping.Content[i+1], path+"."+specKeyText(mapping.Content[i]), findings)
	}
	return findings
}

// specKeyText returns the text a scalar key stands for, following an alias
// to the end of its chain, or "" for any other key.
func specKeyText(node *yaml.Node) string {
	node, ok := specChainEnd(node)
	if !ok || node.Kind != yaml.ScalarNode {
		return ""
	}
	return node.Value
}

// specRepeatedKeys appends a finding for each key of the mapping that was
// written before it. Keys are told apart by the text of the scalar they
// stand for, an empty text included; a key that is not a scalar is not
// compared.
func specRepeatedKeys(mapping *yaml.Node, path string, findings []specStringFinding) []specStringFinding {
	seen := map[string]bool{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, ok := specChainEnd(mapping.Content[i])
		if !ok || key.Kind != yaml.ScalarNode {
			continue
		}
		if seen[key.Value] {
			findings = append(findings, specStringFinding{path: path, detail: fmt.Sprintf("duplicate key %q", key.Value)})
			continue
		}
		seen[key.Value] = true
	}
	return findings
}

// publicSpecStringFloor is the smallest number of text fields a walk of the
// shipped document may judge; the spec currently carries 335 (260
// descriptions, 37 summaries, 37 operationIds and one title).
const publicSpecStringFloor = 250

// loadPublicSpecDocument parses docs/api/openapi.yaml into a node tree.
func loadPublicSpecDocument(tb testing.TB) *yaml.Node {
	tb.Helper()
	raw, err := os.ReadFile(publicOpenAPISpec) // #nosec G304 -- compile-time spec constant
	if err != nil {
		tb.Fatalf("read public spec: %v", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		tb.Fatalf("parse %s: %v", publicOpenAPISpec, err)
	}
	return &doc
}

// specFindingLines returns the findings of a walk, one per line.
func specFindingLines(findings []specStringFinding) string {
	lines := make([]string, len(findings))
	for i, finding := range findings {
		lines[i] = finding.String()
	}
	return strings.Join(lines, "\n")
}

// TestGatewayOpenAPIDocumentStringFields runs the guard over the shipped
// public document and prints every finding with its path.
func TestGatewayOpenAPIDocumentStringFields(t *testing.T) {
	doc := loadPublicSpecDocument(t)
	walk := specStringAudit(doc)
	for _, finding := range walk.findings {
		t.Errorf("%s in %s — a text field that holds a comma must be quoted and must be a string, no field may be empty and no key may be written twice",
			finding, publicOpenAPISpec)
	}
	if walk.judged < publicSpecStringFloor {
		t.Fatalf("the walk judged only %d text fields of %s, below the %d floor — it is skipping document structure",
			walk.judged, publicOpenAPISpec, publicSpecStringFloor)
	}

	// Control: one empty entry appended to the shipped tree must be
	// reported, and it must be the only finding.
	root := doc.Content[0]
	root.Content = append(root.Content, specText("control"), specNull())
	findings := specStringAudit(doc).findings
	if len(findings) != 1 || findings[0].String() != ".control: empty value" {
		t.Errorf("appended empty entry: findings =\n%s\nwant exactly .control: empty value", specFindingLines(findings))
	}
}

// specSnippetWalk parses a snippet the parser accepts and walks it.
func specSnippetWalk(t *testing.T, source string) *specWalk {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
		t.Fatalf("snippet must parse: %v", err)
	}
	return specStringAudit(&doc)
}

// TestGatewayOpenAPIStringFields pins the rule on parsed snippets. The
// first five rows hold the two cut lines of the public document and their
// quoted repairs, verbatim and inside their document nesting; the fifth
// holds both cuts together, as the document was shipped with them. Every
// expectation is written out by hand: one line per finding,
// "<path>: <detail>", or "" when nothing is reported.
func TestGatewayOpenAPIStringFields(t *testing.T) {
	rows := []struct {
		name   string
		source string
		want   string
	}{
		// Comma cuts: each is reported where it left an empty entry.
		{name: "completed_at_description_cut_at_its_document_place", source: `components: { schemas: { BatchObject: { properties: { completed_at: {type: integer, description: Unix seconds, terminal state only} } } } }`,
			want: ".components.schemas.BatchObject.properties.completed_at.terminal state only: empty value"},
		{name: "completed_at_description_quoted", source: `components: { schemas: { BatchObject: { properties: { completed_at: {type: integer, description: "Unix seconds, terminal state only"} } } } }`,
			want: ""},
		{name: "403_description_cut_at_its_document_place", source: `paths: { /chat/completions: { post: { responses: { "403": {description: Model not allowed for this key, or team has no budget configured, $ref: "#/components/schemas/Error"} } } } }`,
			want: ".paths./chat/completions.post.responses.403.or team has no budget configured: empty value"},
		{name: "403_description_quoted", source: `paths: { /chat/completions: { post: { responses: { "403": {description: "Model not allowed for this key, or team has no budget configured", $ref: "#/components/schemas/Error"} } } } }`,
			want: ""},
		{name: "base_document_with_both_cuts_reports_both_empty_entries", source: `components: { schemas: { BatchObject: { properties: { completed_at: {type: integer, description: Unix seconds, terminal state only} } } } }
paths: { /chat/completions: { post: { responses: { "403": {description: Model not allowed for this key, or team has no budget configured, $ref: "#/components/schemas/Error"} } } } }`,
			want: ".components.schemas.BatchObject.properties.completed_at.terminal state only: empty value\n.paths./chat/completions.post.responses.403.or team has no budget configured: empty value"},
		{name: "summary_cut", source: `get: { summary: List models, own org only }`,
			want: ".get.own org only: empty value"},
		{name: "parameter_description_cut", source: `parameters: [{ name: mode, in: query, description: Shadow, or enforce }]`,
			want: ".parameters[0].or enforce: empty value"},
		{name: "response_header_description_cut", source: `responses: { "200": { headers: { X-Unsupported: { description: Dropped fields, never silent } } } }`,
			want: ".responses.200.headers.X-Unsupported.never silent: empty value"},
		{name: "cut_wrapped_over_three_lines", source: `responses:
  "400": { description: The body has a
    "quoted label, # explanation?
    remainder }`,
			want: ".responses.400.remainder: empty value"},
		{name: "cut_whose_first_segment_is_not_text", source: `responses: { "400": { description: 400, bad request } }`,
			want: ".responses.400.description: not a string: !!int scalar\n.responses.400.bad request: empty value"},
		{name: "cut_whose_first_segment_is_a_date", source: `info: { description: 2026-12-05, TTL }`,
			want: ".info.TTL: empty value"},

		// Shapes a text field must not take.
		{name: "description_is_empty", source: `responses: { "400": { description: } }`,
			want: ".responses.400.description: empty value"},
		{name: "description_is_a_mapping", source: `responses: { "400": { description: { text: nope } } }`,
			want: ".responses.400.description: not a string: !!map mapping"},
		{name: "description_is_a_sequence", source: `responses: { "400": { description: [ a, b ] } }`,
			want: ".responses.400.description: not a string: !!seq sequence"},
		{name: "description_is_a_number", source: `info: { description: 1 }`,
			want: ".info.description: not a string: !!int scalar"},
		{name: "description_is_a_boolean", source: `info: { description: true }`,
			want: ".info.description: not a string: !!bool scalar"},
		{name: "description_aliased_to_a_null_anchor", source: `x-missing: &none null
info: { description: *none }`,
			want: ".info.description: empty value"},
		{name: "link_description_is_empty", source: `responses: { "200": { links: { next: { description: } } } }`,
			want: ".responses.200.links.next.description: empty value"},
		{name: "component_link_description_is_empty", source: `components: { links: { next: { description: null } } }`,
			want: ".components.links.next.description: empty value"},
		{name: "request_body_description_is_empty_outside_a_link", source: `requestBody: { description: }`,
			want: ".requestBody.description: empty value"},

		// title and operationId are text fields as well.
		{name: "title_is_a_number", source: `info: { title: 403 }`,
			want: ".info.title: not a string: !!int scalar"},
		{name: "title_is_empty", source: `info: { title: }`,
			want: ".info.title: empty value"},
		{name: "operation_id_is_a_boolean", source: `get: { operationId: true }`,
			want: ".get.operationId: not a string: !!bool scalar"},
		{name: "operation_id_is_a_mapping_at_its_document_place", source: `paths: { /chat/completions: { post: { operationId: {id: createChatCompletion} } } }`,
			want: ".paths./chat/completions.post.operationId: not a string: !!map mapping"},
		{name: "title_and_operation_id_strings_pass", source: `info: { title: "Yabanin, API" }
paths: { /models: { get: { operationId: listModels } } }`,
			want: ""},
		{name: "properties_named_title_and_operation_id_are_names", source: `schema: { properties: { title: { type: string }, operationId: { type: boolean } } }`,
			want: ""},
		{name: "deprecated_is_a_boolean_and_not_text", source: `get: { deprecated: true }`,
			want: ""},

		// A name is never a keyword: a name spelled like one is judged
		// like any other name.
		{name: "property_named_x_id_with_an_empty_description", source: `schema: { properties: { x-id: { type: string, description: } } }`,
			want: ".schema.properties.x-id.description: empty value"},
		{name: "component_schema_named_x_id_with_a_non_string_description", source: `components: { schemas: { x-id: { type: string, description: 1 } } }`,
			want: ".components.schemas.x-id.description: not a string: !!int scalar"},
		{name: "response_header_named_x_trace_id_with_an_empty_description", source: `responses: { "400": { headers: { x-trace-id: { schema: { type: string }, description: } } } }`,
			want: ".responses.400.headers.x-trace-id.description: empty value"},
		{name: "callback_named_x_notify_is_judged_like_any_other_name", source: `callbacks: { x-notify: { "{$request.body#/url}": { post: { description: null } } } }`,
			want: ".callbacks.x-notify.{$request.body#/url}.post.description: empty value"},
		{name: "key_aliased_to_description_is_judged_under_that_name", source: `x-key: &key description
info: { *key: null }`,
			want: ".info.description: empty value"},
		{name: "key_aliased_to_an_extension_name_is_not_judged", source: `x-key: &key x-example
info: { *key: { description: null } }`,
			want: ""},

		// Merge keys: the merged members belong to the object that merges
		// them and are judged in its context.
		{name: "merge_key_brings_an_empty_entry", source: `x-shared: &shared { description: ok, leftover }
responses: { "400": { <<: *shared } }`,
			want: ".responses.400.<<.leftover: empty value"},
		{name: "merge_sequence_is_judged_member_by_member", source: `x-a: &a { description: ok }
x-b: &b { summary }
get: { <<: [*a, *b] }`,
			want: ".get.<<[1].summary: empty value"},
		{name: "merge_key_into_a_name_keyed_container_leaves_names_unjudged", source: `x-more: &more { /old: null }
paths: { <<: *more }`,
			want: ""},
		{name: "merge_key_into_a_link_object_keeps_parameters_as_data", source: `x-shared: &shared { parameters: { status: null, description: 400 } }
responses: { "200": { links: { next: { <<: *shared } } } }`,
			want: ""},
		{name: "merge_key_into_the_components_object_keeps_link_parameters_as_data", source: `x-more: &more { links: { next: { parameters: { status: null } } } }
components: { <<: *more }`,
			want: ""},
		{name: "merge_key_with_a_quoted_description", source: `x-shared: &shared { description: "Shared, quoted" }
responses: { "400": { <<: *shared, content: { application/json: { schema: { type: object } } } } }`,
			want: ""},

		// Only a << tagged !!merge is a merge key: a quoted one, a name
		// tagged !!merge and an alias to a plain << are member names, judged
		// like any other member, because yaml.v3 tests the key as written.
		{name: "quoted_merge_name_at_its_document_place_is_a_property", source: `components: { schemas: { UsageTotals: { properties: { groups: { type: array, items: { type: object, properties: { "<<": {type: string, description: 403}, requests: {type: integer} } } } } } } }`,
			want: ".components.schemas.UsageTotals.properties.groups.items.properties.<<.description: not a string: !!int scalar"},
		{name: "aliased_merge_key_at_its_document_place_is_a_property", source: `x-review-key: &mergeName <<
components: { schemas: { UsageTotals: { properties: { groups: { type: array, items: { type: object, properties: { *mergeName : {type: string, description: 403}, requests: {type: integer} } } } } } } }`,
			want: ".components.schemas.UsageTotals.properties.groups.items.properties.<<.description: not a string: !!int scalar"},
		{name: "single_quoted_merge_name_under_paths_is_a_path_name", source: `paths: { '<<': { get: { description: null } } }`,
			want: ".paths.<<.get.description: empty value"},
		{name: "merge_tag_on_another_name_is_a_member_name", source: `properties: {!!merge value: {type: string, description: 403}}`,
			want: ".properties.value.description: not a string: !!int scalar"},
		// An explicit !!merge on << is a merge key, as a plain << is.
		{name: "explicit_merge_tag_on_a_merge_key_is_a_merge", source: `x-shared: &shared { description: ok, leftover }
responses: { "400": { !!merge <<: *shared } }`,
			want: ".responses.400.<<.leftover: empty value"},

		// A key written twice in one mapping is reported at that mapping
		// before anything is judged there; what a merge key brings is no key
		// of the mapping that merges it.
		{name: "duplicate_description_keys_at_their_document_place", source: `servers: [{ url: https://api.yabanin.io/v1, description: "Gateway (production)", description: "Gateway (other wording)" }]`,
			want: ".servers[0]: duplicate key \"description\""},
		{name: "single_description_key_per_server_is_not_a_duplicate", source: `servers: [{ url: https://api.yabanin.io/v1, description: "Gateway (production)" }, { url: http://localhost:8082/v1, description: Gateway (local dev) }]`,
			want: ""},
		{name: "duplicate_description_keys_where_one_is_a_cut", source: `servers: [{ url: https://api.yabanin.io/v1, description: Gateway, description: broken, and cut }]`,
			want: ".servers[0]: duplicate key \"description\"\n.servers[0].and cut: empty value"},
		{name: "duplicate_keys_in_a_merge_source_are_reported_at_the_source", source: `x-shared: &shared { description: first, description: second }
responses: { "400": { <<: *shared } }`,
			want: ".x-shared: duplicate key \"description\""},
		{name: "merged_description_beside_an_explicit_one_is_not_a_duplicate", source: `x-shared: &shared { description: "Shared, quoted" }
responses: { "400": { <<: *shared, description: "Own, quoted" } }`,
			want: ""},
		{name: "duplicate_keys_in_example_data_are_reported", source: `responses: { "200": { example: { id: 1, id: 2 } } }`,
			want: ".responses.200.example: duplicate key \"id\""},
		{name: "duplicate_keys_in_an_extension_are_reported", source: `info: { x-note: { id: 1, id: 2 } }`,
			want: ".info.x-note: duplicate key \"id\""},
		{name: "key_aliased_to_a_written_key_is_a_duplicate", source: `x-key: &key description
info: { description: ok, *key: also ok }`,
			want: ".info: duplicate key \"description\""},
		{name: "duplicate_empty_keys_are_reported", source: `properties: { "": { description: first }, "": { description: second } }`,
			want: ".properties: duplicate key \"\""},
		{name: "duplicate_root_keys_are_reported_at_the_root", source: `info: { title: first }
info: { title: second }`,
			want: "$: duplicate key \"info\""},

		// Aliases are judged as if written in place; each refusal is
		// reported once per walk.
		{name: "self_containing_value_alias_is_reported_once", source: `x-loop: &loop [*loop]
info: { contact: *loop }`,
			want: ".info.contact[0][0]: alias cycle"},
		{name: "shared_alias_is_judged_at_both_places_that_reach_it", source: `x-shared: &shared { description: null }
responses: { "400": *shared, "401": *shared }`,
			want: ".responses.400.description: empty value\n.responses.401.description: empty value"},
		{name: "alias_node_inside_an_anchor_aliased_twice_is_judged_at_both_expansions", source: `x-bad: &bad { description: null }
x-shared: &shared { parameters: [ *bad ] }
responses: { "400": *shared, "401": *shared }`,
			want: ".responses.400.parameters[0].description: empty value\n.responses.401.parameters[0].description: empty value"},
		{name: "alias_inside_a_sequence_reached_through_an_alias_is_judged", source: `x-none: &none null
x-seq: &seq [{ description: *none }]
parameters: *seq`,
			want: ".parameters[0].description: empty value"},
		{name: "self_aliasing_mapping_is_judged_once_per_expansion_path", source: `x-m: &m { description: null, again: *m }
foo: *m`,
			want: ".foo.description: empty value\n.foo.again.description: empty value\n.foo.again.again: alias cycle"},

		// Well-formed documents: nothing is reported. Quoting styles and
		// block scalars are judged by the parser alone.
		{name: "double_quoted_description_keeps_comma_comment_and_question_mark", source: `responses: { "400": { description: "Invalid scope, TTL, or subject type? # kept" } }`,
			want: ""},
		{name: "single_quoted_description_keeps_comma_comment_and_question_mark", source: `responses: { "400": { description: 'Invalid scope, TTL, or subject type? # kept' } }`,
			want: ""},
		{name: "block_literal_description_keeps_comma_comment_and_question_mark", source: `responses:
  "400":
    description: |
      Invalid scope, TTL, or subject type? # kept`,
			want: ""},
		{name: "folded_description_keeps_its_lines", source: `responses:
  "503":
    description: >-
      Budget or whitelist check unavailable (fail-closed).
      If Core cannot confirm the durable start of a paid request, it returns
      history_unavailable before contacting the provider.`,
			want: ""},
		{name: "plain_block_description_keeps_commas_braces_and_quoted_keys", source: `description: OpenAI-compatible error envelope ({"error":{...}}).`,
			want: ""},
		{name: "plain_block_description_keeps_commas", source: `description: OpenAI-compatible embeddings. Unlisted parameters (encoding_format, dimensions, ...) pass through verbatim.`,
			want: ""},
		{name: "plain_flow_description_keeps_quotes_without_a_comma", source: `model: {type: string, description: Model name (routing alias like "smart" or a concrete model)}`,
			want: ""},
		{name: "description_aliased_to_a_string_anchor", source: `x-wording: &text "Invalid scope, TTL, or subject type"
info: { description: *text }`,
			want: ""},

		// Data is never entered, whatever it holds.
		{name: "schema_keywords_hold_data", source: `temperature: {type: number, default: null, example: null, enum: [1, 2], const: { description: null }}`,
			want: ""},
		{name: "property_named_description", source: `schema: { properties: { description: { type: string } } }`,
			want: ""},
		{name: "description_inside_an_example_object", source: `responses: { "200": { example: { description: { a: b }, leftover } } }`,
			want: ""},
		{name: "description_inside_a_vendor_extension", source: `responses: { "200": { x-vendor: { description: { a: b }, leftover } } }`,
			want: ""},
		{name: "example_named_summary_holds_a_description_in_its_value", source: `content: { application/json: { examples: { summary: { value: { description: { a: b } } } } } }`,
			want: ""},
		{name: "security_scheme_named_description", source: `security: [{ description: [] }]`,
			want: ""},
		{name: "response_header_named_description", source: `responses: { "400": { headers: { description: { schema: { type: string } } } } }`,
			want: ""},
		{name: "response_keyed_by_status_code_with_an_empty_body_is_not_judged", source: `responses: { "500": null }`,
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
		{name: "paths_object_vendor_extension", source: `paths: { x-diagnostics: { description: null } }`,
			want: ""},
		{name: "responses_object_vendor_extension", source: `paths: { /status: { get: { responses: { "200": { description: ok }, x-diagnostics: { summary: 1 } } } } }`,
			want: ""},
		{name: "callbacks_object_vendor_extension", source: `callbacks: { cb: { x-diagnostics: { description: null }, post: { description: ok } } }`,
			want: ""},
		{name: "components_vendor_extension", source: `components: { x-diagnostics: { settings: { description: null } } }`,
			want: ""},

		// Plain date text is a string under YAML 1.2.
		{name: "plain_date_description", source: `info: { title: Demo, version: "1", description: 2026-12-05 }`,
			want: ""},
		{name: "plain_date_time_summary", source: `get: { summary: 2026-12-05T10:00:00Z }`,
			want: ""},

		// A tag written in the document keeps its type: the implicit
		// !!timestamp of plain date text is the only non-string tag read as
		// text.
		{name: "explicit_timestamp_description_is_not_a_string", source: `info: { description: !!timestamp 2026-12-05 }`,
			want: ".info.description: not a string: !!timestamp scalar"},
		{name: "explicit_timestamp_title_is_not_a_string", source: `info: { title: !!timestamp 2026-12-05T10:00:00Z }`,
			want: ".info.title: not a string: !!timestamp scalar"},
		{name: "explicit_string_description_of_numeric_text_is_a_string", source: `info: { description: !!str 403 }`,
			want: ""},
		{name: "explicit_integer_description_is_not_a_string", source: `info: { description: !!int 403 }`,
			want: ".info.description: not a string: !!int scalar"},

		// Routes of the walk, each pinned by a text field of the wrong type
		// placed under it.
		{name: "all_of_item_description", source: `schema: { allOf: [ { description: 1 } ] }`,
			want: ".schema.allOf[0].description: not a string: !!int scalar"},
		{name: "one_of_item_description", source: `input: { oneOf: [ { type: string }, { type: array, items: {}, description: true } ] }`,
			want: ".input.oneOf[1].description: not a string: !!bool scalar"},
		{name: "any_of_item_title", source: `schema: { anyOf: [ { title: ~ } ] }`,
			want: ".schema.anyOf[0].title: empty value"},
		{name: "parameter_schema_description", source: `parameters: [ { name: mode, in: query, schema: { description: ~ } } ]`,
			want: ".parameters[0].schema.description: empty value"},
		{name: "response_content_schema_description", source: `responses: { "200": { content: { application/json: { schema: { description: [] } } } } }`,
			want: ".responses.200.content.application/json.schema.description: not a string: !!seq sequence"},
		{name: "example_object_summary_and_description", source: `content: { application/json: { examples: { ok: { summary: 1, description: { a: b } } } } }`,
			want: ".content.application/json.examples.ok.summary: not a string: !!int scalar\n.content.application/json.examples.ok.description: not a string: !!map mapping"},
		{name: "security_scheme_description", source: `components: { securitySchemes: { bearerAuth: { type: http, scheme: bearer, description: 403 } } }`,
			want: ".components.securitySchemes.bearerAuth.description: not a string: !!int scalar"},
		{name: "component_request_body_description", source: `components: { requestBodies: { body: { description: 403 } } }`,
			want: ".components.requestBodies.body.description: not a string: !!int scalar"},

		// Shapes of the shipped document that must stay unreported.
		{name: "root_security_and_security_schemes", source: `security: [{ bearerAuth: [] }]
components: { securitySchemes: { bearerAuth: { type: http, scheme: bearer, bearerFormat: API_KEY } } }`,
			want: ""},
		{name: "servers_with_and_without_a_description", source: `servers: [{ url: https://api.yabanin.io/v1, description: Gateway (production) }, { url: http://localhost:8082 }]`,
			want: ""},
		{name: "path_level_servers_and_empty_security_list", source: `paths: { /healthz: { servers: [{ url: http://localhost:8082 }], get: { security: [], operationId: gatewayHealth } } }`,
			want: ""},
		{name: "open_schema_shapes", source: `input:
  oneOf:
    - type: string
    - type: array
      items: {}
aliases: { type: object, additionalProperties: { type: string } }
required: [model, input]`,
			want: ""},
		{name: "sequence_of_parameter_objects", source: `parameters: [{ name: mode, in: query, description: "shadow, or enforce (applied)" }, { name: labels, description: plain }]`,
			want: ""},
		{name: "nullable_enum_default_and_example_keywords", source: `code: {type: string, nullable: true, description: "Stable machine code when present (unsupported_feature, key_expired, *_not_supported_for_provider, ...)"}
object: {type: string, example: model}
ttl_seconds: {type: integer, default: 7200, minimum: 60, maximum: 43200}`,
			want: ""},

		// Limits of the rule, pinned as they are: a remainder that carries
		// its own value, or that opens on the next line of a block mapping,
		// looks like a field; a remainder of one keyword alone is read as
		// structure, and one whose first word starts with x- as data.
		{name: "remainder_with_its_own_value", source: `responses: { "400": { description: a, b: c } }`,
			want: ""},
		{name: "block_description_whose_next_line_opens_a_pair", source: `info:
  description: The request was
  refused: retry later`,
			want: ""},
		{name: "remainder_of_one_keyword_alone", source: `responses: { "400": { description: Invalid, links } }`,
			want: ""},
		{name: "remainder_whose_first_word_starts_with_x", source: `responses: { "400": { description: Returns items, x-ray mode } }`,
			want: ""},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := specFindingLines(specSnippetWalk(t, row.source).findings); got != row.want {
				t.Errorf("findings =\n%s\nwant\n%s", got, row.want)
			}
		})
	}
}

// TestGatewayOpenAPIStringFieldParserRefusals pins that a `key: value` pair
// opened on the same line as a plain description is not YAML at all: the
// parser refuses the document, and with it the test that loads the spec, so
// such a cut can never reach the walk.
func TestGatewayOpenAPIStringFieldParserRefusals(t *testing.T) {
	rows := []struct {
		name, source, wantErr string
	}{
		{"flow_mapping", `info: { description: Status: ok }`, "did not find expected ',' or '}'"},
		{"flow_mapping_with_a_comma_after_it", `info: { description: Status: ok, retry later }`, "did not find expected ',' or '}'"},
		{"block_mapping", "info:\n  description: status: ok, metadata", "mapping values are not allowed in this context"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var doc yaml.Node
			err := yaml.Unmarshal([]byte(row.source), &doc)
			if err == nil || !strings.Contains(err.Error(), row.wantErr) {
				t.Errorf("error = %v, want a parser refusal naming %q", err, row.wantErr)
			}
		})
	}
}

func specText(text string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: text}
}

func specNull() *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"} }

// specMapping and specSequence build the nodes of a hand-built tree.
func specMapping(pairs ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: pairs}
}

func specSequence(items ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.SequenceNode, Content: items}
}

// specAliasChain returns links aliases that end at target.
func specAliasChain(target *yaml.Node, links int) *yaml.Node {
	for ; links > 0; links-- {
		target = &yaml.Node{Kind: yaml.AliasNode, Alias: target}
	}
	return target
}

// specResponse holds pairs in the "400" response of a document.
func specResponse(pairs ...*yaml.Node) *yaml.Node {
	return specMapping(specText("responses"), specMapping(specText("400"), specMapping(pairs...)))
}

// specBrokenContact is an object whose only defect is an empty description.
func specBrokenContact() *yaml.Node {
	return specMapping(specText("description"), specNull())
}

// TestGatewayOpenAPIStringFieldAliasLimits pins the chain limit on
// hand-built node trees, the only place where a chain of aliases exists: a
// chain at the limit is judged, a longer one is reported once per walk and
// kind, at the place of the chain, and is neither judged nor followed.
func TestGatewayOpenAPIStringFieldAliasLimits(t *testing.T) {
	rows := []struct {
		name string
		node *yaml.Node
		want string
	}{
		{name: "value_chain_at_the_limit_is_judged",
			node: specResponse(specText("description"), specAliasChain(specNull(), specAliasChainLimit)),
			want: ".responses.400.description: empty value"},
		{name: "value_chain_over_the_limit_is_reported_once",
			node: specResponse(specText("description"), specAliasChain(specNull(), specAliasChainLimit+1),
				specText("summary"), specAliasChain(specNull(), specAliasChainLimit+1)),
			want: ".responses.400.description: alias chain too long for a value"},
		{name: "key_chain_at_the_limit_is_read_as_its_key",
			node: specResponse(specAliasChain(specText("description"), specAliasChainLimit), specNull()),
			want: ".responses.400.description: empty value"},
		{name: "key_chain_over_the_limit_is_reported_once_at_the_mapping",
			node: specResponse(specAliasChain(specText("description"), specAliasChainLimit+1), specText("x"),
				specAliasChain(specText("summary"), specAliasChainLimit+1), specText("y")),
			want: ".responses.400: alias chain too long for a key"},
		{name: "non_leaf_field_chain_at_the_limit_is_followed",
			node: specResponse(specText("contact"), specAliasChain(specBrokenContact(), specAliasChainLimit)),
			want: ".responses.400.contact.description: empty value"},
		{name: "non_leaf_field_chain_over_the_limit_is_not_followed",
			node: specResponse(specText("contact"), specAliasChain(specBrokenContact(), specAliasChainLimit+1)),
			want: ".responses.400.contact: alias chain too long for a value"},
		{name: "sequence_item_chain_over_the_limit_is_not_followed",
			node: specResponse(specText("parameters"), specSequence(specAliasChain(specBrokenContact(), specAliasChainLimit+1))),
			want: ".responses.400.parameters[0]: alias chain too long for a value"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := specFindingLines(specStringAudit(row.node).findings); got != row.want {
				t.Errorf("findings =\n%s\nwant\n%s", got, row.want)
			}
		})
	}
}

// TestGatewayOpenAPIStringFieldAliasedMergeKey pins the key the parser
// hands the walk for a plain << reached through an alias: the key is an
// alias node, and the scalar at the end of its chain would pass the merge
// test. yaml.v3 tests for a merge before it follows an alias, so the walk
// reads the key as the member name "<<"; read as a merge, the member under
// it would be judged as names and its description would stay invisible.
func TestGatewayOpenAPIStringFieldAliasedMergeKey(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("x-key: &name <<\nproperties: { *name : {type: string, description: 403} }"), &doc); err != nil {
		t.Fatalf("snippet must parse: %v", err)
	}
	raw := doc.Content[0].Content[3].Content[0] // the first key of the properties mapping
	end, ok := specChainEnd(raw)
	if !ok || raw == end || !specMergeKey(end) {
		t.Fatalf("key is %v and its chain ends at %q tagged %s; want an alias to a merge scalar", raw.Kind, end.Value, end.Tag)
	}
	key := (&specWalk{reported: map[string]bool{}}).specReadKey(raw, ".properties")
	if want := (specKey{name: "<<"}); key != want {
		t.Errorf("key read as %#v, want %#v: a member name, not a merge", key, want)
	}
}

// specLeafSnippet holds count aliases of an anchor whose description is
// empty, under parameters.
func specLeafSnippet(count int) string {
	leaves := strings.TrimSuffix(strings.Repeat("*bad, ", count), ", ")
	return fmt.Sprintf("x-bad: &bad { description: null }\nparameters: [%s]\n", leaves)
}

// TestGatewayOpenAPIStringFieldFollowBudget pins the follow budget: of 1001
// aliases to an empty description the walk follows the first 1000, judges
// their descriptions and refuses the last one, once.
func TestGatewayOpenAPIStringFieldFollowBudget(t *testing.T) {
	findings := specSnippetWalk(t, specLeafSnippet(specAliasFollowBudget+1)).findings
	if len(findings) != specAliasFollowBudget+1 {
		t.Fatalf("findings = %d, want %d empty descriptions and one refusal", len(findings), specAliasFollowBudget)
	}
	for _, pin := range []struct {
		index int
		want  string
	}{
		{0, ".parameters[0].description: empty value"},
		{999, ".parameters[999].description: empty value"},
		{1000, ".parameters[1000]: alias follow budget exceeded"},
	} {
		if got := findings[pin.index].String(); got != pin.want {
			t.Errorf("findings[%d] = %s, want %s", pin.index, got, pin.want)
		}
	}
}
