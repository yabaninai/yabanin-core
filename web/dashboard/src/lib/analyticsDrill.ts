import { mergeYqlClauses } from './boards.ts'
import type { AnalyticsResult } from './analyticsQuery.ts'

export function analyticsResultDrillYql(
  result: AnalyticsResult,
  appliedFilter: string,
  constraints: string | null,
): string | null {
  if (result.query.filter !== appliedFilter || constraints === null) return null
  return mergeYqlClauses(result.query.filter, constraints)
}
