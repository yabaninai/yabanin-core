# Defense screening preset

The `defense_itar` library preset contains model-list and keyword-screening
helpers. Its name does not establish ITAR authorization, export-control
classification, approved suppliers, or verified sovereign infrastructure.
Its administrative handler name is `defense`.

## Library behavior

The Apache-2.0 asset `packs/verticals/defense_itar.json` defines the defaults,
checks, screening terms, and report format. `Evaluate` checks the model region
against the jurisdiction allowlist (if nonempty), then records a violation for
each exact blacklist match. It does not check model family or pool membership.
Call-specific residency rules replace the instance rules for that evaluation.

`Transform` checks exact model names against an in-memory pool shared by all
organizations using the same pack instance. **An empty pool permits all models
at this membership check.** Populate and verify the intended pool and evaluate
residency independently.

After the membership check, `Transform` looks for case-insensitive substrings
in the prompt, not the system prompt. Each configured term counts once. Hits
add `itar_screened` and `flagged_terms` metadata without changing the prompt or
model, denying the request, or waiting for review. `ScreenPrompt` returns findings
in the file's term order. Keyword absence does not establish that data is
uncontrolled.

The report contains the instance's pool size, not an independently verified
history of screened requests. Both report modes return the same fields and
interpolate arguments without JSON escaping, so arbitrary argument strings can
produce invalid JSON. Model metadata and a signed routing record do not
independently prove where a provider processed data.

## Loading a verified profile

`New()` loads the shipped file from `packs/verticals` beside the executable,
or from the absolute directory in `YABANIN_VERTICAL_ASSETS`. `Load("", "")`
does the same with an explicit load error. Use `Load(dir, digest)` for an
approved revision in another absolute directory. `Digest()` identifies the
verified bytes. Missing or altered files do not activate fallback rules.
After restoring a file, construct a new instance; existing instances retain
the result of their first load.

The program host limits the pool to 1,024 entries and each model key to
512 bytes. Pool mutators cannot return errors through their existing Go
signatures. A rejected pool update makes subsequent membership checks and
transforms deny on that instance; create a new instance and rebuild the pool
with valid entries. The host also limits the combined prompt, system prompt,
model, and organization ID to 1 MiB for `Transform`. `ScreenPrompt` returns nil
when the host cannot screen the input; that is not a clearance decision.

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
