// Presentation decisions of the routing-map page that need no DOM: how the
// selected window maps onto what the recorded-paths read actually covered,
// and which explorer filter a recorded edge can drill down to.

import type { PeriodPreset } from '../lib/analyticsQuery'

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

/** An explorer drill-down: the model to list, plus the bounds of the read a recorded row pins. */
export type DrillFilter = { model: string } | { model: string; from: string; to: string }

/**
 * Explorer filter params for one recorded edge: the serving model and the
 * window the row was read from. The bounds are pinned for a preset too —
 * the explorer would otherwise anchor the preset to its own fetch time,
 * and requests counted in this row could fall outside that window. Null
 * when no serving model was recorded — a link would then open the explorer
 * unfiltered and pass other models off as this row.
 */
export function edgeDrillParams(edge: { to: string }, covered: RecordedWindow): DrillFilter | null {
  const model = edge.to.trim()
  if (model === '') return null
  return { model, from: covered.from, to: covered.to }
}

/** Collision-free row identity for a requested → used pair (either side may be blank). */
export function edgeRowId(edge: { from: string; to: string }): string {
  return JSON.stringify([edge.from, edge.to])
}
