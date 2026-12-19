import type { OrgPolicyPack } from '../../api/orgSettings.ts'

function normalizeRegion(region: string | undefined): string {
  return typeof region === 'string' ? region.trim().toLowerCase() : ''
}

function hasOrgScope(org: string, row: OrgPolicyPack): boolean {
  return row.org_id === undefined ||
    (typeof row.org_id === 'string' && row.org_id.toLowerCase() === org.toLowerCase())
}

function isActiveInRegion(row: OrgPolicyPack, region: string): boolean {
  return row.enabled === true && normalizeRegion(row.region) === region
}

function hasRecordIdentity(row: OrgPolicyPack): boolean {
  return Boolean(row.id?.trim() && row.pack_id?.trim())
}

function matchesSnapshot(row: OrgPolicyPack, current: OrgPolicyPack): boolean {
  return row.id === current.id &&
    row.pack_id === current.pack_id &&
    row.updated_at === current.updated_at &&
    row.version === current.version &&
    row.enabled === current.enabled
}

export function packAddState(
  org: string, rows: readonly OrgPolicyPack[] | null, loading: boolean, error: string, region: string,
): 'unavailable' | 'exists' | 'ready' {
  const target = normalizeRegion(region)
  if (!org.trim() || loading || error !== '' || rows === null || !target) return 'unavailable'
  if (!rows.every((row) => hasOrgScope(org, row) && normalizeRegion(row.region) !== '')) return 'unavailable'
  return rows.some((row) => isActiveInRegion(row, target)) ? 'exists' : 'ready'
}

export function packRecordMatches(
  org: string, row: OrgPolicyPack, rows: readonly OrgPolicyPack[] | null,
): boolean {
  const region = normalizeRegion(row.region)
  if (rows === null || !org.trim() || !region || !hasRecordIdentity(row) || !hasOrgScope(org, row)) return false
  if (!rows.every((candidate) => hasOrgScope(org, candidate))) return false
  const [current, duplicate] = rows.filter((candidate) => isActiveInRegion(candidate, region))
  return current !== undefined && duplicate === undefined && matchesSnapshot(row, current)
}

export function canDisablePack(
  org: string, row: OrgPolicyPack, rows: readonly OrgPolicyPack[] | null,
): row is OrgPolicyPack & { id: string; updated_at: string } {
  return Boolean(row.id && row.updated_at?.trim()) && packRecordMatches(org, row, rows)
}
