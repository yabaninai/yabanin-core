import { useLayoutEffect, useMemo, useSyncExternalStore } from 'react'
import { readGlobalScope, scopeKey, subscribeGlobalScope, type GlobalScopeState } from '../lib/globalScope.ts'
import { parseYQL } from '../lib/queryLang.ts'
import { createRequestFlight } from '../lib/requestFlight.ts'
import {
  clearRequestSelection, isViewResourceId, parseViewState, REQUEST_VIEW_ROUTE, serializeViewState, splitViewHash, writeViewQuery,
  type ParsedRequestView, type RequestSelection, type ViewWindow,
} from '../lib/viewState.ts'

const VIEW_WRITE = 'request-view-write'

function currentHash(): string {
  return typeof window === 'undefined' ? '' : window.location.hash
}

export function subscribeRequestView(adopt: () => void): () => void {
  const target = window
  const stopScope = subscribeGlobalScope(adopt)
  target.addEventListener('hashchange', adopt)
  target.addEventListener(VIEW_WRITE, adopt)
  return () => {
    target.removeEventListener('hashchange', adopt)
    target.removeEventListener(VIEW_WRITE, adopt)
    stopScope()
  }
}

export function useRequestView() {
  const hash = useSyncExternalStore(subscribeRequestView, currentHash, currentHash)
  return useMemo(() => {
    const { route, params } = splitViewHash(hash)
    return parseViewState(route === REQUEST_VIEW_ROUTE ? params : new URLSearchParams())
  }, [hash])
}

export function requestFiltersKey(scope: GlobalScopeState, query: ParsedRequestView['query']): string {
  return JSON.stringify([scopeKey(scope), query])
}

export function requestViewKey(filtersKey: string, view: ParsedRequestView['view']): string {
  return JSON.stringify([filtersKey, view])
}

export function requestDetailKey(viewKey: string, selected: RequestSelection | undefined): string {
  return JSON.stringify([viewKey, selected?.id, selected?.rowKeys])
}

export function readRequestViewKey(): string {
  const { route, params } = splitViewHash(currentHash())
  if (route !== REQUEST_VIEW_ROUTE) return ''
  const { query, view } = parseViewState(params)
  return requestViewKey(requestFiltersKey(readGlobalScope(), query), view)
}

export function readRequestDetailKey(): string {
  const { route, params } = splitViewHash(currentHash())
  if (route !== REQUEST_VIEW_ROUTE) return ''
  const { view, query, selected } = parseViewState(params)
  return requestDetailKey(requestViewKey(requestFiltersKey(readGlobalScope(), query), view), selected)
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
  window.history.replaceState(window.history.state, '', `${route}${suffix}`)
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
  window.location.hash = hash
  // Supersede reads now; the browser delivers hashchange asynchronously.
  window.dispatchEvent(new Event(VIEW_WRITE))
}
