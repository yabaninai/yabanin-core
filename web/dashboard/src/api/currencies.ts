// Typed client for the currencies endpoints. All are mounted on the
// session+CSRF admin group; the rights gates live IN THE HANDLERS, so the
// OpenAPI `x-permission: session` understates the matrix — this module
// documents the real gate per call and the pages gate controls the same way.
//
// Honest-data rules (brief §2, carried by wire types):
//  - every money payload carries `credits_scale` (adminstore.WalletUnitScale);
//    pages render it VERBATIM near amounts and never re-derive a scale.
//  - `Measure.amount` is a pointer BY CONTRACT: null means unknown — never a
//    fabricated zero. Budgets render a null carbon limit as "not configured",
//    not "0 g".
//  - 403 = the caller belongs to the org but lacks the permission; 404 = the
//    org is not theirs (invisible — a page must never render "no access to
//    org X" from a 404). 501 = this deployment's store predates the
//    currencies program: "not available in this deployment", not "broken".

import { fetchJSON, postJSON } from './http.ts'
import { ApiError } from './transport.ts'
import type { RequestOptions } from './transport.ts'

/** Verbatim scale caption from the server; never built client-side. */
export type CreditsScale = string

/** One measured quantity (adminstore.Measure). amount null = unknown. */
export interface Measure {
  amount: number | null
  unit: string
  family: string
  fidelity: string
  provenance?: string
}

/** GET /api/units/spend (gate: analytics.read org member, or root). */
export interface UnitSpendLine extends Measure {
  note?: string
}

export interface SpendWindow {
  from: string
  to: string
}

export interface SpendRate {
  amount: number | null
  fidelity: 'exact' | 'estimated' | 'unknown'
  denominator_definition: string
  denominator_count: number | null
  scale: number
  denominator_covered_request_rows: number
}

export interface SpendEfficiency {
  numerator_unit: 'USD'
  numerator_covered_request_rows: number
  failed_request_rows: number
  retried_request_rows: number
  per_request: SpendRate
  per_1000_tokens: SpendRate
  per_successful_task: SpendRate
}

export interface UnitSpendRollup {
  org_id: string
  window: SpendWindow
  requests: number
  lines: UnitSpendLine[]
  /** Current pricing snapshot provenance/citation; historical USD line provenance is on each line. */
  pricing: {
    pricing_as_of: string
    coverage_status: 'complete' | 'partial' | 'unknown' | 'empty'
    unpriced_share: number | null
    pricing_catalog?: { version: string; generated_at: string; digest: string }
  }
  credits_scale: CreditsScale
  unknown_usage_rows: number
  unmodeled_carbon_rows: number
  legacy_cost_rows: number
  efficiency?: SpendEfficiency
}

/** GET /api/budgets (gate: budgets.manage org member, or root). */
export interface BudgetCapLine {
  id: string
  used: Measure
  /** null = not configured (carbon cap unknown ≠ 0). */
  limit: number | null
  status: string
  note?: string
}

export interface BudgetCapsStatus {
  org_id: string
  window: SpendWindow
  caps: BudgetCapLine[]
  credits_scale: CreditsScale
}

/** GET /api/credits/ledger (gate: budgets.manage org member, or root). */
export interface LedgerWallet {
  balance_cents: number
  updated_at: string
}

export interface LedgerStarterGrant {
  configured_cents: number
  claimed_cents: number
  claimed: boolean
}

export interface LedgerTransaction {
  id: number
  type: string
  amount_cents: number
  balance_after: number
  request_id?: string | null
  invoice_ref?: string | null
  created_at: string
  amount_micro_usd?: number | null
}

export interface CreditsLedgerView {
  org_id: string
  wallet?: LedgerWallet | null
  starter_grant?: LedgerStarterGrant | null
  transactions: LedgerTransaction[]
  ledger_sum_cents: number
  transaction_count: number
  ledger_consistent?: boolean | null
  credits_scale: CreditsScale
}

/** GET /api/rates/catalog (gate: any admin session — no org scope). */
export interface RatesCatalogRef {
  version: string
  digest: string
  generated_at: string
  review_sla_days: number
  pack_digest: string
  notices: string[]
  provenance: string
}

/** One priced axis of a RefModelEntry (adminstore→pricing.RefRate): amount
    null = explicitly unpriced (known axis, no verified price — never free). */
export interface RefRateAxis {
  axis: string
  unit: string
  amount: number | null
  evidence?: unknown[]
  [k: string]: unknown
}

export interface RefModelEntry {
  provider: string
  model: string
  aliases?: string[]
  region?: string
  tier?: string
  context_band?: string
  currency: string
  rates?: RefRateAxis[]
  effective_from?: string
  effective_to?: string
  verified_at?: string
  sources?: unknown[]
  [k: string]: unknown
}

export interface RatesCatalogBody {
  schema_version: number
  version: string
  generated_at: string
  supersedes?: string
  digest?: string
  source: string
  reviewer?: string
  review_sla_days?: number
  models: RefModelEntry[]
  [k: string]: unknown
}

export interface RatesCatalog {
  ref: RatesCatalogRef
  catalog: RatesCatalogBody
}

/** POST /api/rates/diff (gate: root session; reason optional). */
export interface RatesDiffFlag {
  kind: string
  entry: string
  [k: string]: unknown
}

export interface RatesDiffReport {
  from: RatesCatalogRef
  to: RatesCatalogRef
  rendered: string
  added: number
  removed: number
  changed: number
  review_needed: boolean
  flags: RatesDiffFlag[]
  refused: boolean
  refusal_reason?: string
}

/** POST /api/rates/promote (gate: root session + MANDATORY reason). 200
    returns {before, after, diff, applied}; 422 refusal carries the full
    report as DATA (refused=true + refusal_reason) — surface it whole.
    With durable promotion (AUDIT-P1-04) `persisted` marks that the
    active-of-record row and the priced models were written in one
    transaction, and `materialization` counts that write (optional for
    older deployments that promoted in memory only). */
export interface RatesPromotion {
  before: RatesCatalogRef
  after: RatesCatalogRef
  diff?: RatesDiffReport | null
  applied: boolean
  persisted?: boolean
  materialization?: {
    added: number
    updated: number
    skipped: number
    removed: number
  } | null
}

export interface RatesWindow {
  from?: string
  to?: string
}

export async function getBudgetCaps(orgId: string, opts?: RequestOptions): Promise<BudgetCapsStatus> {
  return fetchJSON<BudgetCapsStatus>(`/budgets?org_id=${encodeURIComponent(orgId)}`, opts)
}

export async function getCreditsLedger(
  orgId: string, limit?: number, opts?: RequestOptions,
): Promise<CreditsLedgerView> {
  const params = new URLSearchParams({ org_id: orgId })
  if (limit != null) params.set('limit', String(limit))
  return fetchJSON<CreditsLedgerView>(`/credits/ledger?${params.toString()}`, opts)
}

export async function getRatesCatalog(opts?: RequestOptions): Promise<RatesCatalog> {
  return fetchJSON<RatesCatalog>('/rates/catalog', opts)
}

/**
 * GET /api/units/spend (gate: analytics.read org member, or root; non-member
 * 404 = org invisible). `window` echoes the REQUESTED bounds; the response
 * carries the SERVED window — pages display the response's, never the input.
 */
export async function getUnitSpendRollup(
  orgId: string, window?: RatesWindow, opts?: RequestOptions,
): Promise<UnitSpendRollup> {
  const params = new URLSearchParams({ org_id: orgId })
  if (window?.from) params.set('from', window.from)
  if (window?.to) params.set('to', window.to)
  const body: unknown = await fetchJSON<unknown>(`/units/spend?${params.toString()}`, opts)
  return validateUnitSpendRollup(body, orgId)
}

const spendLines = [
  ['USD', 'money'], ['USD', 'money'], ['credits', 'money'],
  ['tokens', 'resource'], ['gCO2e', 'impact'],
] as const
const maxInt64 = Number(9_223_372_036_854_775_807n)

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function isNonnegativeCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value) && Number.isInteger(value) &&
    value >= 0 && value <= maxInt64
}

function isDateTime(value: unknown): value is string {
  if (typeof value !== 'string') return false
  const match = value.match(/^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d{1,6})?(?:Z|[+-]\d{2}:\d{2})$/)
  if (!match) return false
  const [year, month, day, hour, minute, second] = match.slice(1, 7).map(Number)
  const date = new Date(0)
  date.setUTCFullYear(year, month - 1, day)
  date.setUTCHours(0, 0, 0, 0)
  return date.getUTCFullYear() === year && date.getUTCMonth() === month - 1 && date.getUTCDate() === day &&
    hour < 24 && minute < 60 && second < 60 && Number.isFinite(Date.parse(value))
}

function validPricing(value: unknown): boolean {
  if (!isObject(value) || typeof value.pricing_as_of !== 'string') return false
  return validCoverage(value) && validPricingExtras(value)
}

function validCoverage(value: Record<string, unknown>): boolean {
  return isCoverageStatus(value.coverage_status) &&
    validCoverageError(value) &&
    validCoverageShare(value.coverage_status, value.unpriced_share, hasCoverageError(value))
}

function isCoverageStatus(value: unknown): value is 'complete' | 'partial' | 'unknown' | 'empty' {
  return typeof value === 'string' && ['complete', 'partial', 'unknown', 'empty'].includes(value)
}

function validCoverageShare(status: 'complete' | 'partial' | 'unknown' | 'empty', share: unknown, hasError: boolean): boolean {
  return validShareNumber(share) && validShareStatus(status, share, hasError)
}

function validShareNumber(share: unknown): boolean {
  return share === null || (typeof share === 'number' && Number.isFinite(share) && share >= 0 && share <= 1)
}

function validShareStatus(status: 'complete' | 'partial' | 'unknown' | 'empty', share: unknown, hasError: boolean): boolean {
  switch (status) {
    case 'empty':
    case 'complete': return validZeroShare(share, hasError)
    case 'partial': return validPartialShare(share, hasError)
    case 'unknown': return validUnknownShare(share, hasError)
    default: return false
  }
}

function validZeroShare(share: unknown, hasError: boolean): boolean {
  return share === 0 && !hasError
}

function validPartialShare(share: unknown, hasError: boolean): boolean {
  return typeof share === 'number' && share < 1 && (share > 0 || hasError)
}

function validUnknownShare(share: unknown, hasError: boolean): boolean {
  return share === 1 || (share === null && hasError)
}

function validCoverageError(value: Record<string, unknown>): boolean {
  if (value.coverage_error !== undefined && typeof value.coverage_error !== 'string') return false
  return true
}

function hasCoverageError(value: Record<string, unknown>): boolean {
  return typeof value.coverage_error === 'string' && value.coverage_error.length > 0
}

function validPricingExtras(value: Record<string, unknown>): boolean {
  if (value.pricing_catalog !== undefined) {
    const catalog = value.pricing_catalog
    if (!isObject(catalog) || typeof catalog.version !== 'string' ||
      typeof catalog.generated_at !== 'string' || typeof catalog.digest !== 'string') return false
  }
  if (value.unpriced_models !== undefined &&
    (!Array.isArray(value.unpriced_models) || !value.unpriced_models.every(model => typeof model === 'string'))) return false
  return true
}

function validSpendLine(value: unknown, index: number): boolean {
  if (!isObject(value)) return false
  const [unit, family] = spendLines[index]
  return value.unit === unit && value.family === family &&
    typeof value.provenance === 'string' && value.provenance.length > 0 && validSpendValue(value, index) &&
    (value.note === undefined || typeof value.note === 'string')
}

function validSpendValue(value: Record<string, unknown>, index: number): boolean {
  if (value.fidelity === 'unknown') return value.amount === null
  if (typeof value.amount !== 'number' || !Number.isFinite(value.amount)) return false
  if (index === 0) return value.fidelity === 'exact' || value.fidelity === 'estimated'
  if (index === 1) {
    return value.fidelity === 'simulated' || (value.fidelity === 'exact' && value.amount === 0)
  }
  return index === 2 ? value.fidelity === 'exact' : value.fidelity === 'exact' || value.fidelity === 'estimated'
}

function validSpendWindow(value: Record<string, unknown>): boolean {
  if (!isDateTime(value.from) || !isDateTime(value.to)) return false
  const start = Date.parse(value.from)
  const end = Date.parse(value.to)
  return start < end || (start === end && subMillisecond(value.from) <= subMillisecond(value.to))
}

function subMillisecond(value: string): number {
  const fraction = value.match(/\.(\d+)(?=Z|[+-]\d{2}:\d{2}$)/)?.[1] ?? ''
  return Number(fraction.slice(3).padEnd(3, '0'))
}

function validSpendCounts(value: Record<string, unknown>): boolean {
  return isNonnegativeCount(value.requests) && isNonnegativeCount(value.unknown_usage_rows) &&
    isNonnegativeCount(value.unmodeled_carbon_rows) && isNonnegativeCount(value.legacy_cost_rows)
}

function validSpendBody(value: unknown, orgId: string): value is Record<string, unknown> {
  if (!isObject(value) || value.org_id !== orgId || !isObject(value.window)) return false
  return validSpendWindow(value.window) && validSpendCounts(value) &&
    validSpendLines(value.lines, value.pricing) &&
    typeof value.credits_scale === 'string' && value.credits_scale.length > 0
}

function validSpendLines(lines: unknown, pricing: unknown): boolean {
  if (!Array.isArray(lines) || lines.length !== spendLines.length ||
    !lines.every(validSpendLine) || !isObject(pricing) || !validPricing(pricing)) return false
  return validCounterfactual(lines[1], pricing.coverage_status)
}

function validCounterfactual(value: unknown, status: unknown): boolean {
  if (!isObject(value)) return false
  if (status === 'empty') return value.amount === 0 && value.fidelity === 'exact'
  if (status === 'unknown') return value.amount === null && value.fidelity === 'unknown'
  return (status === 'complete' || status === 'partial') &&
    (value.fidelity === 'unknown' ? value.amount === null :
      value.fidelity === 'simulated' && typeof value.amount === 'number' && Number.isFinite(value.amount))
}

function validateUnitSpendRollup(value: unknown, orgId: string): UnitSpendRollup {
  if (!validSpendBody(value, orgId) || !validOptionalEfficiency(value)) {
    throw new ApiError(502, 'Invalid units and spend response')
  }
  return value as unknown as UnitSpendRollup
}

function validOptionalEfficiency(body: Record<string, unknown>): boolean {
  const value = body.efficiency
  if (value === undefined) return true // Older deployments omit these rates.
  if (!isObject(value) || value.numerator_unit !== 'USD') return false
  const population = Number(body.requests)
  const covered = value.numerator_covered_request_rows
  const completeCost = covered === population
  return [covered, value.failed_request_rows, value.retried_request_rows].every(n => validPopulationCount(n, population)) &&
    validSpendRate(value.per_request, 'request_log_rows', 1, population, population, completeCost) &&
    validSpendRate(value.per_1000_tokens, 'input_plus_output_tokens', 1000,
      population - Number(body.unknown_usage_rows), population, completeCost) &&
    validSpendRate(value.per_successful_task, 'successful_tasks', 1, 0, population, false)
}

function validPopulationCount(value: unknown, population: number): boolean {
  return isNonnegativeCount(value) && value <= population
}

function validSpendRate(
  value: unknown, definition: string, scale: number, maxCovered: number, population: number, completeCost: boolean,
): boolean {
  if (!isObject(value) || value.denominator_definition !== definition || value.scale !== scale) return false
  const covered = value.denominator_covered_request_rows
  if (!validRateCoverage(covered, definition, maxCovered)) return false
  if (!validDenominatorCount(value.denominator_count, definition, covered, population)) return false
  return validRateAmount(value, completeCost)
}

function validRateCoverage(covered: unknown, definition: string, maxCovered: number): covered is number {
  return isNonnegativeCount(covered) && (definition === 'input_plus_output_tokens' ? covered <= maxCovered : covered === maxCovered)
}

function validDenominatorCount(count: unknown, definition: string, covered: number, population: number): boolean {
  if (definition === 'request_log_rows') return count === population
  if (definition === 'successful_tasks' || covered < population) return count === null
  return count === null || isNonnegativeCount(count)
}

function validRateAmount(value: Record<string, unknown>, completeCost: boolean): boolean {
  if (value.fidelity === 'unknown') return value.amount === null
  return completeCost && Number(value.denominator_count) > 0 &&
    typeof value.amount === 'number' && Number.isFinite(value.amount) &&
    (value.fidelity === 'exact' || value.fidelity === 'estimated')
}

/**
 * POST /api/rates/diff (gate: root session; reason optional). Returns the
 * render plan; a refusal comes back as HTTP 422 whose body is
 * RatesRefusalEnvelope — the transport surfaces that as ApiError, so callers
 * catch and pass it to parseRatesRefusal (never re-request).
 */
export async function diffRatesPack(
  pack: string, reason?: string, opts?: RequestOptions,
): Promise<RatesDiffReport> {
  return postJSON<RatesDiffReport>('/rates/diff', { pack, reason }, 'POST', opts)
}

/**
 * POST /api/rates/promote (gate: root session + MANDATORY reason). The swap
 * is process-local: after a server restart the pricer falls back to the
 * committed pack — surfaces state this next to the result.
 */
export async function promoteRatesPack(
  pack: string, reason: string, opts?: RequestOptions,
): Promise<RatesPromotion> {
  return postJSON<RatesPromotion>('/rates/promote', { pack, reason }, 'POST', opts)
}

/** 422 body of diff/promote: the refusal WITH the full report as data. */
export interface RatesRefusalEnvelope {
  refused: true
  refusal_reason: string
  report: RatesDiffReport
}

/**
 * Extracts the 422 refusal envelope from a transport ApiError (the body is
 * carried verbatim). Returns null for anything that is not a refusal —
 * callers fall through to their generic error handling.
 */
export function parseRatesRefusal(err: unknown): RatesRefusalEnvelope | null {
  if (!(err instanceof ApiError) || err.status !== 422 || !err.body) return null
  try {
    const parsed = JSON.parse(err.body) as Partial<RatesRefusalEnvelope>
    if (parsed.refused !== true || typeof parsed.refusal_reason !== 'string') return null
    if (!parsed.report || typeof parsed.report !== 'object') return null
    return parsed as RatesRefusalEnvelope
  } catch {
    return null
  }
}
