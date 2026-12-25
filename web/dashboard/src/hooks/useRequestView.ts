import { useLayoutEffect, useMemo, useSyncExternalStore } from 'react'
import { readGlobalScope, scopeKey, subscribeGlobalScope, type GlobalScopeState } from '../lib/globalScope.ts'
import { parseYQL } from '../lib/queryLang.ts'
import { createRequestFlight } from '../lib/requestFlight.ts'
import { announceHashWrite, currentHashIsAppWrite } from '../lib/urlProvenance.ts'
import {
  clearRequestSelection, isViewResourceId, REQUEST_VIEW_ROUTE, serializeViewState, splitViewHash, writeViewQuery,
  type ParsedRequestView, type RequestSelection, type ViewWindow,
} from '../lib/viewState.ts'
import { parseViewState } from '../lib/viewStateQuery.ts'

const VIEW_WRITE = 'request-view-write'

function currentHash(): string {
  return typeof window === 'undefined' ? '' : window.location.hash
}

export function subscribeRequestView(adopt: () => void): () => void {
  const target = window
  // Adopt the arriving scope before reading its selection on traversal.
  const stopScope = subscribeGlobalScope(adopt)
  target.addEventListener('popstate', adopt)
  target.addEventListener('hashchange', adopt)
  target.addEventListener(VIEW_WRITE, adopt)
  return () => {
    target.removeEventListener('popstate', adopt)
    target.removeEventListener('hashchange', adopt)
    target.removeEventListener(VIEW_WRITE, adopt)
    stopScope()
  }
}

export type RequestViewSnapshot = Readonly<{ hash: string }>

let viewSnapshot: RequestViewSnapshot | null = null

// The page store snapshot as useSyncExternalStore reads it. Two facts shape
// it. First, traversal can restore a hash the page already rendered (Back
// after an in-app write), and React re-syncs its recorded snapshot only in a
// commit's passive effect, so a raw hash snapshot would let a stale recorded
// value that equals the restored hash silently drop the render. The snapshot
// is therefore an identity-stable object per hash string: every hash change
// materializes a NEW object, so the recorded value — however stale — fails
// the identity check and the render is delivered. Second, a traversal can
// land while no page-store subscriber is mounted (cross-route Back), so the
// cache must follow the location's hash, not the document. Notifications
// that do not change the hash return the identical object and stay no-ops,
// exactly as the raw-hash comparison behaved.
export function readRequestViewSnapshot(): RequestViewSnapshot {
  const hash = currentHash()
  if (viewSnapshot === null || viewSnapshot.hash !== hash) {
    viewSnapshot = Object.freeze({ hash })
  }
  return viewSnapshot
}

export function useRequestView() {
  const snapshot = useSyncExternalStore(subscribeRequestView, readRequestViewSnapshot, readRequestViewSnapshot)
  return useMemo(() => {
    const { route, params } = splitViewHash(snapshot.hash)
    return parseViewState(route === REQUEST_VIEW_ROUTE ? params : new URLSearchParams())
  }, [snapshot.hash])
}

export function requestFiltersKey(scope: GlobalScopeState, query: ParsedRequestView['query']): string {
  return JSON.stringify([scopeKey(scope), query])
}

// The list follows scope and filters only; a detail read also follows the view and its physical row.
export function requestDetailKey(filtersKey: string, view: ParsedRequestView['view'],
  selected: RequestSelection | undefined): string {
  return JSON.stringify([filtersKey, view, selected?.id, selected?.rowKeys])
}

export function readRequestListKey(): string {
  const { route, params } = splitViewHash(currentHash())
  if (route !== REQUEST_VIEW_ROUTE) return ''
  return requestFiltersKey(readGlobalScope(), parseViewState(params).query)
}

export function readRequestDetailKey(): string {
  const { route, params } = splitViewHash(currentHash())
  if (route !== REQUEST_VIEW_ROUTE) return ''
  const { view, query, selected } = parseViewState(params)
  return requestDetailKey(requestFiltersKey(readGlobalScope(), query), view, selected)
}

export function createRequestViewFlight(key: string, readKey: () => string) {
  let connected = false
  const flight = createRequestFlight(() => connected && readKey() === key)
  return {
    start: flight.start,
    cancel: flight.cancel,
    connect() {
      connected = true
      const unsubscribe = subscribeRequestView(() => { if (readKey() !== key) flight.cancel() })
      return () => { connected = false; unsubscribe(); flight.cancel() }
    },
  }
}

export function useRequestViewFlight(key: string, readKey: () => string) {
  const flight = useMemo(() => createRequestViewFlight(key, readKey), [key, readKey])
  useLayoutEffect(() => flight.connect(), [flight])
  return flight
}

export function clearMissingRequestSelection(expectedKey: string): void {
  if (readRequestDetailKey() !== expectedKey) return
  const { route, params } = splitViewHash(currentHash())
  clearRequestSelection(params)
  replaceRequestView(route, params)
}

export function applyRequestQuery(query: string): void {
  const { route, params } = splitViewHash(currentHash())
  if (route !== REQUEST_VIEW_ROUTE || !parseYQL(query).ok) return
  if (query === parseViewState(params).query) return
  writeViewQuery(params, query)
  replaceRequestView(route, params)
}

function replaceRequestView(route: string, params: URLSearchParams): void {
  const suffix = params.size ? `?${params}` : ''
  const hash = `${route}${suffix}`
  // Announce before the write so renders can classify this URL as app-written.
  announceHashWrite(hash)
  window.history.replaceState(window.history.state, '', hash)
  window.dispatchEvent(new Event(VIEW_WRITE))
}

export function setRequestView(view: string, selection?: RequestSelection): void {
  if (view !== 'table' && view !== 'inspector') return
  const { route, params } = splitViewHash(currentHash())
  if (route !== REQUEST_VIEW_ROUTE) return
  const current = parseViewState(params)
  const selected = selection ?? current.selected
  if (view === 'inspector' && !validSelection(selected)) return
  if (current.view === view && JSON.stringify(current.selected) === JSON.stringify(selected)) return
  navigateRequestView({ ...current, view, selected }, params)
}

function validSelection(selected: RequestSelection | undefined): boolean {
  return !!selected?.id && isViewResourceId(selected.id)
}

function navigateRequestView(state: ReturnType<typeof parseViewState>, base: URLSearchParams): void {
  const scope = readGlobalScope()
  const { org, period, from, to } = scope
  const windowScope: ViewWindow = period === 'custom' ? { period, from, to } : { period }
  const params = serializeViewState({ ...state, org, window: windowScope }, base)
  const hash = `${REQUEST_VIEW_ROUTE}?${params}`
  if (currentHash() === hash) return
  // Announce before the write so renders can classify this URL as app-written.
  announceHashWrite(hash)
  window.location.hash = hash
  // Supersede reads now; the browser delivers hashchange asynchronously.
  window.dispatchEvent(new Event(VIEW_WRITE))
}

// Whether the current URL was written by this app (in-app navigation or a
// scope commit) rather than arrived by traversal (Back/Forward, paste, edit).
export function currentUrlIsAppWrite(): boolean {
  return typeof window === 'undefined' ? false : currentHashIsAppWrite(window.location.hash)
}
