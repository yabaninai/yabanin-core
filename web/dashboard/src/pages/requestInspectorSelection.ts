import { ApiError } from '../api/transport.ts'
import { getRequestDetail, type RequestDetail } from '../api/requests.ts'
import type { RequestFlight } from '../lib/requestFlight.ts'
import type { RequestSelection, RequestViewState } from '../lib/viewState.ts'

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

// The drawer follows the URL: a carried selection waits for results, and only
// a confirmed absence closes it. A URL without a selected row derives ''.
export function inspectorTargetId(view: RequestViewState['view'], selected: RequestSelection | undefined,
  missing: boolean): string {
  return view === 'inspector' && selected && !missing ? selected.id : ''
}

export function checkRequestSelection(previous: SelectionCheck | null, filtersKey: string, target: string,
  match: boolean): SelectionCheck {
  if (previous?.target !== target) return { filtersKey, target, status: match ? 'matched' : 'deep-link' }
  // The first page alone cannot disprove a fresh deep link, but a carried
  // selection must be checked against the new results before showing detail.
  if (previous.filtersKey !== filtersKey) return { filtersKey, target, status: match ? 'matched' : 'pending' }
  return match && previous.status !== 'matched' ? { ...previous, status: 'matched' } : previous
}

export function selectionIsMissing(check: SelectionCheck, hasResult: boolean, match: boolean): boolean {
  return hasResult && !match && check.status !== 'deep-link'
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
