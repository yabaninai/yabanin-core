# Analytics

The explorer, the boards, and `GET /api/analytics/query` read the same
request log. Shadow rows are excluded from the totals. Dollar totals sum
only rows whose cost status is `priced`, `cache_hit`, or `legacy`.
`unknown_price` and `no_usage` count as `unpriced_requests` and add nothing
to `cost_usd`. The JSON body includes `unpriced_requests` and
`unpriced_share` so a gap in the price table is visible.

## Explorer

The dashboard route is `#analytics`. The hash is the query: organization,
`from`, `to`, metrics, group-by, granularity, top, chart, filter, and
compare. Opening a saved view writes that hash back.

Below the result, the **Latency distribution** section reads
`GET /api/analytics/latency/distribution` with the same organization, window
and filter. It plots the fixed buckets as columns, shows the bucket-derived
`p50_ms`, `p95_ms` and `p99_ms` with the interpolation caveat, and counts the
requests the buckets leave out. A window over 93 days, or a filter the
endpoint rejects, is reported instead of drawn. The table under the chart
carries the same counts.

`GET` and `POST /api/analytics/views?org_id=` need `analytics.read`.
A view stores the normalized query. `label:Issue` is stored as
`label:issue`. Each owner can keep 100 views in an org; the next create
is 409 `view_limit`. A private view owned by someone else is 404. A shared
view can be changed by its owner or by a caller with `org.update`.
Creating or deleting a shared view is audited. Mutations use the admin
CSRF cookie.

## Query API

`GET /api/analytics/query` needs `analytics.read`.

| Parameter | Meaning |
| --- | --- |
| `org_id` | Organization. Required |
| `from`, `to` | RFC3339, `from` before `to` |
| `metrics` | One to six names, comma-separated |
| `group_by` | At most two dimensions. `label:<key>` is lowercased |
| `granularity` | `none` (default), `hour`, `day`, `week`, `month`. `hour` allows at most 14 days |
| `top` | Default 20 |
| `tz` | IANA zone. Omitted means the org zone, then UTC |
| `filter` | YQL, for example `label.ci.pipeline = "9001"` |
| `compare` | `previous` adds the preceding window |
| `format` | `csv` returns a spreadsheet. Anything else is JSON |

Metric names: `requests`, `tokens_in`, `tokens_out`, `cache_read_tokens`,
`cost_usd`, `unpriced_requests`, `errors`, `retried_requests`,
`fallback_requests`, `error_rate`, `cache_hit_rate`, `prompt_cache_ratio`,
`cost_per_request`, `latency_p50`, `latency_p95`, `ttft_p50`, `ttft_p95`,
`sessions`.

Dimensions: `model`, `model_requested`, `endpoint`, `team`, `agent`,
`task`, `status_class`, `cache`, and `label:<key>`.

```bash
curl -fsS -b "$ADMIN_COOKIE" \
  "$ADMIN/api/analytics/query?org_id=$ORG&from=2026-09-01T00:00:00Z&to=2026-09-08T00:00:00Z&metrics=cost_usd,requests,unpriced_requests&group_by=label:ci.pipeline&granularity=day&top=20&filter=label.ci.pipeline%20%3D%20%229001%22"
```

CSV is the same URL with `&format=csv`.

A filter, a non-additive metric, or a range the rollup cannot answer reads
`request_logs` directly. That path covers at most 93 days. A query with an
empty filter, additive metrics, and granularity `hour`, `day`, `week`, or
`month` can use the rollup and then covers up to 400 days. The JSON field
`source` is `rollup` in that case.

Rows already removed by retention are not represented.

## Latency distribution

`GET /api/analytics/latency/distribution` needs `analytics.read`. It takes
`org_id`, `from`, `to` (at most 93 days) and the YQL `filter` over request
metadata (`text`, `tool`, `error` and `created` are rejected). The response
is a histogram of `duration_ms` over retained non-shadow rows, aggregated in
SQL; no request rows leave the server.

| Field | Meaning |
| --- | --- |
| `buckets` | Fixed `[lower_ms, upper_ms)` intervals with edges 0, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000 and 60000 ms. The last bucket starts at 60000 ms and has `upper_ms: null`. |
| `total_requests` | Every matching row, including rows without a duration. |
| `p50_ms`, `p95_ms`, `p99_ms` | Estimated from the bucket counts. The rank is `quantile × known_duration_requests`; the first bucket whose cumulative count reaches the rank holds the estimate, placed linearly inside it (`percentile_method: linear_within_bucket`). The error is at most that bucket's width. `null` when no request has a known duration or the rank falls in the open bucket. |
| `coverage.unknown_duration_requests` | Rows with a `duration_ms` of 0 or lower: budget and pre-dispatch refusals. They count in `total_requests` only. |
| `coverage.sampled` | Always `false`: every matching retained row is aggregated. |
| `coverage.late_rows` | Always `null`. `request_logs` records the event time, not an arrival time, so rows delivered late or still in the consumer backlog cannot be counted. A window that ends near the read may still gain rows. |

Rows already removed by retention are not represented.

## Errors and retries over time

`GET /api/analytics/errors-retries` needs `analytics.read` and the same
explicit `org_id` as the query API. `from` and `to` are RFC3339 and must both
be given. The window is at most 90 days and at most 360 buckets. `interval`
is `1h` (the default) or `1d`, aligned to UTC. The first and last bucket are
cut at the window bounds.

Each bucket counts non-shadow rows (`requests`) and errors by status class
(`errors.429`, `errors.4xx`, `errors.5xx`; the three sum to the `errors`
metric of the query API), and reports coverage:

- `retries` is `null`. Rows store only the per-request counters
  `attempt_count` and `retry_count`, not one record per attempt, and this
  endpoint does not derive retries from them. `rows_without_recorded_retries`
  therefore equals `requests`.
- `late_rows` counts rows stored at or after the end of their bucket. That
  end is the bucket's unclipped UTC grid end: in the last bucket of a
  window it lies at or after the reported `to`.
  `rows_without_arrival_time` counts rows with no stored arrival time (rows
  without a reconciled admission, such as legacy rows, budget refusals and
  cache hits); for them lateness is unknown.
- `unattributed_rows` counts rows whose stored status is below 100, such as
  a failed request stored with status 0. No error class covers such a
  status, so it is not an error; a status of 600 or above is a `5xx` error,
  as in the query API.

A window that exceeds the statement timeout answers `503 analytics_timeout`.

## Rollups and price coverage

`loggerd` rewrites `analytics_rollup_hourly` and `label_rollup_hourly`
every 5 minutes for `[now−3h, now+1h)`, and at 03:17 UTC recomputes 7 days
in daily chunks. A grouped query that hits the rollup can lag by one
refresh. `YABANIN_ROLLUPS=0` stops the loop. Label rollups keep only keys
listed in the org policy's `rollup_keys`.

`cost_usd` ignores unpriced rows. `unpriced_requests` counts them. After
`yb pricing sync --apply`, database prices reach the gateway within 5
minutes. Until then those requests stay in the unpriced count.

## Boards

The CI board groups cost by pipeline, job name, and trigger, and plots
daily cost for requests that have `ci.system`. A pipeline with no
`ci.pipeline` label does not appear on the pipeline panel. Other boards
cover models, tools, and hygiene. A panel whose required dimension was
never seen is hidden rather than filled with a zero.
