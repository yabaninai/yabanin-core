// API, services/admin/handlers/routing_map.go / provider_health.go).
//
// Contract notes (yabanin-contracts):
//  - Both endpoints are org-scoped reads; a foreign org or a membership
//    without the permission is answered 404 by the handler (no existence
//    leak), which callers surface as an honest error state.
//  - `warnings` codes are stable machine identifiers (chain_target_missing |
//    chain_target_disabled | chain_cycle | alias_target_missing |
//    alias_target_disabled | rule_target_missing | rule_target_disabled);
//    the UI keys its localized labels on the code and shows the server
//    `message` verbatim as the detail line.
//  - Provider health aggregates carry error_rate as a fraction (0..1) and
//    p50_ms/p95_ms in milliseconds; an empty window serializes as
//    `providers: []` (honest empty), never null.
//  - The health `period` accepts 1h | 24h | 7d | 30d | a Go duration string
//    (capped at 90d server-side). healthPeriodParam maps the shared
//    GlobalScope preset onto that vocabulary without inventing a
//    second period control on this screen.
//  - CUI-04-03, /routing/actual: the recorded requested→used paths over the
//    same window vocabulary (same parseHealthPeriod, default 24h). Gated by
//    analytics.read (the request_logs family, same as provider health).
//    Edge `share` is a fraction of the window's ATTRIBUTED traffic; coverage
//    counts the whole non-shadow window (share = attributed / total), so an
//    empty requested model is counted as unattributed, never dropped.
//    Edges serialize as `[]` (honest empty), never null.
//  - CUI-04-03, /routing/snapshot: the routing map plus the ACTIVE override
//    projection (enabled rules, priority DESC — evaluation order) at one
//    `captured_at`; one store read feeds both sections so they are mutually
//    consistent. Gated by routing.manage (same audience as the map). The
//    401/403/404 gate semantics match the map's requireOrgRead.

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

export interface RoutingMapWarning {
  code: string
  scope: string
  source: string
  target?: string
  message: string
}

export interface RoutingMap {
  org_id: string
  models: RoutingMapModel[]
  aliases: RoutingMapAlias[]
  rules: RoutingMapRule[]
  warnings: RoutingMapWarning[]
}

export async function getRoutingMap(orgId: string, opts?: RequestOptions): Promise<RoutingMap> {
  return fetchJSON(`/routing/map?org_id=${encodeURIComponent(orgId)}`, opts)
}

// ===== Recorded request paths (CUI-04-03, /routing/actual) =====

export interface RoutingActualEdge {
  /** model_requested — what the caller asked for. */
  from: string
  /** model_used — what actually served (after aliases, rules, fallback, failover). */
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

export async function getRoutingActual(orgId: string, period: string, opts?: RequestOptions): Promise<RoutingActualReport> {
  return fetchJSON(
    `/routing/actual?org_id=${encodeURIComponent(orgId)}&period=${encodeURIComponent(period)}`,
    opts,
  )
}

// ===== Active routing snapshot (CUI-04-03, /routing/snapshot) =====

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

export async function getRoutingSnapshot(orgId: string, opts?: RequestOptions): Promise<RoutingSnapshotReport> {
  return fetchJSON(`/routing/snapshot?org_id=${encodeURIComponent(orgId)}`, opts)
}

export interface ProviderHealthModel {
  model: string
  requests: number
  errors: number
  error_rate: number
  p50_ms: number
  p95_ms: number
  last_error?: string
  last_error_at?: string | null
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

export async function getProviderHealth(orgId: string, period: string, opts?: RequestOptions): Promise<ProviderHealthReport> {
  return fetchJSON(
    `/providers/health?org_id=${encodeURIComponent(orgId)}&period=${encodeURIComponent(period)}`,
    opts,
  )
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
