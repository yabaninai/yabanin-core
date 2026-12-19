# Finance review preset

The `finance_rbi` library preset contains model-list checks and sensitive-task
flags. It does not establish RBI compliance or provide a completed regulatory
approval system. Its administrative handler name is `finance`.

## Load the library preset

The Apache-2.0 policy lives in `packs/verticals/finance_rbi.json`,
a `vertical.profile.v1` asset with a version 1 program. `finance.New()` and
`finance.Load("", "")` read the shipped asset from `packs/verticals` beside the
executable, or from the absolute directory in `YABANIN_VERTICAL_ASSETS`. The
shipped SHA-256 is `a1030c0dc863cf4b3011dab2fee44d8612d7d49387d5d8b9ae9c1cf5fbd4ff72`.
Use `finance.Load(dir, digest)` for an explicitly pinned revision and an error
if verification fails. `Digest()` returns the loaded pin, or an empty string if
unavailable. Missing or invalid assets fail closed; after repairing an asset,
create a new instance. An existing verified instance does not reread the file.

## Policy and reporting

Evaluation checks the allowed jurisdictions, then the allowed model families,
then exact membership in the in-memory model list. A call-level rule override
replaces the residency settings but does not change the model list. The
blacklist is not consulted. **An empty model list allows every model** at the
membership check. The list is instance-wide, not scoped by organization.

For matching sensitive-task keywords, the transform adds
`regulatory_decision=true` and `requires_approval=true`, and records an
in-memory pending marker. It lowercases the prompt and system prompt joined
by one space, not the configured keywords. The uppercase `AML` literal
therefore does not match on its own. The transform returns the original model
and prompt without waiting for approval; a caller must implement any blocking
review workflow. The marker key is `req-` plus up to the first eight **bytes**
of the model name, so different models can share a marker.

The report counts those markers across the instance regardless of organization,
date range, or mode. It preserves the legacy unescaped organization and date
strings, which can produce malformed JSON. It does not query a persistent,
date-filtered audit log or provide an inspection-ready audit trail.

The program host caps each state collection at 1,024 entries, model-list
entries at 512 bytes, and the combined request text, model ID, and organization
ID at 1 MiB. An over-limit transform fails without updating metadata or pending
markers. If an allow-list addition exceeds a host limit, the instance denies
admission until replaced: the legacy `AddToAllowList` signature cannot return
an error.

## Integration status

These are library capabilities, not a complete activated administrative
workflow. `services/admin/handlers/vertical_handlers.go` currently acknowledges
enable/disable requests without persisting organization assignments and returns
an empty enabled-vertical list. An HTTP acknowledgement does not prove that
traffic is passing through this pack. The short handler name differs from
the pack identifier. No copy-and-paste activation recipe is offered here
because it would imply functionality the handler does not provide.

Before using the library in an integration, verify organization isolation,
configuration persistence, gateway invocation, denial behavior, restart
behavior, and report provenance. See [residency packs](../residency-packs.md),
[policy pipelines](../pipeline.md), and [lineage](../lineage.md) for their
separate implemented contracts and limitations.
