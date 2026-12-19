package profile

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

func projectionDecl() ServiceDecl {
	return ServiceDecl{Input: SchemaPin{"service.text-input.v1", "190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"}, Output: SchemaPin{"service.findings.v1", "2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"}, Projection: ServiceProjection{"prompt", "text", "string"}, RequestByteCap: 16}
}

func TestSealedServiceBody(t *testing.T) {
	d := projectionDecl()
	s, err := CompileServiceSchemas(d)
	require.NoError(t, err)
	for _, meta := range []map[string]string{{"org_id": "spoof", "text": "private"}, {"text": "hidden", "org_id": "other"}} {
		in := verticals.Request{OrgID: "spoof", SystemPrompt: "decoy", ModelRequested: "fake", Metadata: meta, Prompt: "é X7"}
		out, err := s.ProjectInput(d, in)
		require.NoError(t, err)
		require.Equal(t, `{"text":"é X7"}`, string(out))
		in.Prompt = "<&>"
		out, err = s.ProjectInput(d, in)
		require.NoError(t, err)
		require.Equal(t, `{"text":"<&>"}`, string(out))
	}
}

func TestProjectionRefusals(t *testing.T) {
	d := projectionDecl()
	s, err := CompileServiceSchemas(d)
	require.NoError(t, err)
	in := verticals.Request{Prompt: "é X7"}
	for _, tc := range []struct {
		change func(*ServiceDecl)
		in     verticals.Request
		want   error
	}{
		{func(d *ServiceDecl) { d.RequestByteCap = 15 }, in, ErrProjectionOverflow},
		{func(d *ServiceDecl) { d.Output.SHA256 = d.Input.SHA256 }, in, ErrDigestMismatch},
		{func(d *ServiceDecl) { d.Projection.Field = "system_prompt" }, in, ErrInvalid},
		{func(d *ServiceDecl) { d.Projection.Wire = "note" }, in, ErrInvalid},
		{func(d *ServiceDecl) {}, verticals.Request{Metadata: map[string]string{"prompt": "fake"}}, ErrProjectionMissingField},
		{func(d *ServiceDecl) {}, verticals.Request{Prompt: "\xff"}, ErrInvalid},
	} {
		c := d
		tc.change(&c)
		out, err := s.ProjectInput(c, tc.in)
		require.ErrorIs(t, err, tc.want)
		require.Nil(t, out)
	}
}

func TestPinnedServiceSchemaRefusals(t *testing.T) {
	d := projectionDecl()
	in := serviceSchemaDocuments[d.Input.SHA256]
	out := serviceSchemaDocuments[d.Output.SHA256]
	for _, tc := range []struct {
		from, to string
		want     error
	}{
		{`"type":"string"`, `"type":"string","type":"boolean"`, ErrProjectionDuplicateKey},
		{`"type":"string"`, `"$ref":"https://schema.example.test/text"`, ErrProjectionReference},
		{`"additionalProperties":false`, `"additionalProperties":true`, ErrInvalid},
		{`"type":"string"`, `"type":"array","items":{"type":"boolean"}`, ErrInvalid},
		{`"type":"string"`, `"type":"string","pattern":".*"`, ErrInvalid},
		{`"service.text-input.v1"`, `"other.v1"`, ErrInvalid},
	} {
		doc := strings.Replace(in, tc.from, tc.to, 1)
		c := d
		c.Input.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(doc)))
		s, err := compileServiceSchemas(c, map[string]string{c.Input.SHA256: doc, c.Output.SHA256: out})
		require.ErrorIs(t, err, tc.want)
		require.Nil(t, s)
	}
	s, err := compileServiceSchemas(d, map[string]string{d.Input.SHA256: in, d.Output.SHA256: out + " "})
	require.ErrorIs(t, err, ErrDigestMismatch)
	require.Nil(t, s)
}
