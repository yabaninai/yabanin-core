import { useCallback } from 'react'
import { fetchJSON, type PricingMetadata } from '../../api/client'
import { deriveScreenState, useScopedQuery, type ScreenState } from '../../hooks/useScopedQuery'
import { costReportForScope } from '../../lib/costReportScope'

// The Cost screen read (org scope + window → GET /api/analytics/{org}/cost).
// Both scope fields are real — the endpoint accepts org_id + provider
// (+ days); the lifecycle (generation, abort, applied-vs-draft, freshness)
// lives in useScopedQuery.
export interface CostReport {
  total_cost_usd: number
  counterfactual_cost: number
  savings_usd: number
  savings_percent: number
  request_count: number
  avg_cost_per_request: number
  by_model: Array<{ model_name: string; total_cost: number; request_count: number }>
  by_day: Array<{ date: string; total_cost: number; request_count: number }>
  // Additive, may be absent on older backends: coverage_status +
  // unpriced_share (null = not measured) + coverage_error — the same contract
  // as the savings report (api/analytics.ts PricingMetadata).
  pricing?: PricingMetadata
}

export function useCostReport(orgId: string, provider: string, days: number): {
  report: CostReport | null
  loading: boolean
  error: string
  state: ScreenState
  load: (opts?: { refresh?: boolean }) => void
} {
  const fetcher = useCallback((signal: AbortSignal) =>
    fetchJSON<CostReport>(
      `/analytics/${encodeURIComponent(orgId)}/cost?days=${days}${provider ? `&provider=${encodeURIComponent(provider)}` : ''}`,
      { signal },
    ), [orgId, days, provider])
  const key = `${orgId}|${days}|${provider}`
  const q = useScopedQuery<CostReport>({
    key,
    org: orgId,
    enabled: !!orgId,
    fetcher,
  })
  const visible = costReportForScope({
    key,
    appliedKey: q.appliedKey,
    errorKey: q.errorKey,
    report: q.data,
    error: q.error,
    enabled: !!orgId,
  })
  const state = deriveScreenState({
    error: visible.error,
    loading: !!orgId && q.loading,
    hasResult: visible.report != null,
    resultHasContent: (visible.report?.request_count ?? 0) > 0,
  })
  return { report: visible.report, loading: !!orgId && q.loading, error: visible.error, state, load: q.load }
}
