// Currencies client contract tests: URL building, query params and wire
// passthrough of credits_scale. Runs under `node --test` with a stubbed
// fetch (same pattern as orgSettings.test.ts).

import { test, afterEach } from 'node:test'
import assert from 'node:assert/strict'

import {
  getBudgetCaps, getCreditsLedger, getRatesCatalog,
  getUnitSpendRollup, diffRatesPack, promoteRatesPack, parseRatesRefusal,
} from './currencies.ts'
import { resetCsrf } from './transport.ts'
import { fetchDimensionalReport } from './dimensionalReport.ts'

interface Call { url: string; init: RequestInit }
type Handler = (call: Call) => { status: number; body: unknown }

const realFetch = globalThis.fetch
const calls: Call[] = []

function unitSpendBody(orgId = 'org-4') {
  return {
    org_id: orgId, window: { from: '2026-10-01T00:00:00Z', to: '2026-10-31T00:00:00Z' },
    requests: 42,
    lines: [
      { amount: 0, unit: 'USD', family: 'money', fidelity: 'exact', provenance: 'internal:request_logs' },
      { amount: 0, unit: 'USD', family: 'money', fidelity: 'exact', provenance: 'internal:request_logs' },
      { amount: 0, unit: 'credits', family: 'money', fidelity: 'exact', provenance: 'ledger' },
      { amount: null, unit: 'tokens', family: 'resource', fidelity: 'unknown', provenance: 'usage' },
      { amount: 0, unit: 'gCO2e', family: 'impact', fidelity: 'exact', provenance: 'carbon' },
    ],
    credits_scale: '1 credit = 0.01 USD (wallet cents)',
    pricing: {
      pricing_as_of: '2026-11-01', coverage_status: 'empty', unpriced_share: 0,
      pricing_catalog: { version: 'catalog-promoted-today', generated_at: '2026-11-01T00:00:00Z', digest: 'sha256:current-catalog' },
    },
    unknown_usage_rows: 0, unmodeled_carbon_rows: 0, legacy_cost_rows: 0,
  }
}

function installFetch(handler: Handler): void {
  calls.length = 0
  globalThis.fetch = (async (url: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const call = { url: String(url), init: init ?? {} }
    calls.push(call)
    const res = handler(call)
    return {
      ok: res.status >= 200 && res.status < 300,
      status: res.status,
      statusText: '',
      headers: new Headers({ 'Content-Type': 'application/json' }),
      json: async () => res.body,
      text: async () => JSON.stringify(res.body),
    } as unknown as Response
  }) as typeof fetch
}

afterEach(() => {
  globalThis.fetch = realFetch
  resetCsrf()
})

function dimensionalReportFixture() {
  return {
    org_id: 'org-4', tenant_id: 'tenant-4', meter: 'energy.grid', unit: 'Wh', slice: 'request', pool: 'node-pool',
    from: '2026-12-21T00:00:00.000000001Z', to: '2026-12-22T00:00:00Z', page: 2, page_size: 1, total_groups: 2,
    groups: [{ key: 'req-missing', quantity: null, coverage: 'unknown', unit: 'Wh' }],
    allocation: {
      total: { quantity: '10.25', coverage: 'exact', unit: 'Wh' },
      shares: [{ key: 'req-a', quantity: '3.1', coverage: 'exact', unit: 'Wh' },
        { key: 'req-b', quantity: '4.15', coverage: 'exact', unit: 'Wh' }],
      unallocated: { quantity: '3', coverage: 'exact', unit: 'Wh' },
    },
  }
}

function dimensionalReportParams() {
  return new URLSearchParams('org_id=org-4&tenant_id=tenant-4&meter=energy.grid&unit=Wh&slice=request&pool=node-pool' +
    '&from=2026-12-21T01%3A00%3A00.000000001%2B01%3A00&to=2026-12-22T00%3A00%3A00Z&page=2&page_size=1')
}

test('dimensional report preserves canonical decimal strings, unknown and scope', async () => {
  const params = dimensionalReportParams()
  const fixture = dimensionalReportFixture()
  installFetch(call => {
    assert.equal(call.url, `/api/admin/dimensions/report?${params}`)
    assert.equal(call.init.cache, 'no-store')
    return { status: 200, body: fixture }
  })
  assert.deepEqual(await fetchDimensionalReport(params, new AbortController().signal), fixture)
})

test('dimensional report preserves an unknown remainder and reports history correlation', async () => {
  const params = dimensionalReportParams()
  params.set('slice', 'provider')
  const fixture = dimensionalReportFixture()
  const body = { ...fixture, slice: 'provider', attribution_basis: 'visible_history_correlation', allocation: {
    ...fixture.allocation,
    shares: [fixture.allocation.shares[0], { key: 'req-b', quantity: null, coverage: 'unknown', unit: 'Wh' }],
    unallocated: { quantity: null, coverage: 'unknown', unit: 'Wh' },
  } }
  installFetch(() => ({ status: 200, body }))
  assert.deepEqual(await fetchDimensionalReport(params, new AbortController().signal), body)
  installFetch(() => ({ status: 200, body: { ...body, attribution_basis: undefined } }))
  await assert.rejects(fetchDimensionalReport(params, new AbortController().signal), /Invalid dimensional report attribution basis/)
})

test('dimensional report refuses stale scope and mixed-unit shares', async () => {
  const params = dimensionalReportParams()
  const signal = new AbortController().signal
  const fixture = dimensionalReportFixture()
  installFetch(() => ({ status: 200, body: { ...fixture, from: '2026-12-21T00:00:00Z' } }))
  await assert.rejects(fetchDimensionalReport(params, signal), /Invalid dimensional report scope/)
  installFetch(() => ({ status: 200, body: { ...fixture, org_id: 'org-5' } }))
  await assert.rejects(fetchDimensionalReport(params, signal), /Invalid dimensional report scope/)
  fixture.allocation.shares[0].unit = 'kWh'
  installFetch(() => ({ status: 200, body: fixture }))
  await assert.rejects(fetchDimensionalReport(params, signal), /Invalid dimensional report quantities/)
})

test('getBudgetCaps targets the flat budgets route with org_id', async () => {
  installFetch(call => {
    assert.equal(call.url, '/api/budgets?org_id=org-9')
    return {
      status: 200,
      body: {
        org_id: 'org-9', window: { from: 'x', to: 'y' }, credits_scale: '1 credit = 0.01 USD (wallet cents)',
        caps: [
          { id: 'usd_budget', used: { amount: 12.5, unit: 'USD', family: 'money', fidelity: 'metered' }, limit: 100, status: 'ok' },
          { id: 'carbon_cap', used: { amount: null, unit: 'gCO2e', family: 'impact', fidelity: 'unknown' }, limit: null, status: 'unknown' },
        ],
      },
    }
  })
  const caps = await getBudgetCaps('org-9')
  assert.equal(caps.caps[1].limit, null, 'carbon unknown must stay null, never 0')
  assert.equal(caps.caps[1].used.amount, null)
})

test('getCreditsLedger sends limit and reflects the served page', async () => {
  installFetch(call => {
    assert.equal(call.url, '/api/credits/ledger?org_id=org-2&limit=500')
    return { status: 200, body: { org_id: 'org-2', transactions: [], transaction_count: 100 } }
  })
  const view = await getCreditsLedger('org-2', 500)
  assert.equal(view.transaction_count, 100, 'the server clamped 500 -> 100; the page reflects the served count')
})

test('getRatesCatalog is session-scoped with no org query', async () => {
  installFetch(call => {
    assert.equal(call.url, '/api/rates/catalog')
    return {
      status: 200,
      body: {
        ref: {
          version: 'v2026-11-01.1', digest: 'sha256:abc123', generated_at: '2026-11-01T00:00:00Z',
          review_sla_days: 90, pack_digest: 'sha256:def456', notices: [], provenance: 'reference',
        },
        catalog: { schema_version: 1, version: 'v2026-11-01.1', generated_at: '2026-11-01T00:00:00Z', source: 'tool', models: [] },
      },
    }
  })
  const cat = await getRatesCatalog()
  assert.equal(cat.ref.digest, 'sha256:abc123')
  assert.deepEqual(cat.catalog.models, [])
})

// The three slice-5 call functions (units spend rollup + rates diff/promote)
// shipped together with their UI surfaces and the serving backend
// (ENTRY-AFTER-currencies-be merge order — delivery record slice 5).

test('getUnitSpendRollup builds the window query; empty window sends no from/to', async () => {
  installFetch(call => {
    assert.ok(call.url.startsWith('/api/units/spend?org_id=org-4'), `unexpected route: ${call.url}`)
    return { status: 200, body: unitSpendBody() }
  })
  const rollup = await getUnitSpendRollup('org-4', {
    from: '2026-10-01T00:00:00Z', to: '2026-11-01T00:00:00Z',
  })
  assert.equal(rollup.requests, 42)
  assert.equal(rollup.window.to, '2026-10-31T00:00:00Z', 'the SERVED window wins, not the request')
  assert.equal(rollup.lines[0].provenance, 'internal:request_logs')
  assert.equal(rollup.lines[1].provenance, 'internal:request_logs')
  assert.equal(rollup.pricing.pricing_catalog?.version, 'catalog-promoted-today', 'the current catalog citation stays separate from historical USD provenance')
  await getUnitSpendRollup('org-4')
  assert.equal(calls[0].url, '/api/units/spend?org_id=org-4&from=2026-10-01T00%3A00%3A00Z&to=2026-11-01T00%3A00%3A00Z')
  assert.equal(calls[1].url, '/api/units/spend?org_id=org-4', 'no bounds -> server default window')
})

test('unit spend preserves effective fractional bounds and carbon coverage notes', async () => {
  const note = '2 rows without usage excluded from the sum; 3 modeled rows use estimated usage; 4 modeled rows use unverified factors'
  const body = unitSpendBody()
  body.window = { from: '2026-10-01T00:00:00.000001Z', to: '2026-10-01T00:00:00.000009Z' }
  body.requests = 9
  body.lines[4] = { amount: 1, unit: 'gCO2e', family: 'impact', fidelity: 'estimated', provenance: 'carbon', note }
  body.unknown_usage_rows = 2
  installFetch(() => ({ status: 200, body }))
  const rollup = await getUnitSpendRollup('org-4')
  assert.equal(rollup.window.from, '2026-10-01T00:00:00.000001Z')
  assert.equal(rollup.window.to, '2026-10-01T00:00:00.000009Z')
  assert.equal(rollup.lines[4].note, note)
  assert.equal(rollup.unknown_usage_rows, 2)
  assert.equal(rollup.unmodeled_carbon_rows, 0)
})

test('units spend validates matching-org wire data while preserving optional future fields', async () => {
  const body = { ...unitSpendBody(), future_server_field: { retained: true } }
  body.requests = 42
  body.unknown_usage_rows = 2
  body.unmodeled_carbon_rows = 3
  body.legacy_cost_rows = 4
  installFetch(() => ({ status: 200, body }))
  const rollup = await getUnitSpendRollup('org-4')
  assert.equal(rollup.lines[0].amount, 0, 'known zero stays distinct from unknown')
  assert.equal(rollup.lines[1].amount, 0, 'empty pricing coverage makes the counterfactual an exact zero')
  assert.equal(rollup.requests, 42, 'the independently read request count can exceed the pricing count')
  assert.equal(rollup.unknown_usage_rows, 2)
  assert.equal(rollup.unmodeled_carbon_rows, 3)
  assert.equal(rollup.legacy_cost_rows, 4)
  assert.deepEqual(rollup.pricing, body.pricing)
})

test('units spend accepts producer coverage states, including zero-share list failures', async () => {
  const states = [
    { coverage_status: 'empty', unpriced_share: 0 },
    { coverage_status: 'complete', unpriced_share: 0 },
    { coverage_status: 'partial', unpriced_share: 0.25 },
    { coverage_status: 'partial', unpriced_share: 0, coverage_error: 'unpriced model list query failed' },
    { coverage_status: 'unknown', unpriced_share: null, coverage_error: 'coverage query failed' },
    { coverage_status: 'unknown', unpriced_share: 1 },
    { coverage_status: 'unknown', unpriced_share: 1, coverage_error: 'unpriced model list failed' },
  ]
  for (const pricing of states) {
    const body = unitSpendBody()
    body.pricing = { ...body.pricing, ...pricing }
    if (pricing.coverage_status === 'complete' || pricing.coverage_status === 'partial') {
      body.lines[1].fidelity = 'simulated'
    } else if (pricing.coverage_status === 'unknown') {
      body.lines[1].amount = null
      body.lines[1].fidelity = 'unknown'
    }
    installFetch(() => ({ status: 200, body }))
    assert.equal((await getUnitSpendRollup('org-4')).pricing.coverage_status, pricing.coverage_status)
  }
})

test('units spend validates counterfactual values against coverage, not separately read counts', async () => {
  const cases = [
    { actual: { amount: 0, fidelity: 'exact' }, counterfactual: { amount: 0, fidelity: 'exact' }, status: 'empty', requests: 9 },
    { actual: { amount: 4, fidelity: 'exact' }, counterfactual: { amount: 4, fidelity: 'simulated' }, status: 'complete', requests: 4 },
    { actual: { amount: 7, fidelity: 'exact' }, counterfactual: { amount: null, fidelity: 'unknown' }, status: 'unknown', requests: 7 },
    { actual: { amount: 4, fidelity: 'estimated' }, counterfactual: { amount: 6, fidelity: 'simulated' }, status: 'partial', requests: 3 },
    { actual: { amount: 4, fidelity: 'estimated' }, counterfactual: { amount: null, fidelity: 'unknown' }, status: 'partial', requests: 3 },
    { actual: { amount: 0, fidelity: 'exact' }, counterfactual: { amount: 0, fidelity: 'simulated' }, status: 'complete', requests: 2 },
  ]
  for (const item of cases) {
    const body = unitSpendBody()
    body.requests = item.requests
    body.lines[0].amount = item.actual.amount
    body.lines[0].fidelity = item.actual.fidelity
    body.lines[1].amount = item.counterfactual.amount
    body.lines[1].fidelity = item.counterfactual.fidelity
    body.pricing = { ...body.pricing, coverage_status: item.status,
      unpriced_share: item.status === 'empty' ? 0 : item.status === 'partial' ? 0.5 : item.status === 'complete' ? 0 : 1 }
    installFetch(() => ({ status: 200, body }))
    const rollup = await getUnitSpendRollup('org-4')
    assert.equal(rollup.lines[0].amount, item.actual.amount)
    assert.equal(rollup.lines[1].amount, item.counterfactual.amount)
    assert.equal(rollup.requests, item.requests)
  }
})

test('units spend rejects malformed successful responses as retryable API errors', async () => {
  const malformed = [
    (body: ReturnType<typeof unitSpendBody>) => { body.lines.pop() },
    (body: ReturnType<typeof unitSpendBody>) => { body.lines.reverse() },
    (body: ReturnType<typeof unitSpendBody>) => { body.lines[0].amount = Number.POSITIVE_INFINITY },
    (body: ReturnType<typeof unitSpendBody>) => { body.lines[0].amount = 4; body.lines[0].fidelity = 'simulated' },
    (body: ReturnType<typeof unitSpendBody>) => { body.lines[1].amount = 4; body.lines[1].fidelity = 'exact' },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.coverage_status = 'complete'; body.lines[1].fidelity = 'exact' },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.coverage_status = 'unknown'; body.pricing.unpriced_share = 1; body.lines[1].amount = 0; body.lines[1].fidelity = 'exact' },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.coverage_status = 'empty'; body.lines[1].amount = null; body.lines[1].fidelity = 'unknown' },
    (body: ReturnType<typeof unitSpendBody>) => { body.lines[0].fidelity = 'future-status' },
    (body: ReturnType<typeof unitSpendBody>) => { body.lines[0].fidelity = [] as unknown as string },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.unpriced_share = 1.5 },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.coverage_status = [] as unknown as string },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.coverage_status = 'complete'; body.pricing.unpriced_share = 0.5 },
    (body: ReturnType<typeof unitSpendBody>) => { body.pricing.coverage_error = 'failed'; body.pricing.coverage_status = 'complete' },
    (body: ReturnType<typeof unitSpendBody>) => { body.unknown_usage_rows = -1 },
    (body: ReturnType<typeof unitSpendBody>) => { body.window.to = 'not-a-date' },
    (body: ReturnType<typeof unitSpendBody>) => { body.window.to = '2026-10-31T24:00:00Z' },
    (body: ReturnType<typeof unitSpendBody>) => { body.window.to = '2026-02-30T00:00:00Z' },
    (body: ReturnType<typeof unitSpendBody>) => {
      body.window.from = '2026-10-01T00:00:00.000001Z'
      body.window.to = '2026-10-01T00:00:00.000000Z'
    },
  ]
  for (const corrupt of malformed) {
    const body = unitSpendBody()
    corrupt(body)
    installFetch(() => ({ status: 200, body }))
    await assert.rejects(getUnitSpendRollup('org-4'), (error: unknown) =>
      error instanceof Error && error.name === 'ApiError' && 'status' in error && error.status === 502)
  }
})

const mutation = (call: Call): boolean => {
  if (call.url === '/auth/csrf') return false // sendMutation bootstrap, not the action
  return true
}

test('units spend keeps the numerator, scale and unknown task denominator on the wire', async () => {
  const efficiency = {
    numerator_unit: 'USD', numerator_covered_request_rows: 2, failed_request_rows: 1, retried_request_rows: 1,
    per_request: { amount: 0.375, fidelity: 'exact', denominator_definition: 'request_log_rows',
      denominator_count: 2, scale: 1, denominator_covered_request_rows: 2 },
    per_1000_tokens: { amount: 0.5, fidelity: 'estimated', denominator_definition: 'input_plus_output_tokens',
      denominator_count: 1500, scale: 1000, denominator_covered_request_rows: 2 },
    per_successful_task: { amount: null, fidelity: 'unknown', denominator_definition: 'successful_tasks',
      denominator_count: null, scale: 1, denominator_covered_request_rows: 0 },
  }
  const body = { ...unitSpendBody(), requests: 2, efficiency }
  installFetch(() => ({ status: 200, body }))
  assert.deepEqual((await getUnitSpendRollup('org-4')).efficiency, efficiency)
  const incompleteTokenRate = { ...efficiency.per_1000_tokens, amount: null, fidelity: 'unknown',
    denominator_count: null, denominator_covered_request_rows: 1 }
  installFetch(() => ({ status: 200, body: { ...body, efficiency: { ...efficiency, per_1000_tokens: incompleteTokenRate } } }))
  assert.deepEqual((await getUnitSpendRollup('org-4')).efficiency?.per_1000_tokens, incompleteTokenRate)
  for (const patch of [
    { per_request: { ...efficiency.per_request, denominator_count: 42 } },
    { per_1000_tokens: { ...efficiency.per_1000_tokens, denominator_count: 0 } },
    { per_1000_tokens: { ...incompleteTokenRate, denominator_count: 1500 } },
    { per_successful_task: { ...efficiency.per_successful_task, amount: 0 } },
  ]) {
    installFetch(() => ({ status: 200, body: { ...body, efficiency: { ...efficiency, ...patch } } }))
    await assert.rejects(getUnitSpendRollup('org-4'), { status: 502 })
  }
})

test('diffRatesPack posts pack+reason as a mutation', async () => {
  installFetch(call => {
    if (call.url === '/auth/csrf') return { status: 200, body: { csrf_token: 'tok-18f' } }
    assert.equal(call.url, '/api/rates/diff')
    assert.equal(call.init.method, 'POST')
    assert.equal(call.init.body, JSON.stringify({ pack: '{"schema_version":1}', reason: 'review' }))
    return {
      status: 200,
      body: {
        from: R_REF, to: R_REF, rendered: '', added: 1, removed: 0, changed: 2,
        review_needed: false, flags: [], refused: false,
      },
    }
  })
  const report = await diffRatesPack('{"schema_version":1}', 'review')
  assert.equal(report.refused, false)
  assert.equal(calls.filter(mutation).length, 1, 'exactly one action request besides the CSRF bootstrap')
})

test('promoteRatesPack posts the mandatory reason verbatim', async () => {
  installFetch(call => {
    if (call.url === '/auth/csrf') return { status: 200, body: { csrf_token: 'tok-18f' } }
    assert.equal(call.url, '/api/rates/promote')
    assert.equal(call.init.body, JSON.stringify({ pack: 'P', reason: 'sla rollover' }))
    return { status: 200, body: { before: R_REF, after: R_REF, applied: true } }
  })
  const promo = await promoteRatesPack('P', 'sla rollover')
  assert.equal(promo.applied, true)
})

test('parseRatesRefusal extracts the 422 envelope only from a real refusal', async () => {
  installFetch(call => {
    if (call.url === '/auth/csrf') return { status: 200, body: { csrf_token: 'tok-18f' } }
    return {
      status: 422,
      body: {
        refused: true, refusal_reason: 'flag:price-dropped',
        report: { from: R_REF, to: R_REF, rendered: '', added: 0, removed: 0, changed: 0, review_needed: true, flags: [], refused: true },
      },
    }
  })
  const err = await diffRatesPack('P').then(() => null, (e: unknown) => e)
  assert.ok(err instanceof Error, 'refusal surfaces as ApiError')
  const env = parseRatesRefusal(err)
  assert.ok(env, 'the 422 body parses as a refusal envelope')
  assert.equal(env?.refusal_reason, 'flag:price-dropped')
  assert.equal(env?.report.review_needed, true)
  // non-422 / non-refusal bodies return null, never a half envelope
  assert.equal(parseRatesRefusal(new Error('x')), null)
  assert.equal(parseRatesRefusal({ status: 422, body: '{"error":"bad pack"}' }), null)
})

const R_REF = {
  version: 'v2026-11-01.1', digest: 'sha256:aaa', generated_at: '2026-11-01T00:00:00Z',
  review_sla_days: 90, pack_digest: 'sha256:bbb', notices: [], provenance: 'reference',
}
