import { INSPECT_PARAM, INSPECT_ROW_PARAM } from './inspectUrl.ts'
import { isPeriodPreset, type PeriodPreset } from './periodPresets.ts'

// The shell loads this module at startup, so it must stay free of the YQL
// parser: parseViewState and its query reading live in viewStateQuery.ts.
export const REQUEST_VIEW_ROUTE = '#requests-explorer'
export const SELECTED_REQUEST_PARAM = 'selected'
const REQUEST_SELECTION_PARAMS = [INSPECT_PARAM, SELECTED_REQUEST_PARAM, INSPECT_ROW_PARAM]

export type ViewWindow =
  | { period: Exclude<PeriodPreset, 'custom'> }
  | { period: 'custom'; from: string; to: string }

export interface ViewScope {
  org?: string
  window?: ViewWindow
}

export type RequestView = 'table' | 'inspector'

export interface RequestSelection {
  id: string
  rowKeys: string[]
}

export interface RequestViewState extends ViewScope {
  query: string
  view: RequestView
  selected?: RequestSelection
}

/** Null marks a rejected filter, not an unfiltered read. */
export type ParsedRequestView = Omit<RequestViewState, 'query'> & { query: string | null }

export function splitViewHash(hash: string): { route: string; params: URLSearchParams } {
  const cut = hash.indexOf('?')
  if (cut < 0) return { route: hash, params: new URLSearchParams() }
  return { route: hash.slice(0, cut), params: new URLSearchParams(hash.slice(cut + 1)) }
}

export function singleParam(params: URLSearchParams, key: string): string | undefined {
  const values = params.getAll(key)
  return values.length === 1 ? values[0] : undefined
}

export function isViewResourceId(value: string): boolean {
  return value.trim() === value && value !== '.' && value !== '..' && !/[\p{Cc}\p{Cs}\uFFFD]/u.test(value)
}

export function readViewOrg(params: URLSearchParams): string | undefined {
  if (!params.has('org')) return undefined
  const org = singleParam(params, 'org') ?? ''
  // An invalid explicit org must not fall through to a remembered tenant.
  return isViewResourceId(org) ? org : ''
}

function timestampNanos(value: string): bigint | undefined {
  const parts = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})$/.exec(value)
  if (!parts) return undefined
  const [, seconds, fraction = '', zone] = parts
  const day = value.slice(0, 10)
  const midnight = new Date(`${day}T00:00:00Z`)
  if (!Number.isFinite(midnight.getTime()) || midnight.toISOString().slice(0, 10) !== day) return undefined
  if (value.slice(11, 13) === '24') return undefined
  const milliseconds = Date.parse(seconds + zone)
  if (!Number.isFinite(milliseconds)) return undefined
  // Go's RFC3339 parser truncates fractional seconds to nine digits.
  return BigInt(milliseconds) * 1_000_000n + BigInt(fraction.slice(0, 9).padEnd(9, '0'))
}

export function pinnedViewWindow(from: string, to: string): Extract<ViewWindow, { period: 'custom' }> | undefined {
  const start = timestampNanos(from)
  const end = timestampNanos(to)
  if (start === undefined || end === undefined || start >= end) return undefined
  return { period: 'custom', from, to }
}

export function readViewWindow(params: URLSearchParams): ViewWindow | undefined {
  const pinned = pinnedViewWindow(singleParam(params, 'from') ?? '', singleParam(params, 'to') ?? '')
  if (pinned) return pinned
  const period = singleParam(params, 'period')
  return isPeriodPreset(period) ? { period } : undefined
}

function writeViewWindow(params: URLSearchParams, window: ViewWindow): void {
  if (window.period === 'custom') {
    params.set('from', window.from)
    params.set('to', window.to)
  } else {
    params.set('period', window.period)
  }
}

export function serializeViewState(state: ParsedRequestView, base?: URLSearchParams): URLSearchParams {
  const params = new URLSearchParams(base)
  clearRequestSelection(params)
  for (const key of ['org', 'period', 'from', 'to']) params.delete(key)
  if (state.org !== undefined) params.set('org', state.org)
  if (state.window) writeViewWindow(params, state.window)
  // A view switch must not clear a rejected query and silently widen the list.
  if (state.query !== null) {
    params.delete('query')
    writeViewQuery(params, state.query)
  }
  params.set('view', state.view)
  writeSelection(params, state.view, state.selected)
  return params
}

export function writeViewQuery(params: URLSearchParams, query: string): void {
  params.delete('model')
  params.delete('task')
  if (query) params.set('query', query)
  else params.delete('query')
}

export function clearRequestSelection(params: URLSearchParams): void {
  for (const key of REQUEST_SELECTION_PARAMS) params.delete(key)
  params.delete('view')
}

export function navigationHash(hash: string, page: string): string {
  const target = `#${page}`
  const { route, params } = splitViewHash(hash)
  if (route === target) return hash
  if (route !== REQUEST_VIEW_ROUTE && target !== REQUEST_VIEW_ROUTE) return target + hash.slice(route.length)
  // Scope travels across pages; a view and its selected row belong to one route.
  clearRequestSelection(params)
  return params.size ? `${target}?${params}` : target
}

function writeSelection(params: URLSearchParams, view: RequestView, selected: RequestSelection | undefined): void {
  if (!selected) return
  params.set(view === 'inspector' ? INSPECT_PARAM : SELECTED_REQUEST_PARAM, `request:${selected.id}`)
  for (const key of selected.rowKeys) params.append(INSPECT_ROW_PARAM, key)
}
