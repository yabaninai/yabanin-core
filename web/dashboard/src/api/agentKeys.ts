// unchanged).

import { sendMutation, type RequestOptions } from './transport.ts'
import { fetchJSON, postJSON } from './http.ts'

export interface AgentKey {
  id: string
  org_id: string
  name: string
  active: boolean
  created_at: string
  revoked_at?: string | null
  // Delegation lineage; a root key omits all three (server omitempty).
  parent_id?: string | null
  expires_at?: string | null
  daily_limit_cents?: number | null
}

export interface AgentBudget {
  agent_id: string
  daily_limit_cents: number
  updated_at: string
}

export async function listAgentKeys(orgId: string, opts?: RequestOptions): Promise<AgentKey[]> {
  // The server answers {"data": [...]} ("data": null for an org without
  // keys). Anything that is not an array of rows reads as empty — never
  // fake rows.
  const result = await fetchJSON<AgentKey[] | { data?: AgentKey[] | null }>(`/agent-keys?org_id=${encodeURIComponent(orgId)}`, opts)
  if (Array.isArray(result)) return result
  if (Array.isArray(result?.data)) return result.data
  return []
}

export interface AgentProfile {
  id: string
  org_id: string
  name: string
  tier_hint: string
  mcp_grants: string[]
  budget_cap_cents: number | null
  guard_mode: string
  created_at: string
  updated_at: string
}

export interface CreateAgentProfileInput {
  name: string
  tier_hint?: string
  mcp_grants?: string[]
  budget_cap_cents?: number | null
  guard_mode?: string
}

export async function listAgentProfiles(orgId: string, opts?: RequestOptions): Promise<AgentProfile[]> {
  const result = await fetchJSON<{ data: AgentProfile[] }>(`/agent-profiles?org_id=${encodeURIComponent(orgId)}`, opts)
  return Array.isArray(result?.data) ? result.data : []
}

export async function createAgentProfile(orgId: string, input: CreateAgentProfileInput, opts?: RequestOptions): Promise<AgentProfile> {
  return postJSON<AgentProfile>(`/agent-profiles`, { org_id: orgId, ...input }, 'POST', opts)
}

export async function updateAgentProfile(id: string, input: Partial<CreateAgentProfileInput>, opts?: RequestOptions): Promise<AgentProfile> {
  return postJSON<AgentProfile>(`/agent-profiles/${encodeURIComponent(id)}`, input, 'PUT', opts)
}

export async function deleteAgentProfile(id: string, opts?: RequestOptions): Promise<void> {
  await postJSON(`/agent-profiles/${encodeURIComponent(id)}`, {}, 'DELETE', opts)
}

// createAgentKey optionally issues the key "on a profile": the key
// then inherits the profile's tier hint, budget cap, and MCP grants.
export interface CreateAgentKeyResponse {
  key: string
  key_id: string
  name: string
  org_id: string
  active: boolean
  profile_id?: string
  profile_name?: string
  tier_hint?: string
  guard_mode?: string
  inherited_mcp_grants?: string[]
}

export async function createAgentKey(name: string, orgId: string, profileId?: string, opts?: RequestOptions): Promise<CreateAgentKeyResponse> {
  return postJSON<CreateAgentKeyResponse>(`/agent-keys`, { name, org_id: orgId, ...(profileId ? { profile_id: profileId } : {}) }, 'POST', opts)
}

// The org scope travels in the query, as on every agent-key route: the
// org-permission gate reads it before the handler, which takes the key from
// the path and reads no body. For a non-root caller a key outside that org
// is the same 404 as a missing one; root reaches every org.
export async function revokeAgentKey(id: string, orgId: string, opts?: RequestOptions): Promise<void> {
  await postJSON(`/agent-keys/${encodeURIComponent(id)}/revoke?org_id=${encodeURIComponent(orgId)}`, {}, 'POST', opts)
}

export async function getAgentBudget(agentId: string, opts?: RequestOptions): Promise<AgentBudget> {
  return fetchJSON<AgentBudget>(`/agent-keys/${encodeURIComponent(agentId)}/budget`, opts)
}

export async function upsertAgentBudget(agentId: string, dailyLimitCents: number, opts?: RequestOptions): Promise<AgentBudget> {
  return postJSON<AgentBudget>(`/agent-keys/${encodeURIComponent(agentId)}/budget`, { daily_limit_cents: dailyLimitCents }, 'PUT', opts)
}

export async function deleteAgentBudget(agentId: string, opts?: RequestOptions): Promise<void> {
  const outcome = await sendMutation(`/api/agent-keys/${encodeURIComponent(agentId)}/budget`, { method: 'DELETE' }, opts)
  if (!outcome.ok) throw outcome.error
}

// ===== Delegated child keys + principal delegation chain =====
// RequireOrgPermission (roles_authz.go) gates every route here on the org
// resolved from the ?org_id= query — never the body — and 400s a non-root
// caller without it. Delegate/issue keep org_id in the body as well: root
// passes the gate and its handler scope is read from there.

// Route TTL maxima in raw seconds: the delegate handler's maxTTLSeconds
// (services/admin/handlers/agentkeys.go) and adminstore.MaxPrincipalDelegationTTL.
export const MAX_DELEGATE_TTL_SECONDS = 90 * 24 * 3_600
export const MAX_DELEGATION_TTL_SECONDS = 30 * 24 * 3_600

// POST /api/agent-keys/delegate issues a CHILD key under an active ROOT
// parent: the child's MCP grants are the requested set intersected with the
// parent's enabled grants, and the plaintext key is returned exactly once.
export interface DelegateAgentKeyInput {
  /** The issuing ROOT parent agent key id. */
  parentAgent: string
  name: string
  /** TTL in seconds: a positive integer of at most 90 days. */
  ttlSeconds: number
  /** Optional daily spend cap in cents; a positive integer when set. */
  budgetCents?: number
  /** Optional MCP server names (the server intersects with the parent's). */
  mcpGrants?: string[]
}

// A wire number that has to arrive as an exact positive integer. Anything
// else is refused before a request exists: JSON carries Infinity and NaN as
// null — and a null budget_caps is a cap-less child — and rounds an integer
// beyond the safe range. The parent's headroom stays the server's to
// enforce and to report.
function positiveInteger(value: number, field: string): number {
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new Error(`${field} must be a positive integer`)
  }
  return value
}

// A TTL is additionally bounded by its route, here and not only on the
// server: the principal-delegation handler multiplies the seconds into a
// signed duration BEFORE it compares, so a large safe integer can wrap back
// into range and store another expiry than the one requested.
function ttlSeconds(value: number, field: string, maxSeconds: number): number {
  positiveInteger(value, field)
  if (value > maxSeconds) {
    throw new Error(`${field} must be a positive integer of at most ${maxSeconds} seconds`)
  }
  return value
}

export interface DelegatedAgentKeyResponse {
  key: string
  key_id: string
  name: string
  org_id: string
  parent_agent: string
  active: boolean
  expires_at: string
  /** Null when the delegation carries no budget cap. */
  daily_limit_cents: number | null
  /** The effective grants (requested ∩ the parent's), never null. */
  mcp_grants: string[]
}

export async function delegateAgentKey(
  orgId: string,
  input: DelegateAgentKeyInput,
  opts?: RequestOptions,
): Promise<DelegatedAgentKeyResponse> {
  return postJSON<DelegatedAgentKeyResponse>(
    `/agent-keys/delegate?org_id=${encodeURIComponent(orgId)}`,
    {
      parent_agent: input.parentAgent,
      name: input.name,
      ttl: ttlSeconds(input.ttlSeconds, 'ttl', MAX_DELEGATE_TTL_SECONDS),
      // An unset cap must stay absent: the server reads 0 as invalid.
      ...(input.budgetCents !== undefined ? { budget_caps: positiveInteger(input.budgetCents, 'budget_caps') } : {}),
      mcp_grants: input.mcpGrants ?? [],
      org_id: orgId,
    },
    'POST',
    opts,
  )
}

// One link of the principal delegation chain: a human grantor (an org admin
// or the platform root) lends a bounded read-only permission subset to an
// agent/CI subject. Access exists only while the row is live.
export interface PrincipalDelegation {
  id: string
  org_id: string
  grantor_type: 'admin' | 'root'
  grantor_id: string
  subject_type: 'agent' | 'ci'
  subject_id: string
  permissions: string[]
  expires_at: string
  created_at: string
  /** Absent until the delegation is revoked (the server omits a null stamp). */
  revoked_at?: string
}

const DELEGATION_ROW_STRING_FIELDS = [
  'id', 'org_id', 'grantor_id', 'subject_id', 'expires_at', 'created_at',
] as const

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function isPrincipalDelegation(value: unknown): value is PrincipalDelegation {
  if (!isRecord(value)) return false
  return DELEGATION_ROW_STRING_FIELDS.every(field => typeof value[field] === 'string')
    && (value.grantor_type === 'admin' || value.grantor_type === 'root')
    && (value.subject_type === 'agent' || value.subject_type === 'ci')
    && Array.isArray(value.permissions)
    && value.permissions.every(permission => typeof permission === 'string')
    && (value.revoked_at === undefined || typeof value.revoked_at === 'string')
}

export async function listAgentKeyDelegations(
  agentKeyId: string,
  orgId: string,
  opts?: RequestOptions,
): Promise<PrincipalDelegation[]> {
  const result: unknown = await fetchJSON<unknown>(
    `/agent-keys/${encodeURIComponent(agentKeyId)}/delegations?org_id=${encodeURIComponent(orgId)}`,
    opts,
  )
  if (!isRecord(result) || !Array.isArray(result.data) || !result.data.every(isPrincipalDelegation)) {
    throw new Error('Invalid agent-key delegation list response')
  }
  return result.data
}

export interface IssueDelegationInput {
  /** Non-empty subset of the delegatable permissions. */
  permissions: string[]
  /** TTL in seconds: a positive integer of at most 30 days. */
  ttlSeconds: number
  /** 'agent' (the server default) or 'ci'. */
  subjectType?: 'agent' | 'ci'
}

export async function issueAgentKeyDelegation(
  agentKeyId: string,
  orgId: string,
  input: IssueDelegationInput,
  opts?: RequestOptions,
): Promise<PrincipalDelegation> {
  return postJSON<PrincipalDelegation>(
    `/agent-keys/${encodeURIComponent(agentKeyId)}/delegations?org_id=${encodeURIComponent(orgId)}`,
    {
      org_id: orgId,
      permissions: input.permissions,
      ttl_seconds: ttlSeconds(input.ttlSeconds, 'ttl_seconds', MAX_DELEGATION_TTL_SECONDS),
      ...(input.subjectType !== undefined ? { subject_type: input.subjectType } : {}),
    },
    'POST',
    opts,
  )
}

// The org scope travels in the query: the revoke handler reads no body.
export async function revokeAgentKeyDelegation(
  agentKeyId: string,
  delegationId: string,
  orgId: string,
  opts?: RequestOptions,
): Promise<void> {
  await postJSON<{ status: string }>(
    `/agent-keys/${encodeURIComponent(agentKeyId)}/delegations/${encodeURIComponent(delegationId)}/revoke?org_id=${encodeURIComponent(orgId)}`,
    {},
    'POST',
    opts,
  )
}
