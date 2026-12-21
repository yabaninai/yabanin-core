// GET /api/analytics/latency/distribution: the fixed-bucket duration
// histogram with bucket-derived percentiles and coverage.

import { EnvelopeError, parseEnvelope, type Schema, type ShapeOf } from './envelope.ts'
import { fetchJSON, type RequestOptions } from './http.ts'

// Wire shape as pkg/adminstore/latency_distribution.go encodes it: half-open
// [lower_ms, upper_ms) buckets on one axis from 0 ms, the last open
// (upper_ms null). A percentile is null when no request has a known duration
// or its rank falls in the open bucket.
const LATENCY_DISTRIBUTION = {
  query: { org_id: 'string', from: 'timestamp', to: 'timestamp', filter: 'string' },
  buckets: [{ lower_ms: 'count', upper_ms: 'count-or-null', count: 'count' }],
  total_requests: 'count',
  p50_ms: 'number-or-null',
  p95_ms: 'number-or-null',
  p99_ms: 'number-or-null',
  percentile_method: 'string',
  coverage: {
    known_duration_requests: 'count',
    unknown_duration_requests: 'count',
    sampled: 'boolean',
    population: 'string',
    late_rows: 'count-or-null',
  },
} as const satisfies Schema

export type LatencyDistribution = ShapeOf<typeof LATENCY_DISTRIBUTION>

export interface LatencyDistributionParams {
  orgId: string
  from: string
  to: string
  filter?: string
}

// The only method the dashboard has copy for. A different value changes what
// the percentiles mean, so the read fails instead of describing them wrongly.
export const LATENCY_PERCENTILE_METHOD = 'linear_within_bucket'

const PATH = 'analytics/latency/distribution'

export async function fetchLatencyDistribution(params: LatencyDistributionParams, opts?: RequestOptions): Promise<LatencyDistribution> {
  const qs = new URLSearchParams({ org_id: params.orgId, from: params.from, to: params.to })
  if (params.filter) qs.set('filter', params.filter)
  const payload = await fetchJSON<unknown>(`/${PATH}?${qs}`, opts)
  const report = parseEnvelope(LATENCY_DISTRIBUTION, payload, PATH)
  checkEcho(report.query, params)
  checkBuckets(report.buckets)
  checkTotals(report)
  checkPercentiles(report)
  if (report.percentile_method !== LATENCY_PERCENTILE_METHOD) {
    throw new EnvelopeError(`${PATH}.percentile_method`, LATENCY_PERCENTILE_METHOD, report.percentile_method)
  }
  return report
}

// A read answered for another org, window or filter is never rendered under
// this scope.
function checkEcho(query: LatencyDistribution['query'], params: LatencyDistributionParams): void {
  const filter = (params.filter ?? '').trim()
  if (query.org_id !== params.orgId) throw new EnvelopeError(`${PATH}.query.org_id`, JSON.stringify(params.orgId), JSON.stringify(query.org_id))
  if (query.filter !== filter) throw new EnvelopeError(`${PATH}.query.filter`, JSON.stringify(filter), JSON.stringify(query.filter))
  if (!sameInstant(query.from, params.from)) throw new EnvelopeError(`${PATH}.query.from`, params.from, query.from)
  if (!sameInstant(query.to, params.to)) throw new EnvelopeError(`${PATH}.query.to`, params.to, query.to)
}

// Go echoes the parsed instant, which need not be the requested spelling.
function sameInstant(echo: string, requested: string): boolean {
  const ms = Date.parse(requested)
  return Number.isFinite(ms) && ms === Date.parse(echo)
}

// One axis from 0: every bucket but the last is closed and ends where the
// next begins, so no duration is counted twice or left out.
function checkBuckets(buckets: LatencyDistribution['buckets']): void {
  if (buckets.length === 0) throw new EnvelopeError(`${PATH}.buckets`, 'at least one bucket', 'array')
  buckets.forEach((_, i) => checkBucket(buckets, i))
}

function checkBucket(buckets: LatencyDistribution['buckets'], i: number): void {
  const bucket = buckets[i]
  const at = `${PATH}.buckets[${i}]`
  const next = buckets[i + 1]
  if (i === 0 && bucket.lower_ms !== 0) throw new EnvelopeError(`${at}.lower_ms`, 'a first bucket starting at 0', String(bucket.lower_ms))
  if (!next) {
    if (bucket.upper_ms !== null) throw new EnvelopeError(`${at}.upper_ms`, 'an open last bucket', String(bucket.upper_ms))
    return
  }
  if (bucket.upper_ms === null || bucket.upper_ms <= bucket.lower_ms) {
    throw new EnvelopeError(`${at}.upper_ms`, 'an edge above the lower one', String(bucket.upper_ms))
  }
  if (bucket.upper_ms !== next.lower_ms) {
    throw new EnvelopeError(`${at}.upper_ms`, `the next lower edge ${next.lower_ms}`, String(bucket.upper_ms))
  }
}

// The buckets must add up to the coverage they are drawn against.
function checkTotals(report: LatencyDistribution): void {
  const { known_duration_requests: known, unknown_duration_requests: unknown } = report.coverage
  const counted = report.buckets.reduce((sum, bucket) => sum + bucket.count, 0)
  if (counted !== known) {
    throw new EnvelopeError(`${PATH}.coverage.known_duration_requests`, `the bucket sum ${counted}`, String(known))
  }
  if (known + unknown !== report.total_requests) {
    throw new EnvelopeError(`${PATH}.total_requests`, `known plus unknown ${known + unknown}`, String(report.total_requests))
  }
}

function checkPercentiles(report: LatencyDistribution): void {
  for (const field of ['p50_ms', 'p95_ms', 'p99_ms'] as const) {
    const value = report[field]
    if (value !== null && percentileBucket(report.buckets, value) === null) {
      throw new EnvelopeError(`${PATH}.${field}`, 'an estimate inside a closed bucket', String(value))
    }
  }
}

export interface LatencyBucketSpan {
  lowerMs: number
  upperMs: number
}

// The first closed bucket holding `value`, so an estimate that lands exactly
// on a shared edge stays with the bucket the server interpolated it in.
export function percentileBucket(buckets: LatencyDistribution['buckets'], value: number): LatencyBucketSpan | null {
  for (const bucket of buckets) {
    if (bucket.upper_ms !== null && value >= bucket.lower_ms && value <= bucket.upper_ms) {
      return { lowerMs: bucket.lower_ms, upperMs: bucket.upper_ms }
    }
  }
  return null
}
