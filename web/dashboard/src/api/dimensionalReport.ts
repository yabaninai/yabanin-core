import { fetchJSON } from './http.ts'

export const dimensionalSlices = ['request', 'model', 'provider', 'day', 'meter'] as const

interface ReportAmount {
  quantity: string | null
  unit: string
  coverage: 'exact' | 'estimated' | 'unknown'
}

interface ReportGroup extends ReportAmount { key: string | null }

export interface DimensionalReport {
  org_id: string
  tenant_id: string
  meter: string
  unit: string
  slice: typeof dimensionalSlices[number]
  from: string
  to: string
  group_key?: string
  pool?: string
  page: number
  page_size: number
  total_groups: number
  attribution_basis?: 'visible_history_correlation'
  groups: ReportGroup[]
  allocation?: { total: ReportAmount; shares: ReportGroup[]; unallocated: ReportAmount }
}

function object(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function amount(value: unknown, unit: unknown): value is ReportAmount {
  if (!object(value) || value.unit !== unit) return false
  if (value.coverage === 'unknown') return value.quantity === null
  if (value.coverage !== 'exact' && value.coverage !== 'estimated') return false
  return typeof value.quantity === 'string' && /^\d+(\.\d{1,18})?$/.test(value.quantity)
}

function groups(value: unknown, unit: string): value is ReportGroup[] {
  return Array.isArray(value) && value.every(row =>
    object(row) && (row.key === null || typeof row.key === 'string') && amount(row, unit))
}

function sameScope(body: Record<string, unknown>, params: URLSearchParams): boolean {
  return ['org_id', 'meter', 'unit', 'slice', 'group_key', 'pool'].every(key =>
    (body[key] ?? null) === params.get(key)) &&
    body.tenant_id === (params.get('tenant_id') ?? params.get('org_id')) &&
    body.page === Number(params.get('page') ?? 1) &&
    body.page_size === Number(params.get('page_size') ?? 50)
}

function validCounts(body: Record<string, unknown>): boolean {
  return count(body.page_size, 1, 100) && count(body.total_groups, 1, 10_032)
}

function count(value: unknown, min: number, max: number): boolean {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= min && value <= max
}

function validAllocation(body: Record<string, unknown>, unit: string): boolean {
  if (body.pool === undefined) return body.allocation === undefined
  const a = body.allocation
  return object(a) && amount(a.total, unit) && groups(a.shares, unit) && amount(a.unallocated, unit)
}

function instantKey(value: unknown): string | undefined {
  if (typeof value !== 'string') return
  const parts = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)$/.exec(value)
  if (!parts) return
  const seconds = Date.parse(parts[1] + parts[3])
  if (!Number.isFinite(seconds)) return
  return `${seconds}:${(parts[2] ?? '').padEnd(9, '0')}`
}

function validWindow(body: Record<string, unknown>, params: URLSearchParams): boolean {
  return ['from', 'to'].every(key => {
    const bound = instantKey(body[key])
    return bound !== undefined && bound === instantKey(params.get(key))
  })
}

export async function fetchDimensionalReport(params: URLSearchParams, signal: AbortSignal): Promise<DimensionalReport> {
  const body = await fetchJSON<unknown>(`/admin/dimensions/report?${params}`, { signal, cache: 'no-store' })
  if (!object(body) || !sameScope(body, params) || !validWindow(body, params) || !validCounts(body)) {
    throw new Error('Invalid dimensional report scope')
  }
  if (typeof body.unit !== 'string' || !groups(body.groups, body.unit) || !validAllocation(body, body.unit)) {
    throw new Error('Invalid dimensional report quantities')
  }
  if (!validAttribution(body)) throw new Error('Invalid dimensional report attribution basis')
  return body as unknown as DimensionalReport
}

function validAttribution(body: Record<string, unknown>): boolean {
  if (body.slice === 'model' || body.slice === 'provider') {
    return body.attribution_basis === 'visible_history_correlation'
  }
  return body.attribution_basis === undefined
}
