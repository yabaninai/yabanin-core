import assert from 'node:assert/strict'
import { test } from 'node:test'
import {
  LATENCY_DISTRIBUTION_MAX_WINDOW_MS, latencyDistributionState, latencyHistogramRows, latencyPercentiles,
  latencyWindowTooLarge,
} from './latencyDistribution.ts'
import type { LatencyDistribution } from '../api/latencyDistribution.ts'

// Bucket counts follow the server's own literal cases
// (pkg/adminstore/latency_distribution_test.go): rows without a duration
// first, then one count per fixed bucket. Percentile values are that test's
// expected server estimates, not values computed here.

const EDGES = [0, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000]

function distribution(
  counts: number[],
  percentiles: { p50_ms: number | null; p95_ms: number | null; p99_ms: number | null },
): LatencyDistribution {
  const [unknown, ...perBucket] = counts
  const known = perBucket.reduce((sum, count) => sum + count, 0)
  return {
    query: { org_id: '11111111-1111-4111-8111-111111111111', from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z', filter: '' },
    buckets: perBucket.map((count, i) => ({ lower_ms: EDGES[i], upper_ms: EDGES[i + 1] ?? null, count })),
    total_requests: known + unknown,
    ...percentiles,
    percentile_method: 'linear_within_bucket',
    coverage: {
      known_duration_requests: known, unknown_duration_requests: unknown,
      sampled: false, population: 'retained_matching_rows', late_rows: null,
    },
  }
}

// 1 without a duration, 5 in [25,50), 3 in [250,500), 1 in [5000,10000).
const SPREAD = distribution([1, 0, 5, 0, 0, 3, 0, 0, 0, 1, 0, 0, 0], { p50_ms: 47.5, p95_ms: 7750, p99_ms: 9550 })
// 4 in [0,25), 3 in [50,100), 1 in [2500,5000), 2 at or above 60000: p95 and p99 fall in the open bucket.
const OPEN = distribution([0, 4, 0, 3, 0, 0, 0, 0, 1, 0, 0, 0, 2], { p50_ms: 200 / 3, p95_ms: null, p99_ms: null })
// The median rank of ten rows lands exactly on the 25 ms edge, inside [0,25).
const EDGE = distribution([0, 5, 5, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0], { p50_ms: 25, p95_ms: 47.5, p99_ms: 49.5 })
const ONLY_UNKNOWN = distribution([3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0], { p50_ms: null, p95_ms: null, p99_ms: null })
const EMPTY = distribution([0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0], { p50_ms: null, p95_ms: null, p99_ms: null })

test('a window is too large only above the 93 days the API covers', () => {
  assert.equal(LATENCY_DISTRIBUTION_MAX_WINDOW_MS, 93 * 86_400_000)
  assert.equal(latencyWindowTooLarge('2026-09-01T00:00:00Z', '2026-11-30T00:00:00Z'), false)
  assert.equal(latencyWindowTooLarge('2026-09-01T00:00:00Z', '2026-12-03T00:00:00Z'), false)
  assert.equal(latencyWindowTooLarge('2026-09-01T00:00:00Z', '2026-12-03T00:00:01Z'), true)
})

test('the state keeps an empty scope, requests without any duration and a distribution apart', () => {
  assert.equal(latencyDistributionState(EMPTY), 'empty')
  assert.equal(latencyDistributionState(ONLY_UNKNOWN), 'no-known-duration')
  assert.equal(latencyDistributionState(SPREAD), 'ready')
})

test('rows keep every fixed bucket, empty and open ones included, with its count and share of measured requests', () => {
  const rows = latencyHistogramRows(SPREAD, 'en')
  assert.deepEqual(rows.map(r => r.key), ['0', '25', '50', '100', '250', '500', '1000', '2500', '5000', '10000', '30000', '60000'])
  assert.deepEqual(rows.map(r => r.tick), [
    '0-25', '25-50', '50-100', '100-250', '250-500', '500-1K', '1K-2.5K', '2.5K-5K', '5K-10K', '10K-30K', '30K-60K', '60K+',
  ])
  assert.deepEqual(rows.map(r => r.count), [0, 5, 0, 0, 3, 0, 0, 0, 1, 0, 0, 0])
  assert.deepEqual(rows.filter(r => r.upperMs === null).map(r => r.key), ['60000'])
  assert.deepEqual(Object.fromEntries(rows.map(r => [r.key, r.share])), {
    '0': 0, '25': 5 / 9, '50': 0, '100': 0, '250': 3 / 9, '500': 0, '1000': 0, '2500': 0, '5000': 1 / 9, '10000': 0, '30000': 0, '60000': 0,
  })
})

test('axis labels use the locale compact numbering', () => {
  assert.deepEqual(latencyHistogramRows(SPREAD, 'ja').map(r => r.tick).slice(8), ['5000-1万', '1万-3万', '3万-6万', '6万+'])
  assert.deepEqual(latencyHistogramRows(SPREAD, 'ko').map(r => r.tick).slice(5, 8), ['500-1천', '1천-2.5천', '2.5천-5천'])
})

test('without a measured request every share is unknown, never a zero', () => {
  assert.deepEqual(latencyHistogramRows(ONLY_UNKNOWN, 'en').map(r => r.share), Array(12).fill(null))
  assert.deepEqual(latencyHistogramRows(EMPTY, 'en').map(r => r.share), Array(12).fill(null))
})

test('each percentile sits in the closed bucket the server interpolated it in', () => {
  assert.deepEqual(latencyPercentiles(SPREAD), [
    { key: 'p50', value: 47.5, missing: 'none', bucket: { lowerMs: 25, upperMs: 50 } },
    { key: 'p95', value: 7750, missing: 'none', bucket: { lowerMs: 5000, upperMs: 10000 } },
    { key: 'p99', value: 9550, missing: 'none', bucket: { lowerMs: 5000, upperMs: 10000 } },
  ])
})

test('an estimate exactly on a shared edge keeps the bucket the server placed it in', () => {
  assert.deepEqual(latencyPercentiles(EDGE).map(p => [p.value, p.bucket]), [
    [25, { lowerMs: 0, upperMs: 25 }], [47.5, { lowerMs: 25, upperMs: 50 }], [49.5, { lowerMs: 25, upperMs: 50 }],
  ])
})

test('a percentile whose rank falls in the open bucket is unknown for that reason, not a number', () => {
  const [p50, p95, p99] = latencyPercentiles(OPEN)
  assert.equal(p50.value, 200 / 3)
  assert.deepEqual(p50.bucket, { lowerMs: 50, upperMs: 100 })
  assert.deepEqual([p95, p99].map(p => [p.value, p.missing, p.bucket]), [[null, 'open-bucket', null], [null, 'open-bucket', null]])
})

test('without a measured request every percentile is unknown for that reason', () => {
  assert.deepEqual(latencyPercentiles(ONLY_UNKNOWN).map(p => [p.value, p.missing, p.bucket]), [
    [null, 'no-known-duration', null], [null, 'no-known-duration', null], [null, 'no-known-duration', null],
  ])
  assert.deepEqual(latencyPercentiles(EMPTY).map(p => p.missing), ['no-known-duration', 'no-known-duration', 'no-known-duration'])
})
