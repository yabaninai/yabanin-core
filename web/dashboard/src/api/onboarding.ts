// Membership is checked against the query on both verbs. Progress is a hint:
// denied or unavailable persistence must not prevent the wizard from rendering.

import { fetchJSON, postJSON } from './http.ts'
import type { RequestOptions } from './transport.ts'

export interface OrgOnboarding {
  org_id: string
  completed: boolean
  skipped: boolean
}

export type OnboardingMark = { completed: true; skipped?: false } | { skipped: true; completed?: false }

// A fresh organization echoes the query; stored rows return PostgreSQL's UUID spelling.
function matchesOrg(selected: string, returned: unknown): boolean {
  if (returned === selected) return true
  const storedUUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
  if (typeof returned !== 'string' || !storedUUID.test(returned)) return false
  const id = selected.toLowerCase()
  return id === returned || id === returned.replace(/-/g, '') || id === `{${returned}}` || id === `urn:uuid:${returned}`
}

/** null = state unknown (persistence unavailable or the read failed). */
export async function getOrgOnboarding(orgId: string, opts?: RequestOptions): Promise<OrgOnboarding | null> {
  try {
    if (!orgId.trim()) return null
    const state = await fetchJSON<OrgOnboarding>(`/me/onboarding?org_id=${encodeURIComponent(orgId)}`, opts)
    if (typeof state?.completed !== 'boolean' || typeof state?.skipped !== 'boolean') return null
    if (!matchesOrg(orgId, state.org_id)) return null
    return state
  } catch {
    return null
  }
}

/** False means persistence was not confirmed, not that the write is safe to replay. */
export async function markOrgOnboarding(orgId: string, mark: OnboardingMark, opts?: RequestOptions): Promise<boolean> {
  try {
    if (!orgId.trim()) return false
    const result = await postJSON<{ status: string }>(
      `/me/onboarding?org_id=${encodeURIComponent(orgId)}`,
      { completed: mark.completed === true, skipped: mark.skipped === true },
      'POST', opts,
    )
    return result?.status === 'ok'
  } catch {
    return false
  }
}
