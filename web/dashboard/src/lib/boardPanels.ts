// AUX-07 — the shared board-panel loader and drill helper. Dashboards and
// the Overview pinned-panels section (both render the same BoardPanelCard)
// fetch panel results through this one path so both screens obey the same
// reproduction rules: the exact applied window (never a drifting preset),
// abortable loads, chunked requests.

import { fetchAnalyticsQuery } from '../api/client'
import { ApiError } from '../api/client'
import type { AnalyticsResult } from './analyticsQuery.ts'
import { pointDrillYql } from './analyticsQuery.ts'
import { explorerLink } from './explorerLink.ts'
import { composeBoardYql, sameDrillScope, type DrillScope } from './drillScope.ts'
import type { ResolvedPanel } from './boards.ts'

export type PanelPayload = AnalyticsResult | ApiError

const panelScopes = new WeakMap<AnalyticsResult, { scope: DrillScope; query: string }>()

export function bindPanelResult(result: AnalyticsResult, scope: DrillScope, panel: ResolvedPanel): void {
  panelScopes.set(result, { scope: { ...scope }, query: JSON.stringify(panel.query) })
}

export function panelDrillReady(panel: ResolvedPanel, result: PanelPayload | undefined, scope: DrillScope): boolean {
  if (!result || result instanceof ApiError) return false
  const binding = panelScopes.get(result)
  return !!binding && sameDrillScope(binding.scope, scope) && binding.query === JSON.stringify(panel.query)
    && result.query?.filter === binding.scope.filter
}

export async function loadPanels(
  org: string, from: string, to: string, tz: string,
  panels: ResolvedPanel[], signal: AbortSignal,
): Promise<Map<string, PanelPayload>> {
  const out = new Map<string, PanelPayload>()
  const visible = panels.filter(p => !p.hidden)
  for (let i = 0; i < visible.length; i += 4) {
    const chunk = visible.slice(i, i + 4)
    await Promise.all(chunk.map(async panel => {
      try {
        const res = await fetchAnalyticsQuery({
          org, from, to,
          // The board fetches the operator's exact window — never a
          // drifting preset (AUX-07: a transition reproduces the result).
          period: 'custom',
          metrics: panel.query.metrics,
          groupBy: panel.query.groupBy,
          granularity: panel.query.granularity,
          filter: panel.query.filter,
          top: panel.query.top,
          compare: false,
          chart: panel.query.chart,
          tz,
        }, { signal })
        bindPanelResult(res, { org, from, to, tz, filter: panel.query.filter }, panel)
        out.set(panel.id, res)
      } catch (err) {
        if (err instanceof DOMException && err.name === 'AbortError') return
        out.set(panel.id, err instanceof ApiError ? err : new ApiError(500, 'failed'))
      }
    }))
  }
  return out
}

// AUX-09: a panel point/bar drills into the requests behind that aggregate
// (the same pointDrillYql contract the analytics explorer uses): drillable
// dims + the point's time bucket, over the board's applied window. Values
// without a request-side field (team, status_class) drill by time alone —
// never an invented filter. A failed/absent result never drills (the chart
// that would call this does not render, so this is a belt-and-braces guard).
export function drillPanelPoint(
  panel: ResolvedPanel, result: PanelPayload | undefined,
  org: string, win: { from: string; to: string; tz?: string },
) {
  return (click: { seriesKey: string; x: string }) => {
    if (!panelDrillReady(panel, result, { org, ...win, filter: panel.query.filter })) return
    if (!result || result instanceof ApiError) return
    const useTime = panel.query.chart !== 'bar' && result.columns.some(c => c.type === 'time')
    const point = pointDrillYql(result, click.seriesKey, click.x,
      { from: win.from, to: win.to, granularity: panel.query.granularity }, useTime)
    if (point === null) return
    const yql = composeBoardYql(result.query?.filter, point)
    if (yql === null) return
    window.location.hash = explorerLink({
      org,
      from: win.from,
      to: win.to,
      yql,
    })
  }
}
