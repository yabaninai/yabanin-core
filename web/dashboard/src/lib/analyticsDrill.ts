import type { AnalyticsResult } from './analyticsQuery.ts'
import { composeDrillYql } from './drillScope.ts'

export function analyticsResultDrillYql(
  result: AnalyticsResult,
  appliedFilter: string,
  constraints: string | null,
): string | null {
  if (result.query.filter !== appliedFilter || constraints === null) return null
  return composeDrillYql(result.query.filter, constraints)
}
