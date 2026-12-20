// API, services/admin/handlers/routing_map.go / provider_health.go).
//
// Contract notes (yabanin-contracts):
//  - Both endpoints are org-scoped reads; a foreign org or a membership
//    without the permission is answered 404 by the handler (no existence
//    leak), which callers surface as an honest error state.
//  - `warnings` codes are stable machine identifiers (ROUTING_WARNING_CODES
//    below); the UI keys its localized labels on the code. A rule_overlap
//    warning also carries a bounded `peer_count`, from which the UI
//    localizes its detail; every other code shows the server `message`
//    verbatim as the detail line.
//  - Provider health aggregates carry error_rate as a fraction (0..1) and
//    p50_ms/p95_ms in milliseconds; an empty window serializes as
//    `providers: []` (honest empty), never null.
//  - The health `period` accepts 1h | 24h | 7d | 30d | a Go duration string
//    (capped at 90d server-side). healthPeriodParam maps the shared
//    GlobalScope preset onto that vocabulary without inventing a
//    second period control on this screen.
//  - /routing/actual: the recorded requested→used paths over a LOOKBACK
//    window (the `period` vocabulary, default 24h). The read takes a length
//    ending at the server's now, never start/end bounds; `from`/`to` in the
//    response are truncated to seconds and approximate the bounds read. Gated by
//    analytics.read (the request_logs family, same as provider health).
//    Edge `share` is a fraction of the window's ATTRIBUTED traffic; coverage
//    counts the whole non-shadow window (share = attributed / total), so an
//    empty requested model is counted as unattributed, never dropped. A
//    recorded used model (`to`) may be blank — those rows are edges without one.
//    Edges serialize as `[]` (honest empty), never null.
//  - /routing/snapshot: the routing map plus the ACTIVE override projection
//    (enabled rules, priority DESC — evaluation order) at one `captured_at`;
//    one store read feeds both sections so they are mutually consistent. It
//    is a point-in-time read of stored configuration, not an evaluation of
//    any request. Gated by routing.manage (same audience as the map).
//  - Every wrapper validates the envelope it documents (./envelope) and
//    binds the echoed `org_id` to the requested org — the snapshot's
//    embedded map included — so a 2xx body of another shape or another org
//    rejects and the screen shows its failure state. A correct org echo
//    does not vouch for a view's rows: those are validated too.

import { EnvelopeError, parseEnvelope, type Schema, type ShapeOf } from './envelope.ts'
import { fetchJSON, type RequestOptions } from './http.ts'

export interface RoutingMapModel {
  model_name: string
  display_name: string
  tier: string
  provider: string
  enabled: boolean
  fallback_model?: string | null
  failover_models: string[]
  tier_pool: string[]
}

export interface RoutingMapAlias {
  alias: string
  target_model: string
}

export interface RoutingMapRule {
  id: string
  match_expr: string
  target_model: string
  priority: number
  enabled: boolean
}

/** Every warning code the map emits today: the Warn* constants of
 *  pkg/adminstore/routing_map.go. The set is closed for labeling — every
 *  code has copy (lib/routingWarnings.ts) — and open for data: a code the
 *  server adds later still arrives and is shown verbatim. */
export const ROUTING_WARNING_CODES = [
  'chain_target_missing',
  'chain_target_disabled',
  'chain_cycle',
  'alias_target_missing',
  'alias_target_disabled',
  'rule_target_missing',
  'rule_target_disabled',
  'rule_overlap',
] as const

export type RoutingMapWarningCode = (typeof ROUTING_WARNING_CODES)[number]

export interface RoutingMapWarning {
  code: RoutingMapWarningCode | string
  scope: string
  source: string
  target?: string
  message: string
  /** rule_overlap only: how many other enabled rules share the source
   *  rule's match expression — a count, never a list of peer rules. */
  peer_count?: number
}

export interface RoutingMap {
  org_id: string
  models: RoutingMapModel[]
  aliases: RoutingMapAlias[]
  rules: RoutingMapRule[]
  warnings: RoutingMapWarning[]
}

// The map payload as services/admin/handlers/routing_map.go and
// routing_snapshot.go encode it. A nullable pointer (`fallback_model`) and
// an omitempty string (a warning's `target`) are validated when present.
const ROUTING_MAP = {
  org_id: 'string',
  models: [{
    model_name: 'string', display_name: 'string', tier: 'string', provider: 'string', enabled: 'boolean',
    fallback_model: 'nullable-string', failover_models: ['string'], tier_pool: ['string'],
  }],
  aliases: [{ alias: 'string', target_model: 'string' }],
  rules: [{ id: 'string', match_expr: 'string', target_model: 'string', priority: 'integer', enabled: 'boolean' }],
  warnings: [{ code: 'string', scope: 'string', source: 'string', target: 'optional-string', message: 'string' }],
} as const satisfies Schema

/** A read answered for any org but the requested one is never handed to the caller. */
function scopedTo<T extends { org_id: string }>(orgId: string, report: T, path = 'org_id'): T {
  if (report.org_id !== orgId) {
    throw new EnvelopeError(path, `the requested org ${JSON.stringify(orgId)}`, JSON.stringify(report.org_id))
  }
  return report
}

export async function getRoutingMap(orgId: string, opts?: RequestOptions): Promise<RoutingMap> {
  const payload = await fetchJSON<unknown>(`/routing/map?org_id=${encodeURIComponent(orgId)}`, opts)
  return scopedTo(orgId, parseEnvelope(ROUTING_MAP, payload, 'routing/map'))
}

// ===== Recorded request paths (/routing/actual) =====

export interface RoutingActualEdge {
  /** model_requested — what the caller asked for. */
  from: string
  /** model_used as recorded in the log; it does not establish a successful response. */
  to: string
  requests: number
  /** Fraction of the window's ATTRIBUTED requests on this edge (0..1). */
  share: number
}

export interface RoutingActualCoverage {
  total_requests: number
  attributed_requests: number
  /** Requests whose model_requested is empty — they cannot form an edge. */
  unattributed_requests: number
  /** attributed / total: how much of the window the edges explain. */
  share: number
}

export interface RoutingActualReport {
  org_id: string
  period: string
  from: string
  to: string
  edges: RoutingActualEdge[]
  coverage: RoutingActualCoverage
}

// The envelope as services/admin/handlers/routing_actual.go encodes it.
const ACTUAL_REPORT = {
  org_id: 'string',
  period: 'string',
  from: 'timestamp',
  to: 'timestamp',
  edges: [{ from: 'string', to: 'string', requests: 'count', share: 'ratio' }],
  coverage: {
    total_requests: 'count',
    attributed_requests: 'count',
    unattributed_requests: 'count',
    share: 'ratio',
  },
} as const satisfies Schema

export async function getRoutingActual(orgId: string, period: string, opts?: RequestOptions): Promise<RoutingActualReport> {
  const payload = await fetchJSON<unknown>(
    `/routing/actual?org_id=${encodeURIComponent(orgId)}&period=${encodeURIComponent(period)}`,
    opts,
  )
  return orderedWindow(scopedTo(orgId, parseEnvelope(ACTUAL_REPORT, payload, 'routing/actual')), 'routing/actual')
}

function orderedWindow<T extends { from: string; to: string }>(report: T, path: string): T {
  const normalize = (value: string) => value.replace(/(?:\.(\d+))?Z$/, (_, fraction: string | undefined) => `.${(fraction ?? '').padEnd(9, '0')}Z`)
  if (normalize(report.from) > normalize(report.to)) throw new EnvelopeError(`${path}.to`, 'an end not before the start', report.to)
  return report
}

export const ROUTING_FLOW_LIMIT = 25
export const ROUTING_FLOW_FILTERS = ['route', 'agent_id', 'model_requested', 'model_used'] as const
export type RoutingFlowFilters = Partial<Record<(typeof ROUTING_FLOW_FILTERS)[number], string>>
export type RoutingFlowScope = RoutingFlowFilters & { org_id: string; from: string; to: string }

const FLOW_COUNTS = { terminal_rows: 'count', attributed_rows: 'count', unattributed_rows: 'count' } as const
const FLOW_ROW = {
  ...FLOW_COUNTS, attribution: 'string',
  route: 'string-or-null', agent_id: 'string-or-null', model_requested: 'string-or-null',
  model_used: 'string-or-null', provider: 'string-or-null',
} as const satisfies Schema
const FLOW_PAGE = {
  org_id: 'string', from: 'timestamp', to: 'timestamp', limit: 'count', offset: 'count', next_offset: 'count-or-null',
  route: 'optional-string', agent_id: 'optional-string', model_requested: 'optional-string', model_used: 'optional-string',
  rows: [FLOW_ROW],
  coverage: { ...FLOW_COUNTS, attribution_share: 'ratio-or-null', client_calls_exact: 'boolean', provider_identity: 'string' },
} as const satisfies Schema

export type RoutingFlowCounts = ShapeOf<typeof FLOW_COUNTS>
export type RoutingFlowRow = ShapeOf<typeof FLOW_ROW>
export type RoutingFlowPage = Omit<ShapeOf<typeof FLOW_PAGE>, keyof RoutingFlowFilters> & RoutingFlowFilters

// The server ceilings bounds to PostgreSQL microseconds to preserve [from,to) membership.
function flowGridMicros(bound: string): bigint {
  const whole = bound.replace(/\.(\d+)(?=Z|[+-]\d{2}:\d{2}$)/, '')
  const fraction = bound.match(/\.(\d+)(?=Z|[+-]\d{2}:\d{2}$)/)?.[1] ?? ''
  const micros = Number(fraction.slice(0, 6).padEnd(6, '0')) + Number(/[1-9]/.test(fraction.slice(6)))
  return BigInt(Date.parse(whole)) * 1_000n + BigInt(micros)
}

function expectFlowEcho(field: string, expected: unknown, actual: unknown): void {
  if (actual !== expected) throw new EnvelopeError(`routing/flow.${field}`, 'the requested selection', 'different value')
}

function validateFlowPage(page: RoutingFlowPage, scope: RoutingFlowScope, offset: number): RoutingFlowPage {
  expectFlowEcho('from', flowGridMicros(scope.from), flowGridMicros(page.from))
  expectFlowEcho('to', flowGridMicros(scope.to), flowGridMicros(page.to))
  expectFlowEcho('limit', ROUTING_FLOW_LIMIT, page.limit)
  expectFlowEcho('offset', offset, page.offset)
  for (const filter of ROUTING_FLOW_FILTERS) expectFlowEcho(filter, scope[filter] ?? '', page[filter] ?? '')
  if (page.rows.length > ROUTING_FLOW_LIMIT) throw new EnvelopeError('routing/flow.rows', 'a bounded page', 'too many rows')
  if (page.next_offset !== null) expectFlowEcho('next_offset', offset + ROUTING_FLOW_LIMIT, page.next_offset)
  return page
}

export async function getRoutingFlow(scope: RoutingFlowScope, offset: number, opts?: RequestOptions): Promise<RoutingFlowPage> {
  const { org_id, from, to } = scope
  const query = new URLSearchParams({ org_id, from, to, limit: String(ROUTING_FLOW_LIMIT), offset: String(offset) })
  for (const filter of ROUTING_FLOW_FILTERS) {
    const value = scope[filter]
    if (value) query.set(filter, value)
  }
  const payload = await fetchJSON<unknown>(`/routing/flow?${query}`, opts)
  return validateFlowPage(scopedTo(org_id, parseEnvelope(FLOW_PAGE, payload, 'routing/flow')), scope, offset)
}

// ===== Routing snapshot (/routing/snapshot) =====

/** One enabled routing rule in evaluation order (priority descending). */
export interface RoutingActiveOverride {
  id: string
  match_expr: string
  target_model: string
  priority: number
}

export interface RoutingSnapshotReport {
  org_id: string
  /** RFC3339 UTC — when this mutually consistent map+override view was read. */
  captured_at: string
  /** The same payload shape as /routing/map, captured atomically with the overrides. */
  map: RoutingMap
  active_overrides: RoutingActiveOverride[]
}

// The envelope as services/admin/handlers/routing_snapshot.go encodes it.
const SNAPSHOT_REPORT = {
  org_id: 'string',
  captured_at: 'timestamp',
  map: ROUTING_MAP,
  active_overrides: [{ id: 'string', match_expr: 'string', target_model: 'string', priority: 'integer' }],
} as const satisfies Schema

export async function getRoutingSnapshot(orgId: string, opts?: RequestOptions): Promise<RoutingSnapshotReport> {
  const payload = await fetchJSON<unknown>(`/routing/snapshot?org_id=${encodeURIComponent(orgId)}`, opts)
  const snapshot = scopedTo(orgId, parseEnvelope(SNAPSHOT_REPORT, payload, 'routing/snapshot'))
  // The embedded map is the part a what-if simulation reads: it is bound to the org on its own.
  scopedTo(orgId, snapshot.map, 'map.org_id')
  return snapshot
}

export interface ProviderHealthModel {
  model: string
  requests: number
  errors: number
  error_rate: number
  p50_ms: number
  p95_ms: number
  /** Both error fields are Go omitempty: absent when the window logged no error. */
  last_error?: string
  last_error_at?: string
}

export interface ProviderHealth {
  provider: string
  requests: number
  errors: number
  error_rate: number
  models: ProviderHealthModel[]
}

export interface ProviderHealthReport {
  org_id: string
  period: string
  from: string
  to: string
  providers: ProviderHealth[]
}

// The envelope as services/admin/handlers/provider_health.go encodes it
// over adminstore.ProviderHealth. from/to are the handler's whole-second
// UTC bounds, as for /routing/actual; requests/errors are COUNT aggregates
// and error_rate their safeRate quotient (0..1); p50_ms/p95_ms are
// interpolated percentiles — whole or fractional floats. last_error_at is
// the scanned Go time.Time, marshaled as RFC3339Nano exactly as scanned:
// sub-second and not normalized to UTC.
const PROVIDER_HEALTH = {
  org_id: 'string',
  period: 'string',
  from: 'timestamp',
  to: 'timestamp',
  providers: [{
    provider: 'string', requests: 'count', errors: 'count', error_rate: 'ratio',
    models: [{
      model: 'string', requests: 'count', errors: 'count', error_rate: 'ratio', p50_ms: 'number', p95_ms: 'number',
      last_error: 'optional-string', last_error_at: 'optional-instant',
    }],
  }],
} as const satisfies Schema

export async function getProviderHealth(orgId: string, period: string, opts?: RequestOptions): Promise<ProviderHealthReport> {
  const payload = await fetchJSON<unknown>(
    `/providers/health?org_id=${encodeURIComponent(orgId)}&period=${encodeURIComponent(period)}`,
    opts,
  )
  return orderedWindow(scopedTo(orgId, parseEnvelope(PROVIDER_HEALTH, payload, 'providers/health')), 'providers/health')
}

// ===== Pure helpers (unit-tested in ./routing.test.ts) =====

/** The GlobalScope period presets this screen can express. */
export type HealthPreset = '24h' | '7d' | '30d' | '90d' | 'custom'

/**
 * Map the shared scope preset onto the health API's `period` vocabulary.
 * Direct presets pass through; 90d goes as its exact hour duration (the
 * server caps at 90d anyway); a custom window becomes its whole-span hour
 * duration, rounded — a window shorter than an hour still asks for 1h, and
 * an unusable window (unparseable/empty/inverted bounds) falls back to the
 * API default of 24h instead of a 400.
 */
export function healthPeriodParam(period: HealthPreset, from: string, to: string): string {
  if (period === '24h' || period === '7d' || period === '30d') return period
  if (period === '90d') return '2160h'
  const f = Date.parse(from)
  const t = Date.parse(to)
  if (!Number.isFinite(f) || !Number.isFinite(t) || t <= f) return '24h'
  const hours = Math.max(1, Math.round((t - f) / 3_600_000))
  return `${hours}h`
}

/**
 * The failover chain of one model exactly as the gateway assembles attempts
 * (pkg/router buildChain): the model itself, then its fallback, then its
 * failover models. Blank entries are dropped; a repeated hop stays in the
 * list — the cycle is a computed warning, not something the map silently
 * rewrites.
 */
export function chainSteps(m: Pick<RoutingMapModel, 'model_name' | 'fallback_model' | 'failover_models'>): string[] {
  const steps = [m.model_name]
  if (m.fallback_model && m.fallback_model.trim() !== '') steps.push(m.fallback_model)
  for (const f of m.failover_models ?? []) {
    if (f && f.trim() !== '') steps.push(f)
  }
  return steps
}
