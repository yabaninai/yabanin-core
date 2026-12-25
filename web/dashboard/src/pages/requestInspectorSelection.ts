import { ApiError } from '../api/transport.ts'
import { getRequestDetail, type RequestDetail } from '../api/requests.ts'
import type { RequestFlight } from '../lib/requestFlight.ts'

export type DetailFailure = 'not-found' | 'failed'

export interface DrawerResult<T> {
  selection: string
  detail: T | null
  failure: DetailFailure | null
}

export interface SelectionCheck {
  filtersKey: string
  target: string
  status: 'deep-link' | 'pending' | 'matched'
}

// `carried` distinguishes an in-app carried selection (filter/scope change
// while the drawer is open) from a traversal-arrived one (Back/Forward,
// pasted link): a carried selection must be re-checked against the new
// results, while an arrived URL keeps its deep-link rights and loads by
// physical row key even when the list below cannot show it.
export function checkRequestSelection(previous: SelectionCheck | null, filtersKey: string, target: string | undefined,
  match: boolean, carried = true): SelectionCheck | null {
  if (target === undefined) return null
  if (previous?.target !== target) return { filtersKey, target, status: match ? 'matched' : 'deep-link' }
  // The first page alone cannot disprove a fresh deep link, but a carried
  // selection must be checked against the new results before showing detail.
  if (previous.filtersKey !== filtersKey) {
    if (!carried) return { filtersKey, target, status: 'deep-link' }
    return { filtersKey, target, status: match ? 'matched' : 'pending' }
  }
  return match && previous.status !== 'matched' ? { ...previous, status: 'matched' } : previous
}

export function selectionIsMissing(check: SelectionCheck | null, hasResult: boolean, match: boolean): boolean {
  return check !== null && hasResult && !match && check.status !== 'deep-link'
}

export function detailFailure(error: unknown): DetailFailure {
  return error instanceof ApiError && error.status === 404 ? 'not-found' : 'failed'
}

export async function readDrawerDetail(read: RequestFlight, org: string, id: string, rowKeys: string[],
  selection: string, publish: (result: DrawerResult<RequestDetail>) => void) {
  try {
    const detail = await getRequestDetail(org, id, { signal: read.signal }, rowKeys)
    if (read.current()) publish({ selection, detail, failure: null })
  } catch (error) {
    if (read.current()) publish({ selection, detail: null, failure: detailFailure(error) })
  }
}

export function selectedDrawerDetail<T>(selection: string, result: {
  selection: string
  detail: T | null
  failure?: DetailFailure | null
} | null) {
  if (!result || result.selection !== selection) return { detail: null, loading: true, failure: null }
  return { detail: result.detail, loading: false, failure: result.failure ?? null }
}
