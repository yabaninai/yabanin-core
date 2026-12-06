import { fetchJSON } from './http.ts'
import type { RequestOptions } from './transport.ts'

export interface DimensionalComponent {
  event_id: string
  component_id: string
  request_id: string
  meter: string
  unit: string
  quantity?: string | null
  precision: string
}

export interface DimensionalPage {
  org_id: string
  tenant_id: string
  request_id?: string
  components: DimensionalComponent[]
}

function validComponent(row: DimensionalComponent): boolean {
  return !!row && typeof row.meter === 'string' && typeof row.unit === 'string' &&
    typeof row.request_id === 'string' && typeof row.event_id === 'string' &&
    typeof row.component_id === 'string' && typeof row.precision === 'string' &&
    (row.quantity == null || typeof row.quantity === 'string')
}

export async function fetchDimensionalComponents(org: string, request: string, page: number, opts?: RequestOptions): Promise<DimensionalPage> {
  const params = new URLSearchParams({ org_id: org, page: String(page), page_size: '50' })
  if (request) params.set('request_id', request)
  const result = await fetchJSON<DimensionalPage>(`/admin/dimensions/components?${params}`, opts)
  if (!result || typeof result.org_id !== 'string' || typeof result.tenant_id !== 'string' || !Array.isArray(result.components)) {
    throw new Error('Invalid dimensional component response')
  }
  if (!result.components.every(validComponent)) throw new Error('Invalid dimensional component response')
  return result
}
