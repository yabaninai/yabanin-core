import { afterEach, test } from 'node:test'
import assert from 'node:assert/strict'
import { fetchCreditTransactions, fetchLowBalanceOrgs } from './credits.ts'
import { fetchDimensionalComponents, hasNextDimensionalPage } from './dimensions.ts'
import { ApiError } from './transport.ts'

const originalFetch = globalThis.fetch
afterEach(() => { globalThis.fetch = originalFetch })

function response(body: unknown) {
  globalThis.fetch = async () => new Response(JSON.stringify(body), {
    status: 200, headers: { 'Content-Type': 'application/json' },
  })
}

test('a fresh database with null low-balance IDs renders an empty list', async () => {
  response({ threshold_cents: -500, count: 0, org_ids: null })
  const result = await fetchLowBalanceOrgs()
  assert.deepEqual(result.org_ids, [])
  assert.equal(result.org_ids.includes('seed-org'), false)
})

test('a new organization with no transactions has an iterable list', async () => {
  response({ org_id: 'new-org', limit: 50, count: 0, txns: null })
  assert.deepEqual((await fetchCreditTransactions('new-org')).txns, [])
})

test('nonempty low-balance IDs survive normalization', async () => {
  response({ threshold_cents: -500, count: 1, org_ids: ['low-org'] })
  assert.deepEqual((await fetchLowBalanceOrgs()).org_ids, ['low-org'])
})

test('missing or malformed lists do not become healthy empty results', async () => {
  for (const org_ids of [undefined, 'bad', [42], null]) {
    response({ threshold_cents: -500, count: 1, org_ids })
    await assert.rejects(fetchLowBalanceOrgs(), /Invalid low-balance/)
  }
  response({ org_id: 'org', count: 1, txns: null })
  await assert.rejects(fetchCreditTransactions('org'), /Invalid credit transaction/)
})

const dimensionalOrg = 'aabbccdd-0011-2233-4455-66778899aabb'
const foreignDimensionalOrg = 'bbccddaa-0011-2233-4455-66778899aabb'
const dimensionalRow = {
  event_id: 'e', component_id: 'c', request_id: 'req & 1', tenant_id: dimensionalOrg,
  meter: 'energy', unit: 'kWh', quantity: '9007199254740993.000001', precision: 'exact',
  source_kind: 'sensor', source_ref: 'sensor-1', method: 'measured', factor_version: 'v1',
  event_time: '2026-12-01T00:00:00Z', effective_time: '2026-12-01T00:00:00Z',
  boundary: 'measurement', lifecycle: 'final',
}

test('dimensional read sends the selected scope and preserves decimal text', async () => {
  let actual = ''
  globalThis.fetch = async input => {
    actual = String(input)
    const { quantity: _quantity, factor_version: _factor, ...unknown } = dimensionalRow
    return Response.json({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, request_id: 'req & 1', total: 2, components: [
      dimensionalRow, { ...unknown, event_id: 'f', component_id: 'd', precision: 'unknown' },
    ] })
  }
  const page = await fetchDimensionalComponents(dimensionalOrg, 'req & 1', 2)
  const url = new URL(actual, 'https://example.test')
  assert.equal(url.pathname, '/api/admin/dimensions/components')
  assert.equal(url.searchParams.get('org_id'), dimensionalOrg)
  assert.equal(url.searchParams.get('request_id'), 'req & 1')
  assert.equal(url.searchParams.has('tenant_id'), false)
  assert.equal(url.searchParams.get('page_size'), '50')
  assert.equal(url.searchParams.get('page'), '2')
  assert.equal(page.tenant_id, dimensionalOrg)
  assert.equal(page.components[0].quantity, '9007199254740993.000001')
  assert.equal(page.components[1].quantity, undefined)
})

test('dimensional denial and malformed numeric quantities are not empty success', async () => {
  globalThis.fetch = async () => new Response('', { status: 404 })
  await assert.rejects(fetchDimensionalComponents(foreignDimensionalOrg, '', 1), error => error instanceof ApiError && error.status === 404)
  response({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, total: 1, components: [{ ...dimensionalRow, quantity: 1 }] })
  await assert.rejects(fetchDimensionalComponents(dimensionalOrg, '', 1), /Invalid dimensional component response/)
  response({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, total: 0, components: [] })
  assert.deepEqual((await fetchDimensionalComponents(dimensionalOrg, '', 1)).components, [])
})

test('dimensional pagination follows the snapshot total, including empty out-of-range pages', async () => {
  for (const [total, page, expected] of [[0, 1, false], [50, 1, false], [51, 1, true], [51, 2, false], [51, 3, false]]) {
    assert.equal(hasNextDimensionalPage(total, page), expected, `total=${total}, page=${page}`)
  }
  for (const invalid of [-1, 1.5, Number.MAX_SAFE_INTEGER + 1]) {
    response({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, total: invalid, components: [] })
    await assert.rejects(fetchDimensionalComponents(dimensionalOrg, '', 1), /Invalid dimensional component response/)
  }
  response({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, total: 51, components: [] })
  const outOfRange = await fetchDimensionalComponents(dimensionalOrg, '', 3)
  assert.equal(outOfRange.total, 51)
  assert.deepEqual(outOfRange.components, [])
  assert.equal(hasNextDimensionalPage(outOfRange.total, 3), false)
})

test('dimensional response accepts UUID spelling variants only for the selected organization', async () => {
  const selected = 'AABBCCDD00112233445566778899AABB'
  const canonical = dimensionalOrg
  response({ org_id: canonical, tenant_id: canonical, total: 0, components: [] })
  assert.equal((await fetchDimensionalComponents(selected, '', 1)).org_id, canonical)
  for (const foreign of [
    foreignDimensionalOrg,
    'aabbccdd-0011-2233-4455-66778899aabc',
  ]) {
    response({ org_id: foreign, tenant_id: foreign, total: 0, components: [] })
    await assert.rejects(fetchDimensionalComponents(selected, '', 1), /Invalid dimensional component response/)
  }
  response({ org_id: canonical, tenant_id: foreignDimensionalOrg, total: 0, components: [] })
  await assert.rejects(fetchDimensionalComponents(selected, '', 1), /Invalid dimensional component response/)
})

test('dimensional responses reject mismatched envelope or row scope', async () => {
  const page = { org_id: dimensionalOrg, tenant_id: dimensionalOrg, request_id: 'req & 1', total: 1, components: [dimensionalRow] }
  for (const invalid of [
    { ...page, org_id: foreignDimensionalOrg },
    { ...page, tenant_id: foreignDimensionalOrg },
    { ...page, request_id: 'other' },
    { ...page, request_id: undefined },
    { ...page, components: [{ ...dimensionalRow, tenant_id: foreignDimensionalOrg }] },
    { ...page, components: [{ ...dimensionalRow, tenant_id: undefined }] },
    { ...page, components: [{ ...dimensionalRow, request_id: 'other' }] },
    { ...page, components: [{ ...dimensionalRow, request_id: undefined }] },
  ]) {
    response(invalid)
    await assert.rejects(fetchDimensionalComponents(dimensionalOrg, 'req & 1', 1), /Invalid dimensional component response/)
  }
  response(page)
  await assert.rejects(fetchDimensionalComponents(dimensionalOrg, '', 1), /Invalid dimensional component response/)
  response({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, total: 1, components: [dimensionalRow] })
  assert.equal((await fetchDimensionalComponents(dimensionalOrg, '', 1)).components[0].request_id, 'req & 1')
  response({ ...page, total: 0, components: [] })
  assert.deepEqual((await fetchDimensionalComponents(dimensionalOrg, 'req & 1', 1)).components, [])
})
