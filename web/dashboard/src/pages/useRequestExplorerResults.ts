import { useEffect, useRef, useState } from 'react'
import { fetchLabelKeys, fetchSavingsReport, isRequestListStats, listRequests, requestStats,
  type RequestListStats, type RequestRow } from '../api/client.ts'
import { readRequestViewKey, useRequestViewFlight } from '../hooks/useRequestView.ts'
import type { GlobalScopeState } from '../lib/globalScope.ts'
import type { RequestFlight } from '../lib/requestFlight.ts'
import { resolveRequestFilters } from './requestExplorerWindow.ts'

function emptyResults(key: string, filtersKey: string, page: number) {
  return {
    key, filtersKey, page, totalPages: 1, total: 0, rows: [] as RequestRow[],
    asOf: null as number | null, stats: null as RequestListStats | null, statsFailed: false,
    loading: false, loaded: false, error: '', refreshStale: false,
    selectedIds: [] as string[], labelKeys: [] as string[], modelHints: [] as string[],
  }
}

type Results = ReturnType<typeof emptyResults>
type ListReply = PromiseSettledResult<Awaited<ReturnType<typeof listRequests>>>

export function resultsForScope(key: string, filtersKey: string, previous?: Results): Results {
  if (previous?.key === key) return previous
  return emptyResults(key, filtersKey, previous?.filtersKey === filtersKey ? previous.page : 1)
}

function listUpdate(reply: ListReply, page: number, refresh: boolean): Partial<Results> {
  if (reply.status === 'rejected') {
    if (refresh) return { refreshStale: true }
    const error = reply.reason instanceof Error ? reply.reason.message : String(reply.reason)
    return { error }
  }
  const { data, pagination } = reply.value ?? {}
  const rows = data ?? []
  const { total = rows.length, page: appliedPage = page, total_pages: totalPages = 1 } = pagination ?? {}
  return { rows, total, page: appliedPage, totalPages, asOf: Date.now(), error: '', refreshStale: false }
}

function statsUpdate(reply: PromiseSettledResult<RequestListStats>): Partial<Results> {
  return reply.status === 'fulfilled' && isRequestListStats(reply.value)
    ? { stats: reply.value, statsFailed: false }
    : { statsFailed: true }
}

function loadStart(state: Results, page: number, refresh: boolean): Results {
  if (refresh) return { ...state, loading: true }
  return { ...emptyResults(state.key, state.filtersKey, page), loading: true,
    selectedIds: state.selectedIds, labelKeys: state.labelKeys, modelHints: state.modelHints }
}

export async function readRequestResults(read: RequestFlight, filters: ReturnType<typeof resolveRequestFilters>,
  page: number, pageSize: number, refresh: boolean, patch: (update: Partial<Results>) => void) {
  const options = { signal: read.signal }
  const { orgId, from, to } = filters
  void fetchLabelKeys(orgId, from, to, options)
    .then(labels => { if (read.current()) patch({ labelKeys: labels.map(row => row.key) }) })
    .catch(() => { if (read.current()) patch({ labelKeys: [] }) })
  const [list, stats] = await Promise.allSettled([
    listRequests({ ...filters, page, pageSize }, options), requestStats(filters, options),
  ])
  if (!read.current()) return
  patch({ ...listUpdate(list, page, refresh), ...statsUpdate(stats), loading: false, loaded: true })
}

export function useRequestExplorerResults(scope: GlobalScopeState, query: string | null,
  key: string, filtersKey: string, pageSize: number) {
  const orgId = scope.org.trim()
  const flight = useRequestViewFlight(key, readRequestViewKey)
  const scheduled = useRef<ReturnType<typeof setTimeout>>()
  const [cache, setCache] = useState(() => resultsForScope(key, filtersKey))
  // Reset during render so even the first render of a new scope has no old facts.
  const results = resultsForScope(key, filtersKey, cache)
  if (results !== cache) setCache(results)
  const patch = (update: Partial<Results>) => setCache(current => current.key === key ? { ...current, ...update } : current)

  const load = (page: number, mode: 'replace' | 'refresh' = 'replace') => {
    if (!orgId || query === null) return
    const read = flight.start()
    if (!read) return
    clearTimeout(scheduled.current)
    const refresh = mode === 'refresh'
    setCache(current => loadStart(current, page, refresh))
    const filters = resolveRequestFilters(scope, query)
    void readRequestResults(read, filters, page, pageSize, refresh, patch)
  }

  useEffect(() => {
    if (!orgId || query === null) return
    const timer = setTimeout(() => { void load(results.page) }, 400)
    scheduled.current = timer
    return () => clearTimeout(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps -- key is the committed read scope.
  }, [key])

  const hints = useRequestViewFlight(key, readRequestViewKey)
  useEffect(() => {
    if (!orgId) return
    const timer = setTimeout(() => {
      const read = hints.start()
      if (!read) return
      void fetchSavingsReport({ org_id: orgId, days: 30 }, { signal: read.signal })
        .then(report => { if (read.current()) patch({ modelHints: (report.top_models_by_cost ?? []).slice(0, 8).map(row => row.model) }) })
        .catch(() => { if (read.current()) patch({ modelHints: [] }) })
    }, 400)
    return () => clearTimeout(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps -- patch only captures the key.
  }, [hints, orgId])

  return { ...results, load, setSelectedIds: (selectedIds: string[]) => patch({ selectedIds }) }
}
