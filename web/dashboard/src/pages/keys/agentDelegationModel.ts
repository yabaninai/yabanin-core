// Delegation form model for the agent-keys panel: pure parse and state
// helpers for "Delegate child key" (POST /api/agent-keys/delegate) and the
// principal delegation chain (/api/agent-keys/{id}/delegations).
//
// The bounds and the permission vocabulary are the server's, transcribed
// here and pinned against the Go sources by agentDelegationModel.test.ts.
// A draft the server would reject is rejected here naming the field, so
// nothing invalid is sent and nothing is silently defaulted.

import {
  MAX_DELEGATE_TTL_SECONDS, MAX_DELEGATION_TTL_SECONDS,
  type PrincipalDelegation,
} from '../../api/agentKeys.ts'

export const SECONDS_PER_DAY = 86_400

/** Child-key delegate TTL bound in days (services/admin/handlers/agentkeys.go). */
export const MAX_DELEGATE_TTL_DAYS = MAX_DELEGATE_TTL_SECONDS / SECONDS_PER_DAY

/** Principal-delegation TTL bound in days (adminstore.MaxPrincipalDelegationTTL). */
export const MAX_DELEGATION_TTL_DAYS = MAX_DELEGATION_TTL_SECONDS / SECONDS_PER_DAY

// The server takes the TTL in seconds with no day granularity, so the forms
// offer a whole amount in one of these units (a one-hour child key is a
// first-class choice).
export type TtlUnit = 'minutes' | 'hours' | 'days'

const SECONDS_PER_UNIT: Record<TtlUnit, number> = {
  minutes: 60, hours: 3_600, days: SECONDS_PER_DAY,
}

export const TTL_UNITS: ReadonlyArray<{ value: TtlUnit; labelKey: string }> = [
  { value: 'minutes', labelKey: 'keys.ttlUnitMinutes' },
  { value: 'hours', labelKey: 'keys.ttlUnitHours' },
  { value: 'days', labelKey: 'keys.ttlUnitDays' },
]

export interface TtlDraft {
  amount: string
  unit: TtlUnit
}

/** The largest whole amount a unit may hold under a TTL bound. */
export function maxTtlAmount(unit: TtlUnit, maxSeconds: number): number {
  return Math.floor(maxSeconds / SECONDS_PER_UNIT[unit])
}

// A whole positive amount in one unit → seconds. Anything else (blank,
// fractional, exponent, zero, beyond the bound) is invalid: the server
// would refuse it, and nothing is rounded to a neighbouring value.
export function parseTtlSeconds(amount: string, unit: TtlUnit, maxSeconds: number): number | null {
  const text = amount.trim()
  if (!/^\d+$/.test(text)) return null
  const seconds = Number(text) * SECONDS_PER_UNIT[unit]
  return seconds >= 1 && seconds <= maxSeconds ? seconds : null
}

/** The read-only subset a delegation may carry (DelegatablePermissions). */
export const DELEGATABLE_PERMISSIONS = [
  'analytics.read',
  'requests.read',
  'requests.read_payloads',
  'lineage.read',
  'audit.read',
] as const

export type DelegatablePermission = (typeof DELEGATABLE_PERMISSIONS)[number]

const DELEGATABLE_PERMISSION_SET: ReadonlySet<string> = new Set(DELEGATABLE_PERMISSIONS)

/** One checkbox row of the issue-delegation form. */
export const DELEGATION_PERMISSION_OPTIONS: ReadonlyArray<{ value: DelegatablePermission; labelKey: string }> = [
  { value: 'analytics.read', labelKey: 'keys.delegationPermAnalytics' },
  { value: 'requests.read', labelKey: 'keys.delegationPermRequests' },
  { value: 'requests.read_payloads', labelKey: 'keys.delegationPermRequestsPayloads' },
  { value: 'lineage.read', labelKey: 'keys.delegationPermLineage' },
  { value: 'audit.read', labelKey: 'keys.delegationPermAudit' },
]

export type DelegationRowState = 'live' | 'revoked' | 'expired'

/** Label of a delegation row's state (the closed three-value vocabulary). */
export const DELEGATION_STATE_LABEL_KEY: Record<DelegationRowState, string> = {
  live: 'keys.activeStatus',
  revoked: 'keys.revokedStatus',
  expired: 'keys.delegationExpired',
}

// Comma-separated MCP grant input → trimmed non-empty names.
export function parseGrantList(raw: string): string[] {
  return raw.split(',').map(s => s.trim()).filter(Boolean)
}

export type ParseOk<V> = { ok: true; value: V }
export type ParseIssue = {
  ok: false
  field: 'name' | 'ttl' | 'budget' | 'permissions' | 'subjectType'
  reason: 'required' | 'invalid'
}
export type ParseResult<V> = ParseOk<V> | ParseIssue

export interface DelegateChildDraft {
  name: string
  ttl: TtlDraft
  budget: string
  grants: string
}

export interface DelegateChildInput {
  name: string
  ttlSeconds: number
  budgetCents?: number
  mcpGrants: string[]
}

// Money as typed: digits with at most two decimals (one decimal comma
// tolerated, the whole part optional). Exponent, sign, hex, "Infinity" and
// "NaN" spellings never match, so no float step can round an amount or
// overflow it.
const MONEY = /^(\d*)(?:[.,](\d{1,2}))?$/

/**
 * Largest daily cap (cents) the wire can carry exactly: above it a JS
 * number is no longer an exact integer.
 */
export const MAX_DELEGATE_BUDGET_CENTS = Number.MAX_SAFE_INTEGER

// The budget field → cents. Blank stays unset; the cents are whole-number
// arithmetic (no multiplication of a parsed float) and must be a positive
// safe integer: JSON carries Infinity and NaN as null, and a null
// budget_caps is a cap-less child.
export function parseBudgetCents(raw: string): ParseResult<number | undefined> {
  const text = raw.trim()
  if (text === '') return { ok: true, value: undefined }
  const m = MONEY.exec(text)
  if (m === null) return { ok: false, field: 'budget', reason: 'invalid' }
  const cents = Number(m[1]) * 100 + Number((m[2] ?? '').padEnd(2, '0'))
  if (cents < 1 || cents > MAX_DELEGATE_BUDGET_CENTS) return { ok: false, field: 'budget', reason: 'invalid' }
  return { ok: true, value: cents }
}

// The delegate-child form as the POST /api/agent-keys/delegate wire input.
// An empty budget stays unset; the amount is entered in currency and sent
// in cents.
export function parseDelegateChildDraft(raw: DelegateChildDraft): ParseResult<DelegateChildInput> {
  const name = raw.name.trim()
  if (name === '') return { ok: false, field: 'name', reason: 'required' }

  const ttlSeconds = parseTtlSeconds(raw.ttl.amount, raw.ttl.unit, MAX_DELEGATE_TTL_SECONDS)
  if (ttlSeconds === null) return { ok: false, field: 'ttl', reason: 'invalid' }

  const budget = parseBudgetCents(raw.budget)
  if (!budget.ok) return budget

  return {
    ok: true,
    value: { name, ttlSeconds, budgetCents: budget.value, mcpGrants: parseGrantList(raw.grants) },
  }
}

export interface DelegationIssueDraft {
  permissions: string[]
  ttl: TtlDraft
  subjectType: string
}

export interface DelegationIssueInput {
  permissions: string[]
  ttlSeconds: number
  subjectType: 'agent' | 'ci'
}

// The issue-delegation form as the POST /api/agent-keys/{id}/delegations
// wire input. An unknown subject type is an error, never a default.
export function parseDelegationIssueDraft(raw: DelegationIssueDraft): ParseResult<DelegationIssueInput> {
  const permissions = raw.permissions.map(p => p.trim()).filter(p => p !== '')
  if (permissions.length === 0) return { ok: false, field: 'permissions', reason: 'required' }
  if (!permissions.every(p => DELEGATABLE_PERMISSION_SET.has(p))) {
    return { ok: false, field: 'permissions', reason: 'invalid' }
  }

  const subjectType = raw.subjectType === 'agent' || raw.subjectType === 'ci' ? raw.subjectType : undefined
  if (subjectType === undefined) return { ok: false, field: 'subjectType', reason: 'invalid' }

  const ttlSeconds = parseTtlSeconds(raw.ttl.amount, raw.ttl.unit, MAX_DELEGATION_TTL_SECONDS)
  if (ttlSeconds === null) return { ok: false, field: 'ttl', reason: 'invalid' }

  return { ok: true, value: { permissions, ttlSeconds, subjectType } }
}

// Revocation is the operator-visible fact: a revoked row reads as revoked
// even past expiry. An absent or unreadable expiry is not expiry — the
// server pins every TTL, so absence is not evidence of one.
export function delegationState(
  row: Pick<PrincipalDelegation, 'revoked_at'> & { expires_at?: string | null },
  now: number = Date.now(),
): DelegationRowState {
  if (row.revoked_at != null) return 'revoked'
  if (row.expires_at == null) return 'live'
  const expiresAt = Date.parse(row.expires_at)
  return Number.isFinite(expiresAt) && expiresAt <= now ? 'expired' : 'live'
}

// The signed-in admin's authority exactly as GET /api/me reports it. Null
// fields mean "unknown" (the endpoint did not answer): unknown rights stay
// open and the server remains the arbiter.
export interface DelegationViewer {
  id: string | null
  isRoot: boolean
  /** Permissions held on this organization; null while unknown. */
  orgPermissions: readonly string[] | null
}

export function delegationViewer(
  me: { id: string; is_root: boolean; organizations?: Array<{ id: string; permissions?: string[] }> } | null,
  org: string,
): DelegationViewer {
  if (me === null) return { id: null, isRoot: false, orgPermissions: null }
  return {
    id: me.id,
    isRoot: me.is_root,
    orgPermissions: me.organizations?.find(o => o.id === org)?.permissions ?? [],
  }
}

// The server issues only permissions the grantor's org role holds (the same
// role matrix /api/me reports); the platform root holds the whole subset.
export function canDelegatePermission(permission: string, viewer: DelegationViewer): boolean {
  if (viewer.isRoot || viewer.orgPermissions === null) return true
  return viewer.orgPermissions.includes(permission)
}

// The server lets only the original grantor or the platform root revoke.
export function canRevokeDelegation(
  row: Pick<PrincipalDelegation, 'grantor_id'>,
  viewer: DelegationViewer,
): boolean {
  if (viewer.isRoot || viewer.id === null) return true
  return row.grantor_id === viewer.id
}
