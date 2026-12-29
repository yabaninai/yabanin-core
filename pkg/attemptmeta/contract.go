package attemptmeta

// The identifiers here are the frozen v1 contract of docs/api/ATTEMPT-TELEMETRY.md
// section 5. CV-03a-03 and the CV-03b stand verification bind these names, not
// the prose: changing any value is a contract change, never a tuning knob.

// SchemaVersion is the sealed attempt-metadata version this package reads.
// A set stored under another version has unknown coverage and is never
// surfaced as rows; a replay under another version conflicts with the seal.
const SchemaVersion = 1

// SupportedSchemaVersion reports whether a stored set version is readable
// under this contract.
func SupportedSchemaVersion(v int) bool { return v == SchemaVersion }

// One attempt page is fetched in this range; an outside size is refused, not clamped.
const (
	PageSizeMin     = 1
	PageSizeDefault = 25
	PageSizeMax     = 100
)

// ValidPageSize reports whether limit is a permitted attempt page size.
func ValidPageSize(limit int) bool { return limit >= PageSizeMin && limit <= PageSizeMax }

// MaxWireBytes bounds the capture scalar before parsing. A larger terminal
// fact is refused, never truncated.
const MaxWireBytes = 256 * 1024

// ReadScope is the exact set one bounded attempt read may select: the visible
// log row addressed by its positive row key, with the organization and
// server-minted invocation ID that row carries. Every child query, continuation
// resolution and returned page stays inside these fields; a continuation binds
// them plus the manifest's schema version and the last returned ordinal.
type ReadScope struct {
	OrgID        string `json:"org_id"`
	InvocationID string `json:"invocation_id"`
	RowKey       int64  `json:"row_key"`
}

// RedactionClass names one content class that must never reach attempt
// storage, cursors or diagnostics. Storage enforces this through the typed
// member allowlist of AttemptRecord and the bounded identifier charset;
// producers must place configured identifiers only, and the stand
// verification checks each class by canary absence.
type RedactionClass string

// RedactionClass values are the frozen class markers of the contract.
const (
	RedactErrorText      RedactionClass = "raw_error_text"
	RedactURL            RedactionClass = "url"
	RedactHeader         RedactionClass = "header"
	RedactKey            RedactionClass = "key"
	RedactIdempotency    RedactionClass = "idempotency_token"
	RedactPrompt         RedactionClass = "prompt"
	RedactToolArgument   RedactionClass = "tool_argument"
	RedactResponse       RedactionClass = "response"
	RedactStreamFragment RedactionClass = "stream_fragment"
)

// RedactionRules returns every prohibited class, one marker per clause of the
// contract, so verification checks each rule rather than a sample.
func RedactionRules() []RedactionClass {
	return []RedactionClass{
		RedactErrorText,
		RedactURL,
		RedactHeader,
		RedactKey,
		RedactIdempotency,
		RedactPrompt,
		RedactToolArgument,
		RedactResponse,
		RedactStreamFragment,
	}
}
