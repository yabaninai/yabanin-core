import assert from 'node:assert/strict'
import { afterEach, test } from 'node:test'
import { EnvelopeError } from './envelope.ts'
import { fetchLatencyDistribution, type LatencyDistributionParams } from './latencyDistribution.ts'
import { ApiError } from './transport.ts'

// The latency-distribution client over a recorded transport. One literal body
// in the documented wire shape becomes data; a body of another scope, a broken
// bucket axis, totals that disagree, an estimate off the axis or a method the
// copy does not describe never reaches the section.

const ORG = '11111111-1111-4111-8111-111111111111'
const OTHER_ORG = '22222222-2222-4222-8222-222222222222'
const from = '2026-09-01T00:00:00Z'
const to = '2026-09-08T00:00:00Z'
const PATH = 'analytics/latency/distribution'
const scope: LatencyDistributionParams = { orgId: ORG, from, to, filter: 'model = model-a' }

// The server's "spread" case: 1 without a duration, 5 in [25,50), 3 in
// [250,500), 1 in [5000,10000).
const RESPONSE = {
  query: { org_id: ORG, from, to, filter: 'model = model-a' },
  buckets: [
    { lower_ms: 0, upper_ms: 25, count: 0 },
    { lower_ms: 25, upper_ms: 50, count: 5 },
    { lower_ms: 50, upper_ms: 100, count: 0 },
    { lower_ms: 100, upper_ms: 250, count: 0 },
    { lower_ms: 250, upper_ms: 500, count: 3 },
    { lower_ms: 500, upper_ms: 1000, count: 0 },
    { lower_ms: 1000, upper_ms: 2500, count: 0 },
    { lower_ms: 2500, upper_ms: 5000, count: 0 },
    { lower_ms: 5000, upper_ms: 10000, count: 1 },
    { lower_ms: 10000, upper_ms: 30000, count: 0 },
    { lower_ms: 30000, upper_ms: 60000, count: 0 },
    { lower_ms: 60000, upper_ms: null, count: 0 },
  ],
  total_requests: 10,
  p50_ms: 47.5,
  p95_ms: 7750,
  p99_ms: 9550,
  percentile_method: 'linear_within_bucket',
  coverage: {
    known_duration_requests: 9, unknown_duration_requests: 1,
    sampled: false, population: 'retained_matching_rows', late_rows: null,
  },
}

const realFetch = globalThis.fetch
const urls: string[] = []

function answer(body: unknown, status = 200): void {
  urls.length = 0
  globalThis.fetch = (async (input) => {
    urls.push(String(input))
    return Response.json(body, { status })
  }) as typeof fetch
}

afterEach(() => {
  globalThis.fetch = realFetch
})

const withBucket = (index: number, patch: Record<string, unknown>) => ({
  ...RESPONSE,
  buckets: RESPONSE.buckets.map((bucket, i) => (i === index ? { ...bucket, ...patch } : bucket)),
})

test('reads the scoped org, window and filter and hands back the validated body', async () => {
  answer(RESPONSE)
  assert.deepEqual(await fetchLatencyDistribution(scope), RESPONSE)
  assert.deepEqual(urls, [
    '/api/analytics/latency/distribution?org_id=11111111-1111-4111-8111-111111111111&from=2026-09-01T00%3A00%3A00Z&to=2026-09-08T00%3A00%3A00Z&filter=model+%3D+model-a',
  ])
  answer({ ...RESPONSE, query: { ...RESPONSE.query, filter: '' } })
  await fetchLatencyDistribution({ orgId: ORG, from, to })
  assert.deepEqual(urls, [
    '/api/analytics/latency/distribution?org_id=11111111-1111-4111-8111-111111111111&from=2026-09-01T00%3A00%3A00Z&to=2026-09-08T00%3A00%3A00Z',
  ])
})

test('accepts the same instant echoed in another spelling', async () => {
  answer(RESPONSE)
  await fetchLatencyDistribution({ orgId: ORG, from: '2026-09-01T02:00:00+02:00', to, filter: 'model = model-a' })
  await fetchLatencyDistribution({ orgId: ORG, from, to, filter: '  model = model-a  ' })
  assert.equal(urls.length, 2)
})

const rejected: Array<[string, unknown, string]> = [
  ['an array, as an unknown route is answered', [], PATH],
  ['another organization', { ...RESPONSE, query: { ...RESPONSE.query, org_id: OTHER_ORG } }, `${PATH}.query.org_id`],
  ['another filter', { ...RESPONSE, query: { ...RESPONSE.query, filter: 'model = model-b' } }, `${PATH}.query.filter`],
  ['another window', { ...RESPONSE, query: { ...RESPONSE.query, to: '2026-09-09T00:00:00Z' } }, `${PATH}.query.to`],
  ['a first bucket that does not start at 0', withBucket(0, { lower_ms: 5 }), `${PATH}.buckets[0].lower_ms`],
  ['a gap between two buckets', withBucket(1, { upper_ms: 75 }), `${PATH}.buckets[1].upper_ms`],
  ['an edge below its lower edge', withBucket(1, { upper_ms: 20 }), `${PATH}.buckets[1].upper_ms`],
  ['an open bucket in the middle', withBucket(4, { upper_ms: null }), `${PATH}.buckets[4].upper_ms`],
  ['a closed last bucket', withBucket(11, { upper_ms: 120000 }), `${PATH}.buckets[11].upper_ms`],
  ['a fractional edge', withBucket(0, { lower_ms: 0.5 }), `${PATH}.buckets[0].lower_ms`],
  ['a negative count', withBucket(1, { count: -1 }), `${PATH}.buckets[1].count`],
  ['a bucket sum other than the measured requests', { ...RESPONSE, coverage: { ...RESPONSE.coverage, known_duration_requests: 8 } }, `${PATH}.coverage.known_duration_requests`],
  ['a total other than measured plus unmeasured', { ...RESPONSE, total_requests: 11 }, `${PATH}.total_requests`],
  ['an estimate off the axis', { ...RESPONSE, p50_ms: 70000 }, `${PATH}.p50_ms`],
  ['an estimate that is not a number', { ...RESPONSE, p95_ms: '7750' }, `${PATH}.p95_ms`],
  ['a percentile method the caveat does not describe', { ...RESPONSE, percentile_method: 'nearest_rank' }, `${PATH}.percentile_method`],
]

for (const [name, body, path] of rejected) {
  test(`rejects ${name}`, async () => {
    answer(body)
    await assert.rejects(fetchLatencyDistribution(scope), (error: unknown) => error instanceof EnvelopeError && error.path === path)
  })
}

test('an error status reaches the caller with its status', async () => {
  answer({ error: 'latency distribution unavailable' }, 503)
  await assert.rejects(fetchLatencyDistribution(scope), (error: unknown) => error instanceof ApiError && error.status === 503)
  answer({ error: 'use request metadata filters only', code: 'invalid_filter' }, 400)
  await assert.rejects(fetchLatencyDistribution(scope), (error: unknown) => error instanceof ApiError && error.status === 400)
})
