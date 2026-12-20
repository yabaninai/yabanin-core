// Shaping of one latency distribution (GET /api/analytics/latency/distribution)
// for the analytics explorer: pure functions with the locale passed in, so
// `node --test` can hold the contract. The chart and its table twin read the
// same rows, so the two can never disagree.

import { percentileBucket, type LatencyBucketSpan, type LatencyDistribution } from '../api/latencyDistribution.ts'
import { compactNumberLabel } from './chartData.ts'

// Mirrors latencyDistributionMaxWindow in pkg/adminstore. The API answers a
// wider window with 400 range_too_large; the section says so without reading.
export const LATENCY_DISTRIBUTION_MAX_WINDOW_MS = 93 * 86_400_000
export const LATENCY_DISTRIBUTION_MAX_WINDOW_DAYS = LATENCY_DISTRIBUTION_MAX_WINDOW_MS / 86_400_000

export function latencyWindowTooLarge(from: string, to: string): boolean {
  return Date.parse(to) - Date.parse(from) > LATENCY_DISTRIBUTION_MAX_WINDOW_MS
}

export type LatencyDistributionState = 'empty' | 'no-known-duration' | 'ready'

/** What a response can show: nothing matched, only requests without a measured duration, or a distribution. */
export function latencyDistributionState(distribution: LatencyDistribution): LatencyDistributionState {
  if (distribution.total_requests === 0) return 'empty'
  if (distribution.coverage.known_duration_requests === 0) return 'no-known-duration'
  return 'ready'
}

export type LatencyHistogramRow = {
  /** The lower edge in ms: unique per bucket. */
  key: string
  /** Compact axis label: "2.5K-5K", and "60K+" for the open bucket. */
  tick: string
  lowerMs: number
  /** Null for the open last bucket. */
  upperMs: number | null
  count: number
  /** count / known_duration_requests; null when no request has a known duration. */
  share: number | null
}

// A hyphen, not an en dash, joins the edges: digits, hyphen and digits stay
// one left-to-right number run inside right-to-left text.
export function latencyHistogramRows(distribution: LatencyDistribution, locale: string): LatencyHistogramRow[] {
  const known = distribution.coverage.known_duration_requests
  const edge = (ms: number): string => compactNumberLabel(ms, locale)
  return distribution.buckets.map(bucket => ({
    key: String(bucket.lower_ms),
    tick: bucket.upper_ms === null ? `${edge(bucket.lower_ms)}+` : `${edge(bucket.lower_ms)}-${edge(bucket.upper_ms)}`,
    lowerMs: bucket.lower_ms,
    upperMs: bucket.upper_ms,
    count: bucket.count,
    share: known === 0 ? null : bucket.count / known,
  }))
}

export type LatencyPercentileKey = 'p50' | 'p95' | 'p99'

export interface LatencyPercentileView {
  key: LatencyPercentileKey
  /** The server's estimate; null when it has none. */
  value: number | null
  /** Why there is no estimate. */
  missing: 'none' | 'no-known-duration' | 'open-bucket'
  /** The closed bucket the estimate lies in; null when there is none. */
  bucket: LatencyBucketSpan | null
}

const PERCENTILE_FIELDS: Record<LatencyPercentileKey, 'p50_ms' | 'p95_ms' | 'p99_ms'> = {
  p50: 'p50_ms', p95: 'p95_ms', p99: 'p99_ms',
}

export function latencyPercentiles(distribution: LatencyDistribution): LatencyPercentileView[] {
  const noDurations = distribution.coverage.known_duration_requests === 0
  return (Object.keys(PERCENTILE_FIELDS) as LatencyPercentileKey[]).map(key => {
    const value = distribution[PERCENTILE_FIELDS[key]]
    return {
      key,
      value,
      missing: missingReason(value !== null, noDurations),
      bucket: value === null ? null : percentileBucket(distribution.buckets, value),
    }
  })
}

// By the endpoint's contract a null estimate has exactly two causes.
function missingReason(hasValue: boolean, noDurations: boolean): LatencyPercentileView['missing'] {
  if (hasValue) return 'none'
  return noDurations ? 'no-known-duration' : 'open-bucket'
}
