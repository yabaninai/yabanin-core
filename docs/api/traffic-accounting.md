# Traffic Accounting Contract

How traffic is counted: logical requests, attempts and terminal-stage
accounting, bound where the code was read: `GET /api/analytics/query`
(parameters: `docs/analytics.md`, "Query API") through the SQL builders in
`pkg/adminstore/analytics_query_sql.go` (raw and rollup sources) and the
rollup writer in `services/loggerd/consumer/rollup.go`. Surfaces other than
the analytics query API and the rollup writer (boards, explorer, cost
report) are not bound here; the cost report appears only in §1.4.

Reading base: the `path:line` anchors in §§1–3 were read at commit `af1e8e6f8b08`
on `main` and are exact only there. Section 1 describes that revision,
Section 2 its limits and Section 3 proposals, not shipped behavior.
Section 4 gives a worked example for the raw reader at
`10845803286f`. Short names: `stream.go`, `event_mapper.go`, `refusal.go`,
`rollup.go` are in `services/loggerd/consumer/`; `analytics_query_sql.go`,
`analytics_query.go`, `cost_analytics.go` in `pkg/adminstore/`.

## 1. What exists today

### 1.1 One terminal event, one row

`loggerd` routes each terminal event type to one writer
(`stream.go:719-740`); each binds one `request_logs` row through the shared
`INSERT` builder (`event_mapper.go:609-628`).

| Event | `status_code` stored | `model_used` | Anchors |
| --- | --- | --- | --- |
| `request.completed` | event status; 0 becomes 200 | as reported (chat and stream: the final model) | `stream.go:1384`, `:1398-1401`; `event_mapper.go:636-695`; `pkg/gateway/stream.go:1699`, `pkg/gateway/chat.go:1497` |
| `request.failed` | event status verbatim; 0 stays 0 | as reported | `stream.go:862`, `:1051-1054` |
| `request.budget_exceeded` | 429 | `''` | `stream.go:829-835`; `event_mapper.go:747-770` |
| `request.shadow_completed` | event status; 0 becomes 200 | as reported | `stream.go:1132-1134`; `event_mapper.go:703-742` |
| `request.invalid`, `status_code` positive | event status verbatim | `''` | `services/loggerd/consumer/refusal.go:40-57`, `:81`; `event_mapper.go:780-802` |
| `request.invalid`, `status_code` absent or not positive | no row is written | — | `refusal.go:42-48` |
| `request.invalid`, status stamped, `invocation_id` present | parked; no row is written | — | `refusal.go:49-55`; no producer emits it: none of the four sets `invocation_id` and `build()` only copies it (`pkg/gateway/events.go:311`) |
| any `request.*`, `invocation_id` present but malformed | parked before routing; no row is written | — | `stream.go:702-716` |
| `request.completed`, `request.failed`, `request.shadow_completed`, `invocation_id` present, admission binding refused | parked; no row or accounting write commits from this delivery | — | `stream.go:1044-1049`, `:1419-1424`, `:1145-1151`, `:1757-1822` |
| `request.budget_exceeded`, `invocation_id` present, admission of another org or voided | parked; no row or accounting write commits from this delivery | — | `stream.go:820-822`, `:786-787`, `:792-793` |

- Row unit. A row is one persisted terminal event, not a distinct client
  request. The judge path mints its own invocation for every admitted
  hop and enqueues at most one logical `request.completed` for
  publication per dispatched hop, carrying the parent's request ID and
  not marked as shadow (`pkg/gateway/agent_hop_budget.go:189-219`,
  `:609-632`); a hop that never dispatched enqueues nothing
  (`:208-213`), and a terminal-facts commit failure withholds the event
  (`:596-598`). That is not an at-most-one delivery guarantee: the
  publisher retries a failed attempt (`pkg/gateway/events.go:156-181`)
  and the stream append carries no caller-supplied ID
  (`pkg/eventpublisher/redis_publisher.go:254-260`), so publisher
  retries may redeliver it. The unique index that makes a redelivery
  insert no second row is on `invocation_id`, not on the request ID
  (`migrations/0028_request_invocations.up.sql:108-115`). One client
  request can therefore leave more than one row.
- `model_used` is stored as the producer reported it. The chat and stream
  producers of `request.completed` put the final model in the field
  (`pkg/gateway/stream.go:1699`, `pkg/gateway/chat.go:1497`); the MCP and
  A2A audit completions put synthetic labels, `mcp:<server>:<tool>` and
  `a2a:<target>` (`pkg/gateway/mcp_audit.go:47-76`,
  `pkg/gateway/a2a_audit.go:35-61`). A chat cache hit instead reports
  the model stored with the cache entry, or `cc.model` when the entry
  records none (`pkg/gateway/chat.go:1289-1292`, `:1341`).
- The admission binding parks an identity-bearing `request.failed`,
  `request.completed` or `request.shadow_completed` event when the
  invocation's admission belongs to another org (`stream.go:1797-1804`)
  or is voided (`:1806-1812`); when no admission is found and the event's
  plan would create a positive wallet intent (`:1765-1772`,
  `:1954-1964`); when no admission is found and the event is not a
  genuine free cache hit (`:1774`, `:1858-1869`) or the plan has a
  payable scope — a budget-area scope always, a wallet scope when its
  amount is positive (`:1774`, `:1834-1849`); when the bound
  admission has no terminal facts row (`:1889`) or one that diverges from
  the event (`:1905`, `:1914`); or when the schema has no
  `request_admissions` table (`:1743-1749`). The shadow event is bound
  with no plan (`:1149`). Events without `invocation_id` pass untouched
  (`:1758-1760`).
- Parked means that no row or accounting write commits from that
  delivery. It is not "before any write": each of the four handlers
  (failed, completed, shadow, budget) sets the Redis `msg:seen` marker
  with `SETNX`, which can survive the park (`stream.go:1595-1605`), then
  opens the delivery transaction and claims the inbox inside it
  (`:1616-1638`). The binding returns its error before the insert and the
  deferred rollback discards the claim and every other write of that
  transaction (`stream.go:804-814`, `:1392-1424`). A park is not a
  promise about the invocation: a recovery pass can deliver a stored
  terminal event without a stream message
  (`services/loggerd/consumer/admission_recovery.go:170-189`).
- An identity-bearing `request.budget_exceeded` event is bound before
  its row is built (`stream.go:818-823`): the delivery is parked when the
  admission belongs to another org (`:780-787`) or is voided
  (`:788-793`), and any error of the admission lookup, including a
  missing `request_admissions` table, is returned rather than bypassed
  (`:767-769`, `:1743-1751`). An unadmitted budget event is not parked:
  it clears its identity and records legacy-domain history, so its row
  is written (`:772-779`, `:829-835`). Budget refusals carry no
  gateway-minted invocation today (`:831-832`), so this binding is
  defensive.
- Retries and fallback hops in the instrumented chat and stream chain
  add no row: there they are counters on the one terminal event (§1.2).
  Reprocessing the same committed Redis stream entry adds no row: the
  durable inbox skips it. A fresh entry with the same persisted
  `invocation_id` also adds no row when the invocation guard applies.
  A fresh entry for a legacy terminal without `invocation_id` does not
  get that second guard; `request_id` is not a row uniqueness key.
- The gateway has four `request.invalid` producers. Only the unknown-model
  rejection stamps a status — a 404, and only under the rejecting
  unknown-model policy (`pkg/gateway/admission.go:231-251`). Policy denials
  (`pkg/gateway/gateway_policy.go:1702-1715`), tool-gate denials
  (`pkg/gateway/toolgate.go:1034-1045`) and chat validation
  (`pkg/gateway/chat.go:297-307`) stamp none, so those refusals are absent
  from every aggregate over `request_logs`.
- Budget and refusal rows store `duration_ms` as the literal 0
  (`event_mapper.go:756`, `:788`). `status_code` and `model_used` are
  `NOT NULL` (`migrations/0001_init.up.sql:1703`, `:1706`).
- A shadow result is an extra row with the same `request_id` and
  `ab_group = 'shadow'` (`event_mapper.go:716`, `:725`). The analytics
  query and the rollup writer exclude it: raw filter
  `analytics_query_sql.go:69`, label-key sample `:201`, rollup inserts
  `rollup.go:94`, `:112`, `:131`. That is a property of these queries,
  not of the table. The other readers of `request_logs` are not bound
  here; two that were read do not name `ab_group` at all: the quality
  comparison joins `evalgate_results` to `request_logs` on `request_id`
  under a time bound and an optional org filter
  (`pkg/adminstore/quality_compare.go:117-128`, `:156-165`, `:105-111`),
  and the canary evidence query filters by org, time and `rollout_id`
  (`pkg/adminstore/canarystore.go:637-643`).

### 1.2 Attempts are counters on the row, never rows

- `attempt_count` is the number of recorded candidate outcomes in the
  instrumented fallback chain: 1 means one candidate was tried, not
  necessarily the original primary or one upstream dispatch. The chain
  can reorder candidates for a provider hint and record a candidate that
  fails before contacting its provider. `retry_count` records the
  accumulated intra-model retries on that chain. Both are defined in
  `pkg/eventpublisher/publisher.go:156-159` and `:160-163`, and
  set by the gateway on completion (`pkg/gateway/stream.go:1719-1720`,
  `pkg/gateway/chat.go:1517-1518`) and on the `request.failed` events of
  those two paths (`pkg/gateway/stream.go:726-727`, `:1088-1089`,
  `:1608-1609`; `pkg/gateway/chat.go:871-872`, `:1866-1867`); the failed row
  uses the same projection (`services/loggerd/consumer/stream.go:1054`,
  `:972`), so a failed request that retried or fell back counts in
  `retried_requests` and `fallback_requests`.
- Binding (`event_mapper.go:681-682`, `:935-961`; the field parser
  `:892-927`). `attempt_count` binds only a positive integer: absent,
  zero, negative, of a wrong type, fractional, NaN, Inf or out of range
  binds NULL, so a stored `attempt_count` is never 0. `retry_count` binds
  a non-negative integer, and only when `attempt_count` bound: a recorded
  0 is the measured zero-retry outcome and stays 0. It binds NULL when
  `attempt_count` did not bind, or when `retry_count` itself is absent,
  negative, of a wrong type, fractional, NaN, Inf or out of range. No
  other producer sets them, so their completed and failed rows bind NULL.
- Both columns are nullable `integer` columns with defaults 1 and 0
  (`migrations/0001_init.up.sql:1734-1735`). The field parser accepts any
  int64 value (`event_mapper.go:892-927`), which is wider than the
  column: parser acceptance is not a guarantee of insertability, and
  what the database does with an out-of-range value was not read. The
  budget, refusal and shadow projections do not bind them, so those rows
  store the defaults.
- Unknown counters are absent from a request-list item
  (`pkg/adminstore/request_list.go:123-124`) and `null` in the request
  detail (`pkg/adminstore/request_detail.go:167-168`). Both are
  filterable as `attempts` and `retries` (`pkg/adminstore/yql.go:90-93`).
- No measure sums or averages the counters (`analytics_query_sql.go:21-40`,
  `:208-222`).

### 1.3 Measures over rows

| Metric | Raw source (`analytics_query_sql.go`) | Rollup source (same file) | Rollup writer (`rollup.go`) |
| --- | --- | --- | --- |
| `requests` | `COUNT(*)` (`:22`) | `SUM(ru.requests)` (`:209`) | `COUNT(*)` (`:64`) |
| `errors` | `status_code >= 400` (`:28`) | `SUM(ru.errors)` (`:215`) | `:71` |
| `retried_requests` | `COALESCE(retry_count, 0) > 0` (`:29`) | `:216` | `:72` |
| `fallback_requests` | `COALESCE(attempt_count, 1) > 1` (`:30`) | `:217` | `:73` |
| `error_rate` | errors / `NULLIF(requests, 0)` (`:31`) | `:218` | derived |
| `cost_usd` | `priced`, `cache_hit`, `legacy` only (`:26`) | `:213` | `:68` |
| `unpriced_requests` | `unknown_price`, `no_usage` (`:27`) | `:214` | `:69` |

- `requests`, `retried_requests` and `fallback_requests` count rows, never
  attempts; NULL counters match neither predicate. The unit is the
  eligible persisted non-shadow row (§1.1).
- `errors` counts every non-shadow row with `status_code >= 400`,
  whatever its stage: a failed row with an upstream 4xx/5xx, a budget row
  (429) and a stamped refusal with a status of 400 or more. A NULL ratio
  is returned as JSON `null`, never 0 (`analytics_query.go:591-592`).

### 1.4 Dimensions and provider

- `model`: an empty `model_used` renders as `(none)`
  (`analytics_query_sql.go:43` raw, `:225` rollup). Groups outside the
  top N render as `(other)` (`:141`, `:332`); the response then carries
  `truncated` (`analytics_query.go:462-464`).
- `status_class`: raw expression `analytics_query_sql.go:49`, rollup
  writer `rollup.go:62`; the rollup source returns the stored class
  (`analytics_query_sql.go:229`). Today: `2xx` below 300 (0 included),
  `3xx` below 400, `429`, `4xx` below 500, `5xx` otherwise — no `unknown`.
- Which source a query reads (eligibility, decided by the reader) comes
  from `analyticsSource` alone (`analytics_query_sql.go:243-285`): from
  the query and the built-in default label policy
  (`pkg/labels/policy.go:88-94`), never from the stored organization
  policy.
  - Ordinary hourly rollup: an empty filter, additive metrics and their
    derived ratios (`analytics_query_sql.go:208-222`), an `hour`, `day`,
    `week` or `month` granularity and dimensions drawn only from `model`,
    `endpoint`, `team`, `agent`, `status_class` and `cache`
    (`analytics_query_sql.go:243-259`, `:266-271`).
  - Label rollup: exactly one `label:<key>` dimension whose key is in the
    built-in default policy (`analytics_query_sql.go:260-265`,
    `:274-285`). A label combined with any other dimension reads
    `request_logs` (`:260`, `:266-270`), as does every other shape.
  - The JSON `source` field reports `raw` or `rollup` (`:233-238`).
- With the same empty-filter, metric and granularity requirements, exactly
  one `label:<key>` dimension on the built-in allowlist selects the label
  rollup. On refresh the writer expands labels on eligible rows and keeps
  only keys present on those rows and allowed by the stored `rollup_keys`
  array. If the table, org policy row or field is absent, it uses the built-in
  keys. A JSON `null` field is not the same as an absent field or an empty
  array and can fail the label write. If a stored array excludes a built-in
  key, the reader still selects rollup for that shape, but successfully
  rewritten buckets have no rows for that key. A key only in the stored
  array can be materialized if present on eligible rows, but queries for
  it read raw (`rollup.go:97-133`, `:175-191`; `pkg/labels/policy.go:29-40`,
  `:97-122`; `services/admin/handlers/label_policy.go:97-120`).
- A label answer also covers a different population: `jsonb_each_text`
  omits rows that lack the requested label, while the raw source groups
  them as `(none)` (`rollup.go:108`, `:127`;
  `analytics_query_sql.go:80-92`). The label source renders an empty
  stored value as `(none)` (`analytics_query_sql.go:298`) and has no
  group for a missing key.
- No provider dimension exists (`analytics_query_sql.go:42-51`,
  `:224-231`); `request_logs` has no provider column in the schema
  (`migrations/0001_init.up.sql:1698-1747`; the only later column added is
  `invocation_id`, `migrations/0028_request_invocations.up.sql:112`). The
  cost report reads a closed `BETWEEN` window (`cost_analytics.go:51`) and
  joins the current `models_registry` at query time (`:44-55`, `:166-174`),
  so refiling a model changes historical attribution.

### 1.5 Window, inclusion and refusals

- Raw source: `org_id` scope, `created_at >= from AND created_at < to`
  (`analytics_query_sql.go:69`); half-open, so a row created exactly at
  `to` is excluded. `compare=previous` reads `[from − span, from)`
  (`analytics_query.go:441-447`). The bounds are instants parsed from
  RFC3339 (`analytics_query.go:141-151`).
- Inclusion is separate from bucketing: for a query the parser accepts,
  `tz` feeds the bucket expression (omitted: the organization's zone,
  else UTC, `analytics_query.go:202-208`), so it can change the bucket
  a row is counted in and the bucket value returned, never which rows are
  included (`analytics_query_sql.go:14`, `:206`). `tz` also sets the zone
  of the echoed bounds and bucket values (`analytics_query.go:475-476`,
  `:557`) and is an input to the monthly bucket count behind the point
  limit (`:245-247`, `:289-307`). Inside the range caps (`:227-233`)
  that count is at most 15, so with `top` at most 100 the product is at
  most 1 515, below the limit of 50 000 (`:34`): no monthly query is
  refused as `too_many_points` at the shipped limit, whatever `tz` is.
- Rollup source: the same bounds are applied to `ru.hour`, the start of
  the stored hour bucket (`analytics_query_sql.go:291`); nothing aligns
  `from` or `to` to an hour (`analytics_query.go:133-257`). The two
  sources select the same rows for every data set only when both bounds
  fall on starts of the stored buckets. A bucket start is
  `date_trunc('hour', rl.created_at)` over a `timestamptz` column
  (`rollup.go:82`, `migrations/0001_init.up.sql:1711`), evaluated in the
  PostgreSQL session zone of the writer, not in the request's `tz`; the
  writer code read does not pin that zone to UTC
  (`services/run/loggerd.go:196-216`, `pkg/regionrouter/rls.go:64-80`).
  On a non-aligned window a row can sit on the wrong side of either
  bound, and the two answers can also agree by accident (§3, proposal
  3). Bounds that fall on bucket-start boundaries remove this boundary
  mismatch; they do not by themselves make the two populations equal
  (§1.4). The count expressions in §1.3 are comparable over the same
  included population, which is not a proof of equal answers.
- Freshness: while rollups are enabled (`YABANIN_ROLLUPS=0` stops the
  schedule, `rollup.go:219-229`) the scheduler calls its recent-refresh
  helper at startup after the optional backfill, then on each five-minute
  tick. The helper checks leadership on every call before attempting
  `[now−3h, now+1h)` (`:250-259`). On a clock tick observing the 03:17 UTC
  minute, the running scheduler instance can start one seven-day backfill
  for that UTC date if its leadership check passes. The once-per-day marker
  is local to that scheduler instance (`lastNight`, `:249`, `:267-273`),
  not a fleet-wide record; a restart creates a new marker. The leader check
  is made once before the backfill, not before each chunk. Every chunk calls
  `RefreshWindow`, which attempts the PostgreSQL advisory lock but does not
  recheck leadership (`:159-165`, `:196-203`, `:269-271`). The 24-hour
  chunk boundaries retain the tick's minute/second position; they are not
  snapped to writer bucket boundaries and are nonaligned with a UTC writer
  (`:206-217`, `:267-271`). A nil leader callback, passed when leader
  election is off (`services/run/loggerd.go:354-358`, `:444`) and documented
  as meaning the process is the only replica (`rollup.go:220-221`), is
  replaced by one that always passes (`:228-230`). An attempt is skipped
  when another replica holds the lock (`:160-165`) and a failure is only
  logged and counted (`:141-143`, `:255-257`, `:271-273`). A refresh
  deletes by bucket start and inserts by row time (`:166-173`, `:92`),
  so a window that does not start on a bucket boundary can fail on the
  primary key (`migrations/0001_init.up.sql:3175-3176`). A terminal
  stage recorded moments ago can therefore be missing from a rollup
  answer, and a rollup answer can be stale.

The route is gated by `RequireOrgPermission(analytics.read)`
(`services/admin/handlers/router_analytics.go:16-26`), and that middleware
answers before the handler runs: root passes
(`services/admin/handlers/roles_authz.go:138-144`); a non-root caller
with no organization target — no `org_id` query parameter and no
organization header (`services/admin/handlers/roles_authz.go:102-105`)
— gets a `400` whose body is only
`{"error":"org target required"}`, with no `code`
(`services/admin/handlers/roles_authz.go:146-149`; the `apiError` type
has the single member `error`, `services/admin/handlers/crud.go:51-53`);
a caller without the organization role or the permission gets `403`
(`services/admin/handlers/roles_authz.go:150-154`).

Once a request reaches the parser, every query it refuses as invalid is
a `400` whose body carries `error` and `code`, plus `pos` for
`invalid_filter` (`services/admin/handlers/analytics_query.go:86-93`;
`pkg/adminstore/analytics_query.go:137-248`, `:223`). The table lists
those codes only; the handler's `404`, `503` and `500` answers are in
the bullet after it:

| Code | Refused input |
| --- | --- |
| `org_required` | missing `org_id` |
| `invalid_range` | `from` or `to` not RFC3339; `from` not strictly before `to` (an empty window is refused, not answered with zeros); a `format` that is not blank after trimming and is not `json` or `csv`; a `compare` that is not blank after trimming and is not `previous` |
| `invalid_metric` | fewer than 1 or more than 6 names; a duplicate; an unknown name |
| `invalid_dimension` | more than 2; an unknown name; a duplicate after `label:<key>` normalization |
| `invalid_granularity` | a `granularity` that is not blank after trimming and is not `none`, `hour`, `day`, `week`, `month`; `hour` over more than 14 days |
| `invalid_top` | a `top` that is not blank after trimming and is not an integer from 1 to 100, such as `1.5` |
| `invalid_tz` | a name `time.LoadLocation` rejects |
| `range_too_large` | over 93 days on the raw source, 400 days on the rollup source |
| `too_many_points` | buckets × (top + 1) above the point limit |
| `invalid_filter` | a filter that does not parse |

- Metric, dimension and granularity names are case-sensitive; only the
  `label:` prefix and key are normalized (`analytics_query.go:162`,
  `:186`, `:274-287`). A caller that passes the middleware reaches a
  handler that answers `404` for an unknown organization and treats an
  omitted or empty `metrics` as `requests`
  (`services/admin/handlers/analytics_query.go:69-74`, `:83-85`); a
  non-root caller without a role on that organization is stopped earlier
  with `403`. The handler also answers `503` with the code
  `analytics_timeout` when the store reports a timeout
  (`services/admin/handlers/analytics_query.go:21-30`), `500` on other
  store errors (`:31`, `:76`) and `500` when no store is configured
  (`services/admin/handlers/analytics.go:23-30`).
- A window with no rows returns zero counts and a `null` `error_rate`; the
  `coverage.unpriced_share` member is `null`, not absent (no `omitempty`,
  `analytics_query.go:106`, `:118`; set only when `total > 0`, `:599-602`).
- Repeated query-string keys: each parameter is read with
  `url.Values.Get`, which keeps the first occurrence
  (`analytics_query.go:137-241`); the response is a struct marshal
  (`:111-122`) and cannot carry duplicate members. No JSON body is specified.

## 2. Not bound here

- Undetermined: whether the dashboard and CLI render NULL counters as
  unknown (read their traffic views), and how the provider-health report
  attributes a model absent from `models_registry` (read its query).
- Not run: a raw-versus-rollup reconciliation on a live database; the
  exact numbers in §3 are arithmetic over the two inclusion predicates,
  not query results. Not restated: filter grammar, units, cardinality and
  page limits (`docs/analytics.md`, "Query API"; enforced in
  `pkg/adminstore/analytics_query.go:133-257`).
- Not bound: the other readers of `request_logs`. Two were read for the
  shadow predicate only (§1.1); whether a shadow row in fact reaches
  their results was not read. Not read: what the consumer does with a
  parked event after the delivery returns its error, and what schedules
  the recovery redelivery (`admission_recovery.go` was read at the
  redelivery call only). Not read: other producers of `request.completed`
  and `request.failed`. Not read: whether a request rejected by the
  middleware is logged anywhere; §1.5 states its HTTP answer only.

## 3. Proposals (not implemented)

Proposals 1 to 3 each name the discriminating observable, an independent
oracle and a control. Each says which assertion an implementation that
changes nothing fails, except the branch of proposal 2 that keeps
unstamped refusals unrecorded, where the unchanged figures are the
required result. Proposals 2, 3 and 4 are product decisions; the
change desired from each is frozen only after that decision.

1. **Classify status 0 as `unknown`.** Change the raw expression and the
   rollup writer (`analytics_query_sql.go:49`, `rollup.go:62`) together,
   keep it out of `errors` and rewrite stored rollups (NULL cannot occur:
   `migrations/0001_init.up.sql:1706`).
   - Discriminator: the `status_class` of a row whose `status_code` is 0.
   - Oracle: an independent `GROUP BY status_code` over the seeded rows,
     classified by hand, against `group_by=status_class` on both sources.
    - Control: seed the two eligible rows in the same complete writer hour and no
      other rows in the test org/window. Query JSON with
      `group_by=status_class&metrics=requests,errors`, with
      `granularity=none` for `source=raw` and `granularity=hour` for
      `source=rollup`. From the two confirmed stored statuses, require
      exactly one request and zero errors in each of `unknown` and `2xx`,
      and `totals.errors=0`, on both sources. Reject both the unchanged
      `2xx=2` result and a result that reclassifies status zero but counts
      it as an error.
      Confirm first that the seeded rows hold one stored 0 and one stored
     200. Seed the zero as a direct row or from a `request.failed` event
     that carries no `invocation_id` (`stream.go:862`, `:1047-1054`): a
     `request.completed` event that carries 0 is stored as 200
     (`stream.go:1384`, `:1398-1401`). Both rows are in one organization's
     window; their bucket starts fall inside that window too
     (`analytics_query_sql.go:291`), and neither is marked shadow
     (`analytics_query_sql.go:69`, `rollup.go:91-94`); the rollup buckets
     holding them are rewritten after the change by a successful,
     non-skipped refresh (`rollup.go:159-193`).
2. **Decide whether unstamped refusals are recorded**; today a denied
   policy or tool gate leaves no `request.invalid` row (§1.1;
    `refusal.go:42-48`).
  - Discriminator: `requests` for a window holding one known
    pre-dispatch refusal that carries no stamped status, isolated so
    that the same call logs no other operation: no judge hop, which is
    recorded as an operation of its own
    (`pkg/pipeline/llmjudge/step.go:93`;
    `pkg/gateway/gateway_policy.go:1757-1759`), and no shadow row.
  - Precondition: the denial is handed to an asynchronous publisher
    (`pkg/gateway/gateway_policy.go:1702-1715`,
    `pkg/gateway/toolgate.go:1034-1045`) that drops an event when its
    backlog is full (`pkg/gateway/events.go:131-147`), and the handler's
    drop (`refusal.go:40-48`) runs only on delivery. Zero rows alone
    therefore does not show that the drop ran. Before asserting
    anything, witness the unstamped `request.invalid` for that request
    ID in the stream and its successful handling: the acknowledgment
    that follows a nil handler result (`stream.go:635-640`), not the
    one after a DLQ hand-off (`stream.go:617-626`), or a focused handler
    witness.
  - Oracle: an independent SQL count of the stored rows for the request
    ID and the window. The handler dropping its own event
    (`refusal.go:42-48`) does not show that the whole call left no row.
  - Control: a call with a different request ID, in the same window and
    organization, refused by the team budget limit, which publishes
    `request.budget_exceeded` (`pkg/gateway/admission.go:358-381`) and
    must count as 1. The agent daily-budget 429 publishes no event on
    that path (`:395-414`) and is not this control.
  - Today's exact result: denied rows 0, budget rows 1, combined
    `requests` 1.
  - Required result, once the decision is frozen. If unstamped refusals
    are to be recorded: denied rows 1 and combined `requests` 2; an
    implementation that changes nothing leaves 0 and 1 and fails. If
    they stay unrecorded: denied rows 0 and combined `requests` 1 with
    the precondition met; an implementation that writes them fails.
3. **Align or refuse non-hour rollup bounds**
   (`analytics_query_sql.go:291`). Discriminator: the response `totals`
   for `requests` from the rollup and the raw source for one non-aligned
   window with `tz=UTC`, in an organization holding only the case's
   rows. The rollup figures come from a
   request that reads the ordinary hourly rollup (`metrics=requests`,
   `granularity=hour`, no filter, no dimension); with `granularity=hour`
   and no filter that shape always reads the rollup (`:243-271`), so
   the raw figures need a shape that reads raw: the same request with
   `granularity=none` (`:247-251`), whose totals apply the same `from`
   and `to` to `created_at` (`:69`, `:124`).
   Fixture preconditions:
   - The writer's PostgreSQL session time zone is UTC for the test. The
     stored bucket is `date_trunc('hour', rl.created_at)` over a
     `timestamptz` column (`rollup.go:82`,
     `migrations/0001_init.up.sql:1711`), evaluated in that session's
     zone, which the request's `tz` does not set and the writer code
     read does not pin (`services/run/loggerd.go:196-216`,
     `pkg/regionrouter/rls.go:64-80`). With a writer at UTC+05:30, rows
     A and B land in buckets starting 10:30 and 11:30 UTC and the two
     cases below give 1/1 and 0/0 instead of 1/0 and 0/1.
   - A refresh of `[10:00, 12:00)` succeeds and is not skipped before
     the queries, and both rows are stored before it runs: the insert
     reads the rows present at refresh time (`rollup.go:90-95`, `:172`).
     Produce it by a direct `RefreshWindow` call for that window
      (`:135-137`) or by the one-shot backfill step
      `YABANIN_ROLLUP_BACKFILL=from,to` (RFC3339). At scheduler startup,
      a nonempty spec is considered only if the scheduler is enabled and
      the leader check passes once before the backfill (`:225`, `:235-243`).
      A malformed spec is ignored and warned about if a logger is configured
      (`:225`, `:235-243`). For a valid spec, each chunk calls
      `RefreshWindow`, which attempts the advisory lock but does not recheck
      leadership; a skipped chunk is not reported, and an error stops the
      backfill (`:159-165`, `:196-203`). The startup guard is not retried on
      leadership acquisition. After the backfill attempt, the scheduler
      calls its recent-refresh helper, which checks leadership again for
      that call (`:250-259`), then enters its tick loop (`:245-271`). The
      nightly check is likewise made once before its seven-day `Backfill`;
      its `lastNight` once-per-UTC-date marker is held by the running
      scheduler instance, not shared across the fleet (`:249`, `:267-273`).
      Each nightly chunk attempts the advisory lock through `RefreshWindow`
      without another leadership check. The recent helper checks leadership
      independently on each subsequent call. The scheduled ticks rewrite
      windows anchored at `now`: `[now−3h, now+1h)` every 5 minutes and,
      when the clock tick observes 03:17 UTC, the last 7 days
      (`:250-258`, `:266-273`; §1.5). The
     scheduler only attempts refreshes (`rollup.go:250-258`), and a refresh
     deletes by bucket start but inserts by row time (`:166-173`, `:92`),
     so an attempt whose window does not start on a bucket boundary can
     leave an old bucket in place and fail on the primary key
     (`migrations/0001_init.up.sql:3175-3176`).
   - Both rows are eligible for the rollup: the region's rows, with a
     non-null `org_id` and not marked shadow (`rollup.go:91-94`).

   Cases, each run alone against the fixture above. Oracle: independent
   SQL counting the fixture rows by ID.
   - Boundary row A, created at 10:45 UTC, window `[10:30, 11:30)`: today
     raw 1, rollup 0. The row sits in the 10:00 bucket, which the lower
     bound excludes.
   - Boundary row B, created at 11:45 UTC, the same window: today raw 0,
     rollup 1. The 11:00 bucket is inside the bounds although the row
     lies beyond `to`.
   - The two rows stay in separate cases. Run together they give raw 1
     and rollup 1: equal numbers over different rows, so equality alone
     does not discriminate.
   - Control: the hour-aligned window `[10:00, 12:00)` with both rows
     must give raw 2 and rollup 2 today and after any change.
    - Freeze one policy before implementation. Use isolated cases with
      the named row(s) seeded before a successful full `[10:00,12:00)`
      UTC writer refresh; use fixture IDs and fixed instants for the
      independent SQL membership oracle, never the production aligner.
      For alignment, freeze how both bounds change and what effective
      bounds the API reports. For each of A and B require HTTP 200,
      `source=rollup` and the specified aligned effective bounds on the
      hourly request; compare its exact total with `source=raw` over that
      same effective interval and with the fixture-ID oracle. For example,
      if the rule floors `from` and ceilings `to`, `[10:30,11:30)` becomes
      `[10:00,12:00)` and both sources must return 1 for A and 1 for B
      (separately). For raw fallback require HTTP 200, `source=raw`,
      unchanged bounds, and 1 for A / 0 for B. For refusal require the
      frozen status and code in both hourly cases; the raw reference is
      HTTP 200, `source=raw`, 1 for A / 0 for B. In all cases keep the
      aligned control at HTTP 200, raw 2 and rollup 2 on their respective
      sources, and reject the unchanged nonaligned behavior.
4. **Decide the composition of `errors`** (budget and refusal rows) and
   **whether an attributed attempt total is offered**; product decisions.
   This is a decision, not an executable acceptance case: the exact
   error and attempt populations and their controls are not decided yet
   and are to be frozen when that decision is made.

## 4. Reconciling terminal rows with client calls

**What does `requests` count?** In this query it counts recorded terminal
rows, not distinct client calls or upstream exchanges. A retry can add an
exchange without adding a row. A judge can add a row without adding a
client call. A budget refusal can add a row without any exchange.

For an organization where the caller has `analytics.read`, substitute its
UUID for `ORG` and request JSON:

```http
GET /api/analytics/query?org_id=ORG&from=2026-09-01T10:00:00Z&to=2026-09-01T11:00:00Z&tz=UTC&granularity=none&metrics=requests,errors,retried_requests,fallback_requests
```

`mountAnalytics` routes this to `apiAnalyticsQuery` in
`services/admin/handlers/`. In `pkg/adminstore/`, `ParseAnalyticsQuery`
accepts the four metrics and `analyticsSource` selects raw for `none`.
`RunAnalyticsQuery` uses `buildAnalyticsSQL` and `readAnalyticsResult`;
`scanTotals` reads the ungrouped totals. Neither the request nor the
response supplies the parentage or exchange ledger below.

### Three independent counts

Use a quiet fixture with the following `request_logs` rows in UTC on
September 1, 2026. Times are `created_at`. All five belong to ORG, with
`ab_group` NULL. The counter pair is `(attempt_count, retry_count)`.
The last column is independent test evidence, **not** a classification
inferred from status, counters or model names.

| `id` | Time | `request_id` | `status_code` | Counters | Witness |
| --- | --- | --- | ---: | --- | --- |
| 101 | 10:00 | shared | 200 | (1, 2) | Client A succeeds after two retries: 503, 503, 200 |
| 102 | 10:10 | shared | 502 | (2, 0) | Client B fails after fallback: 503, 502 |
| 103 | 10:09 | shared | 200 | (NULL, NULL) | One successful judge exchange for B before B's upstream calls |
| 104 | 10:30 | denied | 429 | (1, 0) | Budget refusal before dispatch; column defaults, not a measured attempt |
| 105 | 10:40 | old | 200 | (NULL, NULL) | Legacy row without a parent or call witness |

Give 101–103 distinct `invocation_id` values; use NULL for 104–105.
Add three more rows like 101 with fresh identities: 106 at 10:05 with
`ab_group='shadow'`, 107 at 10:05 in another organization and 108 at
11:00 in ORG. Use these as synthetic SQL inputs, not a replay of the
event mapper. No other rows participate. Check the stored fixture by ID
before comparing any aggregate.

1. **Rows.** Check the population independently, binding ORG as `$1`:

   ```sql
   SELECT id FROM request_logs
   WHERE org_id = $1 AND ab_group IS DISTINCT FROM 'shadow'
     AND created_at >= '2026-09-01T10:00:00Z'
     AND created_at < '2026-09-01T11:00:00Z'
   ORDER BY id;
   ```

   Require exactly `101,102,103,104,105` in ID order. Only 102 and 104 have status
   at least 400; only 101 has positive retries; only 102 has more than one
   recorded candidate. Expect HTTP 200, `source=raw` and these `totals`:

   ```json
   {"requests":5,"errors":2,"retried_requests":1,"fallback_requests":1}
   ```

2. **Client calls.** Use the harness's ingress and parent links, not
   `DISTINCT request_id` or `DISTINCT invocation_id`. For 101–103 the
   former counts one and the latter three. A and B are two
   accepted calls: one success and one failure. The judge is a child, not
   a third accepted call. Keep the witnessed pre-dispatch refusal separate
   and leave 105 unattributed. These are known subtotals, not a complete
   client count for the window.
3. **Exchanges.** Count unique receipts at the controlled upstreams:
   A1, A2 and A3 for A, B1 and B2 for B's direct chain and J1 for B's
   judge. Match each receipt to its fixture call, not its status. That is six
   witnessed exchanges, not six client requests. A failed exchange still
   counts. The refusal has a witnessed zero; 105 has no measurement.
   See [Attempt telemetry](ATTEMPT-TELEMETRY.md) for the distinction
   between a candidate, a retry pass and an outbound call.

### Checks for parent and exchange accounting (not current API fields)

At each stage, partition the incoming **parents** into those continuing,
those ending there and those whose next step is unknown. Count each once
in that partition. Do not sum edges across stages or fan out a parent's
terminal status across its retries. Of three witnessed submissions, two
continue to direct dispatch and one ends in refusal. Of those two, one
succeeds and one fails. Neither the three intermediate 503 responses nor
the judge completion creates another parent terminal.
Without trustworthy links, keep attribution unknown. Without complete
exchange evidence, report incomplete coverage rather than an exact total.

Check membership as well as totals: replacing 101 with 108 preserves all
four numbers but violates the window. Including 106 or 107 adds a sixth
row. Merging A and B by correlation loses one accepted call. Remove A1
from the reader's evidence while keeping the
independent upstream ledger intact: the raw totals must not change, but
five observed exchanges must not pass as a complete six. For a separate
no-send control, let B's first candidate fail locally before dispatch
instead of returning 503. With the same stored counter pair and final
502, the raw totals still match; the independent ledger now lacks B1
and has five exchanges. No formula over the two counters can distinguish
those runs.

## 5. Recorded terminal transitions

`GET /api/routing/flow?org_id=ORG&from=2026-09-01T10:00:00Z&to=2026-09-01T11:00:00Z`
requires an admin session and `analytics.read` on `ORG`; root can select any
organization. The existing `/api/routing/actual` and analytics row-count APIs
are unchanged.

The query uses `request_logs.created_at` in a half-open `[from,to)` window.
Both RFC3339 bounds are required, the end cannot be in the future, and the
span is at most 90 days. The response echoes effective UTC bounds, rounded up
to PostgreSQL microseconds to preserve membership. Optional `route`,
`agent_id`, `model_requested` and `model_used` filters match recorded values
exactly; an omitted or empty filter does not constrain the read.

Each row groups a recorded agent (if present), gateway endpoint, requested
model, terminal model and attribution bucket. A missing field is null, not a
synthetic node or a count of zero. The endpoint is not a rule ID. Historical
provider IDs are not recorded, so `provider` is null even when a model is
still in the registry. A configured route, alias, provider or fallback does
not establish that any call followed it. No upstream URL is returned. A
recorded used model on a failed or cached terminal is not proof of a provider
exchange. The route is the stored endpoint label, which can be a schema
default on refusal or legacy rows; it does not prove dispatch.

| Count | Meaning |
| --- | --- |
| `terminal_rows` | All matching persisted terminal rows except `ab_group='shadow'`. |
| `attributed_rows` | `client_terminal` rows: a same-org invocation links to a reconciled chat/stream admission and a matching-kind completed/failed fact; the recorded reconciliation time precedes `to`. |
| `unattributed_rows` | The remaining terminal rows, including child and ambiguous terminals. |

`judge` and `shadow_invocation` identify non-client admissions on rows in the
population. `cache` identifies a recorded cache hit whose model is not evidence
of contacting a provider. `late` identifies an otherwise attributable terminal
reconciled at or after the window end. Its row remains in the terminal measure
but does not become a client attribution. `terminal_unknown` has no recorded
used model or qualifying client link (including persisted pre-dispatch refusals
that cannot be typed from the log alone). `unlinked` retains other rows with no
qualifying link, including legacy history. Status, request ID and attempt
counters do not establish a client link. Not every call has a durable admission
or terminal row, and not every row has a reliable delivery timestamp: the API
never claims an exact client-call count, ingestion watermark or exchange count.
Moving the end bound may change a row's attribution from `late` to
`client_terminal`; only the raw terminal measure partitions across adjacent
windows independently of that cutoff.

Coverage uses the same SQL snapshot as the page but spans the **entire**
filtered window. Its attribution share is null for an empty population, zero
if rows exist but none are attributed. Rows are ordered by descending terminal
count, then agent, route, requested model, used model and attribution. The
default `limit` is 50, maximum 200; start with `offset=0` and use `next_offset`
with the same bounds and filters until it is null. Separate reads are not a
frozen snapshot: newly persisted late rows or retention may change even an
older window. Do not sum repeated coverage across pages or sum stage edges
as if they were distinct calls.

In the dashboard, **Routing map → Traffic flow** shows one page of at most
25 transition groups, alongside coverage for the full filtered window.
The bands represent terminal rows on that page; the table keeps all three
counts and the attribution bucket for each group. Historical providers stay
`unknown`, separate from the provider-health read and the configuration map.
The view uses the dashboard's applied organization and concrete time bounds.
Routing-map links can also carry the exact filters as `flow_route`,
`flow_agent_id`, `flow_model_requested` and `flow_model_used` hash parameters.
