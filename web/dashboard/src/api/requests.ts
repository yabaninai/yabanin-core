// aggregate (extracted from client.ts unchanged).

import { fetchJSON, postJSON, type Paginated, type RequestOptions } from './http.ts'
import { readJSON } from './transport.ts'
import { parseDetailJSON } from './requestDetailJSON.ts'


export interface RequestRow {
  request_id: string
  org_id: string
  // Physical request_logs row identity: a correlation can legitimately
  // span several rows, so request_id alone is ambiguous in the list. Decimal
  // STRING on the wire (the bigint exceeds 2^53, where a JS number would
  // round and point the inspector at the wrong row). Absent = synthetic row
  // with no physical key.
  row_key?: string
  model_requested?: string
  model_used: string
  status_code: number
  cost_usd: number
  tokens_in: number
  tokens_out: number
  task_id?: string
  duration_ms: number
  cache_hit_type?: string
  // Observability parity (Bifrost attempt trail); absent = unknown/legacy.
  first_token_ms?: number
  attempt_count?: number
  retry_count?: number
  error?: string
  created_at: string
  // Distinct tool/function names recorded for this request (org-scoped,
  // from the tool_calls table via the list endpoint). Absent = none
  // recorded; ids/arguments live in the inspector detail only.
  tool_calls?: string[]
  labels?: Record<string, string>
}

export interface RequestListParams {
  orgId: string
  model?: string
  from?: string
  to?: string
  errorsOnly?: boolean
  taskId?: string
  agentId?: string
  requestId?: string
  minLatencyMs?: number
  maxLatencyMs?: number
  minTokens?: number
  maxTokens?: number
  minCostUsd?: number
  maxCostUsd?: number
  cacheHit?: 'exact' | 'semantic' | 'miss'
  contentSearch?: string
  // YQL (Yabanin Query Language) — a structured filter/order expression parsed
  // server-side (pkg/adminstore/yql.go). AND-combines with the flat filters
  // above; the client validates via lib/queryLang.ts before committing.
  query?: string
  page?: number
  pageSize?: number
}

// Aggregate block over the same filter set as the list (Bifrost-parity
// stats: total, success rate, average latency, tokens, cost, plus p95).
export interface RequestListStats {
  total_requests: number
  success_rate: number
  average_latency_ms: number
  p95_latency_ms: number
  total_tokens_in: number
  total_tokens_out: number
  total_cost_usd: number
}

// A stats payload we cannot fully parse (empty body, shape drift, proxy
// error page served as 200 JSON) must degrade to the honest "failed to load"
// state, never crash the explorer on undefined.toLocaleString().
export function isRequestListStats(v: unknown): v is RequestListStats {
  if (typeof v !== 'object' || v === null) return false
  const s = v as Record<string, unknown>
  return (
    typeof s.total_requests === 'number' &&
    typeof s.success_rate === 'number' &&
    typeof s.average_latency_ms === 'number' &&
    typeof s.p95_latency_ms === 'number' &&
    typeof s.total_tokens_in === 'number' &&
    typeof s.total_tokens_out === 'number' &&
    typeof s.total_cost_usd === 'number'
  )
}

// ToolCallsReport — the cross-request tool-call aggregate (AV-13 card):
// top tools, per-model usage, totals. Calls exist only when parsed from the
// stored sample; absence is absence, never zero-usage.
export interface ToolCallsRow {
  tool_name: string
  calls: number
  share: number
  last_used_at: string
}

export interface ToolModelRow {
  model: string
  calls: number
}

export interface ToolCallsReport {
  total_calls: number
  distinct_tools: number
  top_tools: ToolCallsRow[] | null
  by_model: ToolModelRow[] | null
  requests_using_tools: number
}

export async function getToolCallsReport(orgId: string, days = 30, opts?: RequestOptions): Promise<ToolCallsReport> {
  return fetchJSON<ToolCallsReport>(
    `/organizations/${encodeURIComponent(orgId)}/tool-calls?days=${encodeURIComponent(days)}`, opts)
}

// Full request detail — the stored (redacted/truncated) response
// snapshot as raw JSON plus prompt_hash and the classifier/cache/routing
// columns. The request body is not stored (PH.1) and is absent by design.
export interface RequestDetail {
  request_id: string
  org_id: string
  model_requested: string
  model_used: string
  upstream_url?: string
  method: string
  status_code: number
  duration_ms: number
  tokens_in: number
  tokens_out: number
  error?: string
  // Always present, and always text: the recorded timestamp.
  created_at: string
  prompt_hash?: string
  // Stored samples are whatever JSON the row kept: an object, a string (a
  // truncated or non-JSON sample), or a scalar. Absent = not captured; a
  // denied `response` is null.
  response?: unknown
  cache_hit_type?: string
  counterfactual_cost_usd: number
  cost_in_usd: number
  classifier_class?: string
  classifier_confidence?: number
  classifier_source?: string
  tier_used?: string
  ab_group?: string
  task_id?: string
  agent_id?: string
  routing_decision?: string
  upstream_request?: unknown
  upstream_response?: unknown
  // Tool/function calls recorded for this request (distinct names from the
  // tool_calls table, extracted by loggerd BEFORE the sample is truncated).
  // Authoritative where upstream_response is cut short; always a list —
  // empty means "none recorded".
  tool_calls: Array<{ tool_name: string }>
  // Per-occurrence tool calls with reassembled arguments (tool_call_invocations
  // rows; absent or empty means none recorded for the request). These are
  // the most
  // authoritative source — args recorded pre-truncation at log time.
  tool_call_invocations: Array<{
    seq: number
    call_id: string | null
    tool_name: string
    arguments: string | null
  }>
  home_region: string
  // Observability parity (Bifrost attempt trail); null = unknown (legacy
  // rows, non-streaming requests).
  first_token_ms: number | null
  attempt_count: number | null
  retry_count: number | null
  labels?: Record<string, string>
  // Parsed envelope of the processed, client-facing response
  // (status/reason/model/content/reasoning/tool_calls). Absent for legacy
  // rows and when no processed response was captured — the raw `response`
  // field stays the verbatim column either way.
  response_view?: {
    status: 'complete' | 'partial'
    reason?: string
    model?: string
    content: string
    reasoning_content?: string
    tool_calls?: Array<{
      index: number
      id?: string
      name?: string
      arguments?: string
    }>
    finish_reason?: string
    truncated?: boolean
  }
}

export interface RequestAttemptSelection {
  orgId: string
  requestId: string
  rowKey: string
}

const ATTEMPT_OUTCOMES = ['executed', 'not_executed', 'unknown'] as const
const ATTEMPT_TERMINATIONS = ['unknown', 'completed', 'client_cancel', 'upstream_error', 'idle_timeout', 'policy_denied', 'hedge_lost'] as const
const ATTEMPT_ERRORS = ['', 'transport', 'upstream', 'timeout', 'canceled', 'policy', 'retry_suppressed_executed_outcome', 'retry_suppressed_unknown_outcome'] as const

export interface RequestAttempt {
  ordinal: number
  hop: number
  pass: number
  candidate_id: string
  provider: string
  model_requested: string
  outcome: typeof ATTEMPT_OUTCOMES[number]
  no_send: boolean
  http_status: number | null
  termination: typeof ATTEMPT_TERMINATIONS[number]
  error_class: typeof ATTEMPT_ERRORS[number]
  start_ms: number | null
  first_byte_ms: number | null
  end_ms: number | null
}

export interface RequestAttemptPage {
  schema_version: 1
  coverage: 'unknown' | 'partial' | 'complete'
  invocation_id?: string
  attempts?: RequestAttempt[]
  next_cursor?: string
}

export async function getRequestAttempts(
  { orgId, requestId, rowKey }: RequestAttemptSelection,
  { signal, limit, cursor }: Pick<RequestOptions, 'signal'> & { limit?: number; cursor?: string } = {},
): Promise<RequestAttemptPage> {
  const query = new URLSearchParams({ row_key: rowKey })
  if (limit !== undefined) query.set('limit', String(limit))
  if (cursor !== undefined) query.set('cursor', cursor)
  const page = await readJSON<unknown>(
    `/api/organizations/${encodeURIComponent(orgId)}/requests/${encodeURIComponent(requestId)}/attempts?${query}`,
    { signal, cache: 'no-store' },
  )
  if (!isAttemptPage(page)) throw new Error('attempt page is missing or malformed')
  return page
}

export async function getRequestDetail(
  orgId: string,
  requestId: string,
  opts?: RequestOptions,
  rowKeys?: string[],
): Promise<RequestDetail> {
  const qs = new URLSearchParams()
  // Forward the URL's selector values VERBATIM — one value selects a row;
  // a blank or duplicated row_key is appended as-is so the server's strict
  // 400 answers it. The client never collapses duplicates (URLSearchParams
  // .get would silently pick the first sibling) and never falls back to the
  // ambiguous correlation read on its own.
  if (rowKeys) for (const v of rowKeys) qs.append('row_key', v)
  const query = qs.toString()
  const body = await readJSON<unknown>(
    `/api/organizations/${encodeURIComponent(orgId)}/requests/${encodeURIComponent(requestId)}${query ? `?${query}` : ''}`,
    opts, parseDetailJSON,
  )
  // The inspector dereferences typed fields: a 200 body that is not the
  // requested row in its documented shape is an error state, never a row.
  return requestRow(body, orgId, requestId)
}

// A grant is an opaque bearer token that must travel verbatim in one header
// value (printable ASCII, no spaces). Sent blank, it would reach the server
// as "no grant" and be answered by the ordinary un-audited detail read.
function redemptionGrant(body: unknown): string {
  const token = (body as { payload_grant?: unknown } | null)?.payload_grant
  if (typeof token !== 'string' || !/^[!-~]{1,512}$/.test(token)) {
    throw new Error('payload grant is missing or malformed')
  }
  return token
}

type Shape = (value: unknown) => boolean

const isRecord = (v: unknown): v is Record<string, unknown> =>
  typeof v === 'object' && v !== null && !Array.isArray(v)

const isText: Shape = v => typeof v === 'string'

const isNumber: Shape = v => typeof v === 'number'

const isBoolean: Shape = v => typeof v === 'boolean'

const listOf = (item: Shape): Shape => v => Array.isArray(v) && v.every(item)

const textRecord: Shape = v => isRecord(v) && Object.values(v).every(isText)

// Absent and null are one state for an optional field; a present one must
// have the type the inspector renders it as.
const optional = (v: unknown, is: Shape): boolean => v == null || is(v)

const positiveInteger = (v: unknown): v is number => typeof v === 'number' && Number.isSafeInteger(v) && v > 0
const attemptTarget: Shape = v => typeof v === 'string' && /^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$/.test(v)
const attemptClock: Shape = v => v === null || Number.isInteger(v)
const nonEmptyText: Shape = v => typeof v === 'string' && v.length > 0

const ATTEMPT_FIELDS: ReadonlyArray<[keyof RequestAttempt, Shape]> = [
  ['ordinal', v => positiveInteger(v) && v <= 256], ['hop', positiveInteger], ['pass', positiveInteger],
  ['candidate_id', attemptTarget], ['provider', attemptTarget], ['model_requested', attemptTarget],
  ['outcome', v => ATTEMPT_OUTCOMES.some(code => code === v)], ['no_send', isBoolean],
  ['http_status', v => v === null || (positiveInteger(v) && v >= 100 && v <= 599)],
  ['termination', v => ATTEMPT_TERMINATIONS.some(code => code === v)],
  ['error_class', v => ATTEMPT_ERRORS.some(code => code === v)],
  ['start_ms', attemptClock], ['first_byte_ms', attemptClock], ['end_ms', attemptClock],
]

function isAttempt(v: unknown): v is RequestAttempt {
  return isRecord(v) && ATTEMPT_FIELDS.every(([key, is]) => is(v[key]))
    && v.no_send === (v.outcome === 'not_executed') && (v.http_status === null || v.outcome === 'executed')
}

function isAttemptList(v: unknown): boolean {
  if (!Array.isArray(v) || v.length > 100) return false
  let previous = 0
  for (const attempt of v) {
    if (!isAttempt(attempt) || attempt.ordinal <= previous) return false
    previous = attempt.ordinal
  }
  return true
}

function isAttemptPage(v: unknown): v is RequestAttemptPage {
  if (!isRecord(v) || v.schema_version !== 1) return false
  if (v.coverage === 'unknown') {
    return (v.invocation_id === undefined || nonEmptyText(v.invocation_id))
      && v.attempts === undefined && v.next_cursor === undefined
  }
  if (v.coverage !== 'complete' && v.coverage !== 'partial') return false
  return nonEmptyText(v.invocation_id) && isSealedAttemptPage(v)
}

function isSealedAttemptPage(v: Record<string, unknown>): boolean {
  if (v.attempts !== undefined && !isAttemptList(v.attempts)) return false
  if (v.next_cursor === undefined) return true
  return nonEmptyText(v.next_cursor) && Array.isArray(v.attempts) && v.attempts.length > 0
}

const isInvocation: Shape = v => isRecord(v)
  && typeof v.seq === 'number' && typeof v.tool_name === 'string'
  && optional(v.call_id, isText) && optional(v.arguments, isText)

const isAnswerToolCall: Shape = v => isRecord(v)
  && typeof v.index === 'number'
  && optional(v.id, isText) && optional(v.name, isText) && optional(v.arguments, isText)

const isAnswerText = (v: Record<string, unknown>): boolean => optional(v.reason, isText)
  && optional(v.model, isText) && optional(v.reasoning_content, isText) && optional(v.finish_reason, isText)

// The served-answer envelope names a recorded completeness, and the text
// fields the inspector renders are text.
const isAnswerView: Shape = v => isRecord(v)
  && (v.status === 'complete' || v.status === 'partial')
  && typeof v.content === 'string' && optional(v.truncated, isBoolean)
  && isAnswerText(v) && optional(v.tool_calls, listOf(isAnswerToolCall))

// In every answer the server sends. Absent, or of another type, the body is
// not a row.
const REQUIRED: ReadonlyArray<[keyof RequestDetail, Shape]> = [
  ['request_id', isText], ['org_id', isText], ['model_requested', isText], ['model_used', isText],
  ['method', isText], ['created_at', isText], ['home_region', isText], ['status_code', isNumber],
  ['duration_ms', isNumber], ['tokens_in', isNumber], ['tokens_out', isNumber],
  ['counterfactual_cost_usd', isNumber], ['cost_in_usd', isNumber],
  ['tool_calls', listOf(v => isRecord(v) && isText(v.tool_name))],
  ['tool_call_invocations', listOf(isInvocation)],
  ['first_token_ms', v => v === null || isNumber(v)],
  ['attempt_count', v => v === null || isNumber(v)],
  ['retry_count', v => v === null || isNumber(v)],
]

// Present only when the row recorded something; then in the type the
// inspector renders. `response` and the upstream samples are any JSON.
const OPTIONAL: ReadonlyArray<[keyof RequestDetail, Shape]> = [
  ['upstream_url', isText], ['error', isText], ['prompt_hash', isText], ['cache_hit_type', isText],
  ['classifier_class', isText], ['classifier_source', isText], ['tier_used', isText], ['ab_group', isText],
  ['task_id', isText], ['agent_id', isText], ['routing_decision', isText],
  ['classifier_confidence', isNumber], ['labels', textRecord], ['response_view', isAnswerView],
]

export function isRequestDetail(v: unknown): v is RequestDetail {
  return isRecord(v)
    && REQUIRED.every(([key, is]) => is(v[key]))
    && OPTIONAL.every(([key, is]) => optional(v[key], is))
}

// A 200 body must be the row that was asked for: null, a scalar, another
// request's or organization's row, or one outside the documented shape
// would render as an empty inspector or throw mid-render.
function requestRow(body: unknown, org: string, id: string): RequestDetail {
  if (!isRequestDetail(body) || body.request_id !== id || body.org_id !== org) {
    throw new Error('request detail is missing or malformed')
  }
  return body
}

// Single-use disclosure: never put the grant in a URL, browser storage or logs.
export async function revealExchange(org: string, id: string, rowKeys: string[], signal: AbortSignal) {
  const scope = 'payload.read_originals'
  const issued = await postJSON<unknown>('/root/payload-grants', {
    org_id: org, request_id: id, scope, ttl_seconds: 60,
  }, 'POST', { signal })
  const token = redemptionGrant(issued)
  const q = new URLSearchParams({ scope })
  for (const key of rowKeys) q.append('row_key', key)
  const row = await readJSON<unknown>(`/api/organizations/${encodeURIComponent(org)}/requests/${encodeURIComponent(id)}?${q}`, {
    signal, cache: 'no-store', headers: { 'X-Request-Payload-Grant': token },
  }, parseDetailJSON)
  try {
    return requestRow(row, org, id)
  } catch {
    // A grant was issued and consumed for this answer: the failure is the
    // disclosure's, and names itself (never the answer's own text).
    throw new Error('disclosed request row is missing or malformed')
  }
}

export async function listRequests(params: RequestListParams, opts?: RequestOptions): Promise<Paginated<RequestRow>> {
  const qs = new URLSearchParams()
  qs.set('page', String(params.page ?? 1))
  qs.set('page_size', String(params.pageSize ?? 50))
  if (params.model) qs.set('model', params.model)
  if (params.from) qs.set('from', params.from)
  if (params.to) qs.set('to', params.to)
  if (params.errorsOnly) qs.set('errors', 'true')
  if (params.taskId) qs.set('task_id', params.taskId)
  if (params.agentId) qs.set('agent_id', params.agentId)
  if (params.requestId) qs.set('request_id', params.requestId)
  if (params.minLatencyMs) qs.set('min_latency_ms', String(params.minLatencyMs))
  if (params.maxLatencyMs) qs.set('max_latency_ms', String(params.maxLatencyMs))
  if (params.minTokens) qs.set('min_tokens', String(params.minTokens))
  if (params.maxTokens) qs.set('max_tokens', String(params.maxTokens))
  if (params.minCostUsd) qs.set('min_cost_usd', String(params.minCostUsd))
  if (params.maxCostUsd) qs.set('max_cost_usd', String(params.maxCostUsd))
  if (params.cacheHit) qs.set('cache_hit', params.cacheHit)
  if (params.contentSearch) qs.set('q', params.contentSearch)
  if (params.query) qs.set('query', params.query)
  return fetchJSON<Paginated<RequestRow>>(`/organizations/${encodeURIComponent(params.orgId)}/requests?${qs.toString()}`, opts)
}

// Aggregate block over the SAME filters as listRequests — pass the identical
// param object so the stats always describe exactly what the table shows.
export async function requestStats(params: RequestListParams, opts?: RequestOptions): Promise<RequestListStats> {
  const qs = new URLSearchParams()
  if (params.model) qs.set('model', params.model)
  if (params.from) qs.set('from', params.from)
  if (params.to) qs.set('to', params.to)
  if (params.errorsOnly) qs.set('errors', 'true')
  if (params.taskId) qs.set('task_id', params.taskId)
  if (params.agentId) qs.set('agent_id', params.agentId)
  if (params.requestId) qs.set('request_id', params.requestId)
  if (params.minLatencyMs) qs.set('min_latency_ms', String(params.minLatencyMs))
  if (params.maxLatencyMs) qs.set('max_latency_ms', String(params.maxLatencyMs))
  if (params.minTokens) qs.set('min_tokens', String(params.minTokens))
  if (params.maxTokens) qs.set('max_tokens', String(params.maxTokens))
  if (params.minCostUsd) qs.set('min_cost_usd', String(params.minCostUsd))
  if (params.maxCostUsd) qs.set('max_cost_usd', String(params.maxCostUsd))
  if (params.cacheHit) qs.set('cache_hit', params.cacheHit)
  if (params.contentSearch) qs.set('q', params.contentSearch)
  if (params.query) qs.set('query', params.query)
  const suffix = qs.toString()
  return fetchJSON<RequestListStats>(
    `/organizations/${encodeURIComponent(params.orgId)}/requests/stats${suffix ? `?${suffix}` : ''}`,
    opts,
  )
}
