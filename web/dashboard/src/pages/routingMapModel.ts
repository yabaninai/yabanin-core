// Presentation decisions of the routing-map page that need no DOM: how the
// selected window maps onto what the recorded-paths read actually covered,
// and which explorer filter a recorded edge can drill down to.

import type { PeriodPreset } from '../lib/analyticsQuery'
import { explorerLink } from '../lib/explorerLink.ts'
import { literalYqlClause } from '../lib/queryLang.ts'

export interface ScopeWindow {
  period: PeriodPreset
  from: string
  to: string
}

/** What a loaded recorded-paths read covered, next to what was selected. */
export type RecordedWindow =
  | { kind: 'rolling'; from: string; to: string }
  | { kind: 'custom-not-applied'; customFrom: string; customTo: string; from: string; to: string }

/**
 * The recorded-paths endpoint takes a lookback length, never start/end
 * bounds: a preset is that rolling window, and a custom window only lends
 * it its span. The statement therefore always carries the bounds the server
 * reports, and says when the custom bounds were not the ones read.
 */
export function recordedWindow(scope: ScopeWindow, report: { from: string; to: string }): RecordedWindow {
  if (scope.period !== 'custom') return { kind: 'rolling', from: report.from, to: report.to }
  return {
    kind: 'custom-not-applied',
    customFrom: scope.from,
    customTo: scope.to,
    from: report.from,
    to: report.to,
  }
}

/** Explorer filter using the reported, second-precision bounds. */
export type DrillFilter = { model: string } | { model: string; from: string; to: string }

export function requestsHref(filter: DrillFilter, org: string, scope: ScopeWindow, locale: string | null): string | null {
  const query = filter.model.trim() ? literalYqlClause('model', filter.model) : null
  if (!query) return null
  const window = 'from' in filter ? filter : scope.period === 'custom' ? scope : undefined
  const params = new URLSearchParams(explorerLink({ org, from: window?.from, to: window?.to, yql: query }).split('?')[1] ?? '')
  if (!window) params.set('period', scope.period)
  if (locale) params.set('locale', locale)
  return `#requests-explorer?${params.toString()}`
}

/**
 * Explorer filters by recorded used model and reported bounds. Truncation and
 * different end inclusivity mean the linked results can differ at boundaries.
 * A blank model cannot safely link to a filtered list.
 */
export function edgeDrillParams(edge: { to: string }, covered: RecordedWindow): DrillFilter | null {
  const model = edge.to
  if (model.trim() === '') return null
  return { model, from: covered.from, to: covered.to }
}

/** Collision-free row identity for a requested → used pair (either side may be blank). */
export function edgeRowId(edge: { from: string; to: string }): string {
  return JSON.stringify([edge.from, edge.to])
}
