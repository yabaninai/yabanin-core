import { fetchJSON, postJSON } from './http.ts'
import type { RequestOptions } from './transport.ts'

export interface DimensionalComponent {
  event_id: string
  component_id: string
  request_id: string
  tenant_id: string
  meter: string
  unit: string
  quantity?: string | null
  precision: string
  method?: string
  factor_version?: string
}

export interface DimensionalPage {
  org_id: string
  tenant_id: string
  request_id?: string
  meter?: string
  unit?: string
  total: number
  components: DimensionalComponent[]
}

export interface DimensionalMeterUnitFilter {
  meter: string
  unit: string
}

function canonicalOrgId(org: string): string {
  let value = org
  if (/^urn:uuid:/i.test(value)) value = value.slice(9)
  else if (value.startsWith('{') || value.endsWith('}')) {
    if (!/^\{[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\}$/i.test(value)) {
      throw new Error('Invalid dimensional component organization')
    }
    value = value.slice(1, -1)
  }
  const uuid = value.replace(/-/g, '')
  if (!/^(?:[0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/i.test(value)) {
    throw new Error('Invalid dimensional component organization')
  }
  return `${uuid.slice(0, 8)}-${uuid.slice(8, 12)}-${uuid.slice(12, 16)}-${uuid.slice(16, 20)}-${uuid.slice(20)}`.toLowerCase()
}

export function hasNextDimensionalPage(total: number, page: number): boolean {
  return Number.isSafeInteger(total) && total > 0 && Number.isSafeInteger(page) && page > 0 && page < 1_000_000 && page * 50 < total
}

function validComponent(row: DimensionalComponent): boolean {
  return !!row && typeof row.meter === 'string' && typeof row.unit === 'string' &&
    typeof row.request_id === 'string' && typeof row.event_id === 'string' &&
    typeof row.component_id === 'string' && typeof row.precision === 'string' &&
    (row.quantity == null || typeof row.quantity === 'string')
}

function inScope(row: DimensionalComponent, org: string, request: string): boolean {
  return validComponent(row) && row.tenant_id === org && (!request || row.request_id === request)
}

function matchesMeterUnit(result: DimensionalPage, group?: DimensionalMeterUnitFilter): boolean {
  if (!group) return result.meter === undefined && result.unit === undefined
  return result.meter === group.meter && result.unit === group.unit &&
    result.components.every(row => row.meter === group.meter && row.unit === group.unit)
}

function hasPageEnvelope(result: DimensionalPage, org: string, request: string): boolean {
  return !!result && result.org_id === org && result.tenant_id === org &&
    result.request_id === (request || undefined) &&
    Number.isSafeInteger(result.total) && result.total >= 0 && Array.isArray(result.components)
}

function decodePage(result: DimensionalPage, org: string, request: string, group?: DimensionalMeterUnitFilter): DimensionalPage {
  const canonicalOrg = canonicalOrgId(org)
  if (!hasPageEnvelope(result, canonicalOrg, request) ||
      !result.components.every(row => inScope(row, canonicalOrg, request)) ||
      !matchesMeterUnit(result, group)) {
    throw new Error('Invalid dimensional component response')
  }
  return result
}

export async function fetchDimensionalComponents(org: string, request: string, page: number, opts?: RequestOptions & { group?: DimensionalMeterUnitFilter }): Promise<DimensionalPage> {
  const params = new URLSearchParams({ org_id: org, page: String(page), page_size: '50' })
  if (request) params.set('request_id', request)
  const { group, ...transport } = opts ?? {}
  if (group) {
    params.set('meter', group.meter)
    params.set('unit', group.unit)
  }
  const result = await fetchJSON<DimensionalPage>(`/admin/dimensions/components?${params}`, transport)
  return decodePage(result, org, request, group)
}

export interface DimensionalReportDefinition {
  request_id: string
  from: string
  to: string
}

export type DimensionalReportPage = DimensionalPage & DimensionalReportDefinition & { definition_version: 1 }

export async function saveDimensionalReport(org: string, definition: DimensionalReportDefinition): Promise<void> {
  const params = new URLSearchParams({ org_id: org })
  await postJSON(`/admin/dimensions/report-presets?${params}`, definition, 'PUT')
}

export async function fetchDimensionalReport(org: string, page: number, opts?: RequestOptions): Promise<DimensionalReportPage> {
  const params = new URLSearchParams({ org_id: org, page: String(page) })
  const result = await fetchJSON<DimensionalReportPage>(`/admin/dimensions/report-presets?${params}`, { ...opts, cache: 'no-store' })
  if (result?.definition_version !== 1 || !result.request_id || typeof result.request_id !== 'string' ||
      typeof result.from !== 'string' || typeof result.to !== 'string' ||
      !Array.isArray(result.components) || !result.components.every(validReportProvenance)) {
    throw new Error('Invalid saved dimensional report response')
  }
  decodePage(result, org, result.request_id)
  return result
}

function validReportProvenance(row: DimensionalComponent): boolean {
  return !!row && typeof row.method === 'string' && (row.factor_version === undefined || typeof row.factor_version === 'string')
}
