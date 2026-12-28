# Runtime Signals and Episode Detectors

Runtime signals are **bounded, per-replica, advisory observations** produced while serving traffic: episode
detectors (agent-loop repetition, context inflation, provider concentration), retry and recursion pressure,
and other short-lived runtime facts about a replica's own traffic.

**Status: standalone shadow store and agent-loop detector; no request-path integration.** The reading
base for the historical `path:line` anchors below is commit `af1e8e6f8b08ee75752d3d4615c96194388b73e4`.
Sections 2 and 3 describe that base; §4 specifies what a wired implementation owes.
**Status: standalone shadow package; no request-path integration.** The reading base for the historical
`path:line` anchors below is commit `af1e8e6f8b08ee75752d3d4615c96194388b73e4`. Sections 2 and 3 describe that
base; §4 specifies what a wired implementation owes.

## Standalone shadow package

`pkg/runtimesignal` accepts Go records only. The pure `Step` maps up to 16 findings
to observations, or returns a typed reason without emitting any if validation fails. Each record carries
the replica, kind, raw action, producer timestamp, and optional logical request, organization, session,
agent and task identifiers. Identifiers are opaque ASCII tokens of at most 128 bytes; raw actions are
limited to 64 bytes. Replay identity is `(replica, kind, logical request key, raw action)`; a missing
request key disables coalescing. The package does not mint or infer gateway request keys.

Each store has a fresh replica ID, a fixed overall capacity (1–4096 observations), a fixed per-kind limit
no larger than that capacity, and a positive TTL. The store clock governs retention from insertion through
the exact expiry instant. Duplicates do not refresh TTL. Capacity overflow refuses the incoming observation
before insertion; it does not evict live observations. The snapshot reports stored, expired and capacity-drop
counts and the last capacity-drop time. Fresh coverage means **no signals observed**, not zero request
activity; loss or expiry makes coverage partial. Malformed submissions return typed errors separately.
The stricter retained action wins in the advisory view, with the first retained spelling on a rank tie.
No gateway, pipeline registry, durable admission, routing or billing behavior is changed.

These contracts are pinned by `pkg/runtimesignal/shadow_contract_test.go` and
`pkg/gateway/runtimesignal_shadow_test.go`. The package tests verify that resubmitting one logical request's
event keeps a single retained observation per replica whose timestamps a replay never refreshes, that distinct
request keys stay distinct, that capacity overflow refuses before insertion in a deterministic order (a replay
of a retained key loses nothing; a replay of an already-dropped key is counted as lost again) and leaves two
runs' snapshots identical apart from the random replica ID, that a new store reports **no signals observed**
under a fresh identity and refuses late traffic carrying the crashed replica's identity without counting a
loss, and that loop, concentration and retry-pressure findings for one request are all retained, one per kind.
The gateway tests send one logical request three times through the real chat pipeline (a primary that always
answers `503`, a fallback hop that streams the fixture, retries, access and budget checks, durable accounting
and the event stream) while a test-side producer maps the published events to signals. They verify that a full
store and emitting detectors, including a retained `deny`, leave the client's status line, headers and body,
the routing, the access and budget checks, the accounting records and the published events identical to a run
without any store, that overflow never evicts a live observation, and that each replica retains one `agent_loop`
and one `provider_concentration` observation for the request, each stamped at its first emitting retry and not
replaced by a later retry's evidence.

### Agent-loop detector

`DetectAgentLoop` is a pure built-in detector for a complete, arrival-ordered `LoopStream` from one
logical request or agent episode. The producer supplies a replica-unique `RequestKey` stable across
replays, and one record per step attempt: a nonempty opaque identity (at most 128 ASCII bytes, using
`A–Z`, `a–z`, `0–9`, `.`, `_`, `:`, or `-`), a timestamp, and an outcome class (`succeeded`, `failed`,
or `canceled`). For example, the producer can supply a stable identity for a tool plus its argument
digest; this detector does not normalize or ingest raw arguments. All three outcome classes count alike.

The threshold is **2–256 attempts**, the window **1 ms–5 min**, and the allowed backward timestamp
skew **0–min(window, 1 s)**, all inclusive. The detector compares event timestamps (not the store
clock) to the latest timestamp seen so far, then evaluates accepted events in timestamp order without
modifying the input. It computes the peak count for any **one** byte-identical step identity within
an inclusive rolling window anywhere in the stream. Attempts need not be consecutive. A count at or
above the threshold produces exactly one advisory `agent_loop` finding with action `flag`, reason
`LoopThresholdReached`, and the peak count, threshold, and window. No step identity is carried in the finding.

A complete stream below threshold returns `LoopBelowThreshold` with no finding. An empty or truncated
stream, more than 256 steps, a missing request key, a missing or invalid step identity, a missing
timestamp, an unsupported outcome class, or an event behind the latest timestamp by more than the
configured tolerance returns a distinct abstention reason and no finding. Invalid configuration or
malformed signal metadata returns a validation error instead.

The returned event can go through `Step` or `Store.Observe`. The store retains the first live
observation for `(replica, agent_loop, request key, flag)`, so submitting the same stream again does
not increase the retained count or refresh the observation's TTL. The detector does not deduplicate
steps within a stream; the producer must not include transparent retries as separate attempts.
### Context inflation

`ContextInflationDetector` takes positive per-step token estimates (`uint32`), never request content.
Supply one replica's steps for a single logical session (session ID and, when available, organization ID).
The detector evaluates the newest configured number of steps (2–4096). It emits one `context_inflation`
flag only if every estimate in that window increases and the last estimate divided by the first is at
least the configured finite ratio (>1). Evidence reports both estimates, the step count and the ratio.

The input is read-only and bounded to 4096 events. Sequences must be positive and contiguous throughout
the supplied input. Duplicate or reversed sequences, gaps, reported truncation, invalid input and too few
steps produce named abstentions, not a below-threshold result. Intentionally sliding past older events
does not count as truncation. The detector retains no state; callers can pass its `Finding` to `Step`
with their own metadata. Neither `Step` nor the store persists the detector's accompanying measurements.

### Provider concentration

`ProviderConcentrationDetector` counts dispatches in the newest `WindowSize` events (1–4096), or all
available events if fewer are supplied, provided the denominator reaches `MinSamples` (1–`WindowSize`).
It emits one `provider_concentration` flag when the top label's count divided by that denominator reaches
the configured share (greater than zero and at most one). It counts by provider by default; `GroupByModel` counts by
provider/model pair. Labels are case-sensitive registry names, at most 128 bytes, using ASCII letters,
digits or `._:/@-`. The model may be omitted only in provider-only mode. Evidence reports the top label,
its count, the denominator and the share. Ties go to the bytewise smallest provider, then model.

Callers supply one replica's dispatches for one scope, such as an organization/key pair. The same
bounded-input, sequence and abstention rules apply as for context inflation, with `MinSamples` as the
minimum input size. The detector retains no window between calls and does not choose routes. To start
a new window, supply only dispatches from the new window; there is no automatic rotation detection.

## 1. The contract (proposal)

1. **Bounded per-replica state.** A replica's signal observations live in an in-memory store with a hard
   capacity bound and a TTL per observation. Capacity is one ceiling for the whole replica, shared by the
   store's per-source structures, and it is checked **before** an observation is stored: a full store
   attempts no insertion at the storage boundary, and an observation beyond capacity is refused, counted
   in a visible drop counter, and never a silent gap. State dies with the replica: a restart begins with
   fresh state under a fresh replica identity, and a crashed replica's identity is never reused by its
   replacement. Signals are never shared durable state: losing them costs observability, never
   correctness.
2. **Fixed action rank.** Every signal carries one raw action value; `deny`, `throttle`, `mask`, `flag`
   and `allow` are the recognized actions, composed most-restrictive-wins on the scale
   `deny > throttle > mask > flag > allow`. Every level except `throttle` exists today (§2); `throttle`
   does not (§3). The rank numbers are frozen, most severe first: `deny` 4, `throttle` 3, `mask` 2, `flag` 1,
   `allow` 0; an unknown value is 4. `pkg/runtimesignal.Action.Rank` pins the scale, and the store's
   composition is most-restrictive-wins with the first retained spelling on a tie, so `throttle`
   suppresses `mask`, `flag` and `allow`, is suppressed only by `deny`, and never suppresses `deny`.
   **Excluded spellings.** An action value matches byte for byte: lowercase, no surrounding whitespace, no
   synonyms. That is how the existing rank behaves (`pkg/pipeline/pipeline.go:152-165`): `Allow`, `FLAG`,
   `" deny"`, `block`, `redact`, `warn`, `pause` and an empty or missing action are unknown and rank as
    **deny**. A producer can never loosen a composed verdict and a misspelled lighter action is not honored.
    For the signal store the unknown value is kept and ranked, never rejected;
    the existing pipeline instead replaces it with `deny` in the composed verdict
    (`pkg/pipeline/pipeline.go:177-185`). `throttle` must follow the same rule: `Throttle`, `THROTTLE`,
    `throttled`, `rate_limit` and `delay` rank as deny. `throttle` is a delay-and-retry outcome, not a block:
    when it is explicitly enforced, the client sees `429` with `Retry-After` and the pause is TTL-bounded so
    it expires on its own (response-shape precedent: `pkg/gateway/tokenbudget.go:218-223`). The enforced
    `Retry-After` is part of this frozen contract (`pkg/runtimesignal.RetryAfterSeconds`): it is computed
    computed from the configured pause; sub-second pauses and sub-second remainders round up so the client
    never retries before the pause ends; a pause above `MaxRetryAfterSeconds` (60) reports 60, so the client
    is re-throttled until the pause expires; the floor `MinRetryAfterSeconds` is 1; and a non-positive
    pause is malformed configuration that reports 60, never weakening the throttle to an immediate retry.
    The enforcement path that consumes this value must still reject or log a malformed pause.
3. **Shadow by default.** New signal sources start in shadow mode: findings are recorded for observability
   and never change the request outcome. Here *shadow* is the `shadow` setting of the policy kill-switch
   (`pkg/gateway/gateway_policy.go:110`, resolved at `:156-157`), the same posture as budget reservations
   (`pkg/budget/admission.go:13-16`), not the shadow routing in [Shadow Mode](shadow-mode.md).
4. **Advisory/durable separation.** A runtime signal of this contract never refuses or delays a request
   by itself: **a deny or throttle effect it proposed requires a durable admission decision (budget
   reservations in enforce mode) or explicit policy enforcement**. A signal may inform those decisions.
   An explicitly armed configured gate may also refuse or delay a request; it is not a signal. The
   history admission gate is such a configured gate, not a durable admission decision: it
   is armed by deployment configuration and is off by default (`pkg/config/config.go:250-262`), and it
   decides on a heartbeat signal in Redis that expires after 15 s
   (`services/loggerd/consumer/history_signal.go:40-44`) plus a stream-depth probe only when a depth
   bound is configured (`pkg/budget/admission_history.go:365-373`), not on a durable admission decision.
   That heartbeat reports the health of durable history; it is not a runtime signal of this contract.
   A shadow hit must never mask a durable refusal: ephemeral signal state cannot override a durable
   budget denial.
5. **Independent observability.** The signal store exposes a read-only view (replica identity, action,
   rank, TTL, expiry, retained and drop counts) that an external oracle compares against the request
   outcome, the durable admission records, and the upstream recipient calls. A test takes its expected
   values from this page, never from the rank function of the implementation under test.

## 2. What exists today

Each row was read at the reading base. "Where" cites the line that proves it.

| Mechanism | Verified behavior | Where |
| --- | --- | --- |
| Action rank, most-restrictive-wins, unknown → deny | Four levels `deny > mask > flag > allow`. `Rank` gives any other value the deny rank; `Max` normalizes an unknown value to `deny`. No `throttle`. | `pkg/pipeline/pipeline.go:141-147` (constants), `:152-165` (`Rank`), `:167-185` (`Max`, `normalized`); `pkg/pipeline/pipeline_test.go:12-17` pins the numbers and unknown → deny, while `:26-38` orders by `Rank()` itself and is no oracle for the numbers |
| Finding contract, detector failure | A finding carries step, category, severity and action. A failing step denies by default in an enforce-mode policy; with `fail_open+flag` it records a synthetic `step_error` flag and the request continues. | `pkg/pipeline/pipeline.go:187-206`; `pkg/pipeline/engine.go:92-96`, `:272-290`, `:129` (the shadow test), `:156-162` (`ShadowVerdict` recorded, verdict restored), `:165` (a policy that is not shadow composes the verdict); test `pkg/pipeline/engine_test.go:241` |
| Shadow never mutates, never denies | Shadow policies change neither the payload nor the composed verdict; the would-have verdict is kept separately in `ShadowVerdict`. | `pkg/pipeline/engine.go:129-131` (clone for a shadow policy), `:156-162` (`ShadowVerdict` recorded, verdict restored); tests `pkg/pipeline/engine_test.go:428`, `:493` |
| Mode switch, off/shadow/enforce | Policy kill-switch `YABANIN_POLICY_MODE` defaults to `off`; an unknown value resolves to `off` and returns a note that startup must treat as invalid input. Budget reservations honor only the exact values `shadow` and `enforce`; the per-organization mode is root-only and clamped by the deployment gate. | `pkg/gateway/gateway_policy.go:106-112`, `:146-163`; `pkg/budget/admission.go:35-58`, `:76-84`; `services/admin/handlers/org_settings_handlers.go:31`, `:67`; [policy pipeline](pipeline.md) §2 |
| Durable admission: budget reservations | `Plan` runs after route and policy, before the cache lookup. In enforce mode an unfundable bound is returned as a denial; in shadow mode it is only recorded. An exhausted wallet answers `402 insufficient_credits`. | `pkg/budget/admission.go:8-11`, `:682-755`; `pkg/gateway/reservation_gate.go:90-94` |
| History admission, decided on a heartbeat signal | Request-history backpressure: the log consumer publishes a Redis signal with a 15 s TTL; the gateway consults it and, only when a depth bound is configured, a stream-depth probe before the reservations modes. Default off. When armed and the probe reports an outage or cannot verify health, `history_mode` `""` or `reject` refuses with `503 history_unavailable`, while `allow_loss` passes the history leg with the loss recorded; when the probe reports health, both pass the history leg. Any other `history_mode` value fails startup, and arming history admission without Redis, without an event stream or with a negative depth bound also fails startup. Passing the history leg does not by itself admit the request: the money leg then decides. | `services/loggerd/consumer/history_signal.go:44`; `pkg/gateway/gateway.go:783`, `:857-869`; `pkg/config/config.go:250-278`, `:565-569`; `pkg/gateway/history_admission.go:53-61` (the armed build's error without Redis, without an event stream or with a negative depth bound, which the gateway build returns at `pkg/gateway/gateway.go:783-786`); `pkg/gateway/reservation_gate.go:81-83`; `pkg/budget/admission.go:693-696` (the history leg runs before the rest of `Plan`); `pkg/budget/admission_history.go:194-215` (admit on health; refuse on outage unless `allow_loss`), `:365-373` (the depth check runs only above a bound of 0); [history admission runbook](runbooks/history-admission.md) |
| Bounded per-replica state (precedents) | Task and session token budgets: in-memory, TTL, at 10000 entries per scope the oldest half is evicted without a counter; an exceeded budget answers `429` with `Retry-After`. Agent workload ledger: in-memory, keys bounded by TTL sweep and oldest-half eviction. Fair admission: opt-in per-replica queue. | `pkg/gateway/tokenbudget.go:14-18`, `:87-97`, `:164-190`, `:218-223`; `pkg/budget/agent_workload.go:119-132`; `pkg/gateway/gateway.go:888-905` |
| Per-replica identity for the reservation store | `hostname-pid-nanos`: the hostname (fallback `gateway`), the process ID and the clock's Unix nanoseconds, read when the admission controller is constructed. The comment names the identity as unique per boot; that is its intent, and these lines check nothing for a collision. | `pkg/gateway/gateway.go:1521-1530`, `:797-798`, `:862` |
| Durable decision record | The event's `Policy` field carries the policy decision array, and its findings carry step identifiers, categories, severities and actions, not payload content; no field of the event carries runtime signals. | `pkg/eventpublisher/publisher.go:176-200`; `pkg/gateway/gateway_policy.go:1001-1006`, `:1244-1248` |

## 3. Not bound at the reading base

Residual: no source at the reading base provides it.
- **`throttle` action.** The pipeline vocabulary stops at `allow` (`pkg/pipeline/pipeline.go:142-147`);
  the numbers 3 to 0 leave no integer between `deny` and `mask`, `Max` never returns a value outside
  that vocabulary and the shadow-verdict comment restates the four levels
  (`pkg/pipeline/pipeline.go:149-150`, `:167-169`, `:260-262`), and so does the durable decision record
  (`pkg/eventpublisher/publisher.go:180-184`). The level therefore renumbers the scale and extends a
  reader-facing vocabulary.
- **Signal store, producer and read-only view.** No symbol exists; the precedents in §2 store counts and
  spend, never an action with a TTL and a drop count.
- **Episode detectors.** `Registry()` lists 21 builtin steps and none detects agent-loop repetition, context
  inflation or provider concentration (`pkg/pipeline/builtins/registry.go:35-59`); `pkg/agentloop` only
  defines the loop extension seam (`pkg/agentloop/spi.go:1-10`).
- **Surfaces and oracle.** No API route and no dashboard page under `web/dashboard/src/pages/` exposes
  signals; no test in the pipeline domain asserts a five-level rank (the signal package's own tests pin
  its frozen scale).

Undetermined, and what would settle it:
- **Submission encoding.** No wire format exists. JSON, if chosen, must reject a document with a duplicate
  member: a later duplicate string `action` member can overwrite the earlier action
  (`pkg/license/module_entitlement_boundary_test.go:175-185` pins the last-key-wins decode rule for a
  duplicate member). Settled by the store's implementation.
- **Mode-knob spelling.** The kill-switch folds case and trims (`pkg/gateway/gateway_policy.go:151`);
  reservations match exactly (`pkg/budget/admission.go:49-57`). Settled by the store's implementation
  naming the resolver it reuses.
- **Request key.** `RequestMeta` is a routing identity (`pkg/pipeline/pipeline.go:80-90`, `:102`), not a
  per-request key. The key for a request and for its retries is not decided yet; §4 under *The request
  key is an open decision* lists what it must satisfy.
- **Enforced `throttle` magnitudes, first surface, mirrored copies.** The rank scale and the
  `Retry-After` bounds are frozen (§1.2). Still undetermined, each needing a product decision: which
  pause magnitudes a policy may configure within the frozen bounds, the first consumer (API, dashboard
  or both) and whether any copy leaves the replica.

## 4. Requirements for an implementation (proposals)

- **Storage**: a bounded map or ring per signal source under one replica-wide ceiling, capacity checked
  before insertion so that a full store attempts no insertion at the storage boundary, TTL sweep on the
  store's own clock (own-clock precedent: `pkg/gateway/tokenbudget.go:83`), a visible drop count kept
  with the store's state, 0 on a fresh store. An observation is retained up to and including the instant
  it has aged exactly the TTL and is expired strictly after it, the comparison both precedents use
  (`pkg/gateway/tokenbudget.go:136`, `pkg/budget/agent_workload.go:293`), which frees its place under
  the ceiling. Follow the token budgets (`pkg/gateway/tokenbudget.go:14-18`):
  losing the state must never affect correctness, only accounting fidelity.
- **Detectors**: agent-loop repetition, context inflation and provider concentration are proposed as
  pipeline builtin steps in `Registry()` (`pkg/pipeline/builtins/registry.go:35`), not as new enforcement
  surfaces; they emit findings through `Finding` (`pkg/pipeline/pipeline.go:187-206`). A step instance
  carries no per-request state, because `Run` may be invoked concurrently (`pkg/pipeline/step.go:19-21`).
  Detector failure is a synthetic flag, never a silent pass and never a request failure: declare
  `fail_open+flag` on the step (`pkg/pipeline/engine.go:276-284`).
- **Enforcement**: a deny or throttle effect that a signal proposed here has on a live request requires
  the policy pipeline in enforce mode or a durable admission decision; signals alone never block. The
  rule binds these signals only, not §1.4's explicitly armed configured gates. Such gates include: history
  admission, when armed and its probe reports an outage or cannot verify health, `history_mode` `""` or
  `reject` answers `503 history_unavailable`, while `allow_loss` passes the history leg with the loss
  recorded (`pkg/budget/admission.go:693-695`; `pkg/budget/admission_history.go:194-215`;
  `pkg/config/config.go:565-569`; `pkg/gateway/reservation_gate.go:81-83`), and the
  per-replica token budgets and workload cap, which configuration arms
  (`pkg/gateway/gateway.go:951-952`; `pkg/gateway/admission.go:540`, `:548-552`;
  `pkg/budget/agent_workload.go:186-188`) and which answer `429` as the refusal response of an exceeded
  budget or a full ledger (`pkg/gateway/admission.go:345`, `:348-350`, `:423-429`;
  `pkg/budget/agent_workload.go:193-203`; `pkg/gateway/tokenbudget.go:218-223`).
- **Observation identity.** A duplicate submission is refused: the stored copy is left unchanged and
  neither the retained count nor the drop counter moves, because nothing is lost. *The same observation*
  is a second submission whose identity equals a stored observation's: the same signal source, the same
  request and the same action. A stricter action for a request already observed is a new observation,
  never a duplicate: dropping it would keep the view on the lighter action (§1.2) and lose it without a
  count, the silent gap of §1.1. Of several retained observations of one source and request the view
  reports the most restrictive action; the store's implementation names which of two equal spellings the
  view reports.
- **The request key is an open decision.** No source at the reading base provides a key that is unique
  per logical request and stable across its phases and retries. What exists (for retries, see the
  server-minted invocation identity bullet):
  - `Payload.Meta` is a nullable pointer (`pkg/pipeline/pipeline.go:102`, `:80-90`) to the request's
    *routing* identity: organization, API key, model, provider and optional labels and tags. The gateway
    fills it for the request phase at its policy call (`pkg/gateway/gateway_policy.go:1415-1427`, `:1518`)
    and for the live stream stage from a shim carrying only the team and key headers, with the final
    model and provider (`pkg/gateway/stream.go:966-971`, `:982`). Two different requests can share every
    field; that one request yields equal metadata at both phases is not shown by these lines.
  - `X-Request-ID` is a correlation value, not an idempotency key: a new client request may reuse it
    (`docs/runbooks/history-admission.md:103-105`; `pkg/requestid/requestid.go:56-61`).
  - Session, agent and task identity reach the admission choke point
    (`pkg/gateway/admission.go:178-191`, `:283-293`) and the durable event
    (`pkg/eventpublisher/publisher.go:23-31`, `:96-110`), not `RequestMeta`. Carrying them to the
    payload is an additive, optional change; it is proposed here, not bound.
  - A server-minted invocation identity: the admission core builds `out.Invocation` from a fresh UUID
    before any guard runs (`pkg/gateway/admission.go:150-151`, `:189-191`;
    `pkg/gateway/invocation.go:161-180`). That holder is minted at the shared admission choke point;
    the premium-comparison, judge, shadow and agent-hop dispatches each mint a holder for their own
    paid dispatch (`pkg/gateway/chat.go:1721`, `:1735`; `pkg/gateway/gateway_shadow.go:115`,
    `pkg/gateway/gateway_shadow.go:140-141`; `pkg/gateway/agent_hop_budget.go:201`). For completion events with a holder, the durable
    event carries that holder's identity as `InvocationID` (`pkg/eventpublisher/publisher.go:25`;
    stamped at `pkg/gateway/invocation.go:656-661`, which returns without stamping when the context
    has no holder). After a failed admission commit, that holder can never grant a dispatch, and only
    a fresh client invocation, with a newly minted identity, may retry
    (`pkg/gateway/invocation.go:265-270`). Not a field of `RequestMeta`
    (`pkg/pipeline/pipeline.go:83-90`), the identity does not by itself give a key that survives a
    client retry, and the additional holders mean it is not one per logical request either.
  - **Not decided yet.** Which design gives the store a key that is the same across the request,
    stream-prefix, stream-final and retry phases of one request and distinct for two requests on one
    route, and which session, agent and task identity a builtin step receives.
  - A payload with a nil `Meta` carries no request identity: its observations are never duplicates, and
    each is stored under the capacity check of §1.1.
- **Runtime binding, once a key and read surface are chosen.** Proposed checks, none built at the
  reading base: observations of one logical request carry the same key across its real request,
  stream-prefix, stream-final and retry paths; two independent requests on one route keep distinct
  keys; two replicas hold separate state; and controls that lose Redis, deliver requests out of order,
  apply load and time the `throttle` pause. The replay controls in the fault table resubmit an
  observation to the store directly and are not evidence about a client retry through the gateway.
- **Faults**: each case below has a named test that reads an observable the implementation computes and
  compares it with the expected value taken from this page, never from the implementation (§1.5), and
  runs a control known to produce the other reading. A test that cannot tell the two apart proves
  nothing. Rank values in the table are the frozen numbers of §1.2.

| Case | Observable (expected value) | Control that reaches it |
| --- | --- | --- |
| Unknown action ranks as deny | the raw action the view reports as retained and then its rank, for action `pause` (retained `pause`, 4), then for `Throttle`, `THROTTLE`, `throttled`, `rate_limit` and `delay` (each retained as submitted, 4 each) | an observation with the exact spelling `allow` reads 0 and one with the exact spelling `throttle` reads 3; a store that rewrites every unknown spelling to `deny` fails, because the view reports `deny` as retained instead of the submitted spelling; in a build without the store the `allow` control fails, because the view reads nothing. With the frozen scale, submit each canonical action alone in a fresh store and assert the literal pairs (`deny`, 4), (`throttle`, 3), (`mask`, 2), (`flag`, 1), (`allow`, 0). In separate empty stores at capacity at least 2, submit each pair of distinct canonical actions for the same source and request in both arrival orders. The view must retain two observations and report the stricter action from the literal order `deny > throttle > mask > flag > allow`, not from the implementation's rank or comparison helper. Also check the other excluded spellings in §1.2 as raw inputs below capacity. If the scale is changed, update the literal expectations before implementation. |
| Enforced throttle `Retry-After` | the `Retry-After` header value in seconds of the enforced `429`, for configured pauses of 250 ms (`1`), 30 s (`30`), 30 s 500 ms (`31`), 60 s (`60`) and 90 s (`60`), and for a malformed non-positive pause (`60`) | a constant header that ignores the configured pause fails (a 250 ms pause would read `60`); a value below the pause's whole-second ceiling fails, because 30 s 500 ms reading `30` lets the client retry before the pause ends; a value above 60 for a 90 s pause fails the frozen clamp; and a malformed pause reading `1` fails, because it weakens the throttle to an immediate retry |
| Shadow cannot mask a durable refusal | Send an uncached, authenticated chat request with deployment and organization reservations in enforce mode and one fully priced route. Seed a real wallet with balance above its credit floor but positive free capacity below the independently calculated request bound. Use a fresh fixture so no prior capacity probe or refusal is cached. The request's pre-upstream shadow detector must record `allow`. Require the wallet capacity refusal in `Plan`, before any cache lookup or `Reserve` call, using an independent boundary witness. Require HTTP `402`, `error.type` equal to `insufficient_credits` and no `error.code`. The recipient sees 0 calls; read 0 paid starts and 0 usage debits for this attempt from the durable stores. | Repeat the same request on a fresh equivalent fixture with wallet free capacity above the bound. Require HTTP `200`, 1 recipient call, 1 paid start and, within the fixture's settlement deadline, 1 usage debit with the amount independently derived from the fixture's known usage and resale rates (for example, 7 input tokens at 2 USD/M and 3 output tokens at 6 USD/M yield a debit of 32 micro-USD). Use distinct run IDs and read the same durable paths for both attempts. A middleware refusal, a reserve-time refusal, an always-refused request and a ledger reader that always returns zero must each fail their respective assertions. |
| Shadow finding does not alter an allowed request | Run an uncached, funded, buffered chat request against a controlled upstream that returns a fixed successful completion. Match a pre-upstream shadow policy with a mutator that replaces a synthetic canary and a following test detector that records `deny` only when it sees the replacement. Read that detector's `deny` observation for this request to prove the rewrite ran on the shadow copy. Require HTTP `200` and the fixture's expected client completion, and exactly 1 call to the fixture destination with the original canary in the recipient payload. | With the whole test policy disabled, the otherwise identical uncached fixture returns the same HTTP `200` and expected client completion and sends 1 identical payload to the same destination. With the matching policy and detector in enforce-mode pre-upstream evaluation, it instead returns HTTP `400` with `error.code=content_policy_violation` and 0 recipient calls (`pkg/gateway/gateway_policy.go:217`, `:1518-1532`). A shadow run that changes the client completion or forwards the rewritten canary fails even if its recipient-call count is 1. |
| Capacity overflow | Set capacity to 4, freeze the store clock and start empty. Submit distinct observations #1–#5 from A, B, A, A, A. Require that #1–#4 are admitted and #5 is refused, with `(retained, drops, insertion attempts)` equal to `(4, 0, 4)` after #4 and `(4, 1, 4)` after #5. Submit ten more distinct observations alternating B and A; all are refused, the tuple is `(4, 11, 4)`, and the view contains exactly #1–#4. Count insertion attempts at the actual storage boundary, not from the view. | From separate fresh stores, A alone and B alone each reach `(4, 0, 4)` on four submissions. Repeat at capacity 1 with A then B, expecting `(1, 1, 1)` and only A's observation. At capacity 4 a truncating live-share store refuses #4, a first-seen-share store admits #5, and independent per-source ceilings admit #5. Neither missing drop accounting nor insert-then-rollback gives the expected tuples. |
| Duplicate submission | In a fresh store, submit the observation at time 0 with TTL 1 second and replay it at 250 ms. Read `(retained, drops)=(1, 0)` and the original expiry of 1 second before and after replay; at 1,001 ms the retained count is 0. Separately, start empty for each order, with capacity at least 2 and the clock frozen. Submit `flag` then `deny`, and `deny` then `flag`, for one source and request; each order retains 2 with 0 drops, and the view reports `deny`. | Two observations from distinct requests raise the retained count by 2; a build that refreshes the expiry on the duplicate reads 1 at 1,001 ms, and a view that returns the last arrival reads `flag` in the reverse order; both fail. |
| Requests and sources stay distinct | In a fresh store, submit observations from two distinct logical requests at the same signal source with the same action and byte-equivalent routing metadata and `X-Request-ID`. Require `(retained, drops)=(2, 0)`; exactly replay the first observation and require `(2, 0)` again. In a separate fresh store, hold the request, action and metadata fixed and vary only the source; require `(2, 0)` and one observation under each source. | A build keyed on the routing identity alone retains 1, one keyed on the request ID retains 1, and one keyed without the source retains 1; all three fail. |
| Nil request metadata is neither one key nor discarded | two otherwise identical observations with a nil `Meta`, submitted below capacity (retained count 2, drop count 0) | In a separate fresh store with spare capacity, submit one observation with non-nil `Meta` and replay the exact same source, logical request and action; require `(1, 0)`. A build that keys every nil `Meta` alike retains 1, one that discards them retains 0, and both fail. |
| Replica restart | With the store clock held at one reading in the process before and the process after a real restart, at which the old observation has not expired: before stopping, read `(retained, drops)=(1, 1)` after one successful distinct submit and one overflow to a capacity-one store. Record the nonempty pre-restart identity. In the replacement, at the same clock reading, assert `(0, 0)` with a different nonempty identity before submitting a new distinct observation. Then require `(1, 0)`, the new observation present, the old one still absent, and the replacement identity unchanged. | Without restarting and at the same clock reading, the old observation remains present with `(1, 1)` and the old identity; the same new submission is refused and raises the drop count to 2. A store that reloads what was written before the restart fails; in a build without the store this control fails, because the view reads nothing. |
| Detector failure | verdict and findings for a detector step declared `fail_open+flag` that errors, in an enforce-mode policy (verdict `flag` when no other step contributes a stricter action, one `step_error` finding with action `flag`, the following step still runs) | the same failing step under the default `fail_closed` in that enforce-mode policy denies (verdict `deny`) |
| TTL expiry | Set capacity to 2 and TTL to 1 second. Admit distinct A at time 0 and B at 1 ms. At exactly 1 second verify A and B are live and submit C, which is refused without an insertion attempt (`retained=2`, `drops=1`, `attempts=2`). Advance to 1 second plus 1 ns and, without an intervening view read, submit distinct D. It is admitted; the view contains only B and D (`retained=2`, `drops=1`, `attempts=3`). After both reach strictly beyond their TTL, the retained count is 0. | The exact-TTL refusal in the same full fixture fails if the store expires on `>=`; a store that only hides expired entries from reads or never frees admission slots refuses D, and a missing store cannot admit A or B. |

The durable-refusal row uses insufficient wallet capacity for the bound deliberately: among denials that wrap
`ErrInsufficientCapacity`, `ScopeWallet` is the only scope that answers `402 insufficient_credits`; every
other scope answers `429` (`pkg/gateway/reservation_gate.go:90-107`).
That row arms real enforce-mode reservations: the refusal it asserts is the capacity pre-check, which runs
before any reservation is written (`pkg/budget/admission.go:729-751`; `pkg/gateway/chat.go:144-171`), and a
paid start is the durable start recorded at the first paid dispatch (`pkg/gateway/invocation.go:5-12`).
