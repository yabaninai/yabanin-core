import { afterEach, before, test } from 'node:test'
import assert from 'node:assert/strict'
import { createRequire } from 'node:module'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import type { ComponentType } from 'react'
import { fetchCreditTransactions, fetchLowBalanceOrgs } from './credits.ts'
import { fetchDimensionalComponents, fetchDimensionalReport, hasNextDimensionalPage, saveDimensionalReport, type DimensionalPage } from './dimensions.ts'
import { ApiError, resetCsrf } from './transport.ts'

const here = dirname(fileURLToPath(import.meta.url))
const dashboardRoot = join(here, '..', '..')
const dashboardRequire = createRequire(join(dashboardRoot, 'package.json'))
let DimensionalComponentsResult: ComponentType<{
  data: DimensionalPage
  page: number
  onPageChange: (page: number) => void
  showProvenance?: boolean
}>
let loadSavedDimensionalReport: typeof import('../pages/SavedDimensionalReport').loadSavedDimensionalReport
let DimensionalComponents: ComponentType<{ orgId: string }>

before(async () => {
  const esbuild = dashboardRequire('esbuild')
  const result = await esbuild.build({
    stdin: {
      contents: `export { DimensionalComponents, DimensionalComponentsResult } from './DimensionalComponents';
        export { loadSavedDimensionalReport } from './SavedDimensionalReport';`,
      resolveDir: join(here, '..', 'pages'),
    },
    bundle: true,
    packages: 'external',
    format: 'esm',
    platform: 'node',
    jsx: 'automatic',
    write: false,
    logLevel: 'silent',
  })
  const dependencies = ['react', 'react-dom/server', 'react/jsx-runtime', 'react-i18next', 'i18next']
  const moduleURLs = new Map(dependencies.map(dependency => [dependency, import.meta.resolve(dependency)]))
  const code = result.outputFiles[0].text.replace(/from (["'])([^"']+)\1/g, (statement, _quote: string, dependency: string) => {
    const url = moduleURLs.get(dependency)
    return url ? `from ${JSON.stringify(url)}` : statement
  })
  const bundleURL = `data:text/javascript;charset=utf-8,${encodeURIComponent(code)}`
  ;({ DimensionalComponents, DimensionalComponentsResult, loadSavedDimensionalReport } = await import(bundleURL))
})

const renderI18n = createInstance()
await renderI18n.use(initReactI18next).init({
  lng: 'en',
  resources: { en: { translation: {
    dimensional: {
      title: 'Dimensional observations', allRequests: 'All requests',
      scope: 'Organization: {{org}} · Tenant: {{tenant}} · Request: {{request}}',
      empty: 'No observations in this scope.',
      pairHelp: 'Both fields are optional together. Matching is exact and case-sensitive. Clear both fields to remove the filter.',
      emptyPage: 'This page has no observations, but {{total}} exist in this scope.',
      page: 'Page {{page}}', request: 'Request', meter: 'Meter', value: 'Value', unit: 'Unit', precision: 'Precision',
      previous: 'Previous page', next: 'Next page',
      presetProvenance: 'Method and factor version',
    },
    states: { noData: 'No data' }, common: { unknown: 'Unknown' },
  } } },
  interpolation: { escapeValue: false },
  react: { useSuspense: false },
})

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

const savedReport = {
  org_id: dimensionalOrg, tenant_id: dimensionalOrg, request_id: 'req & 1',
  from: '2026-12-01T00:00:00Z', to: '2026-12-02T00:00:00Z', definition_version: 1,
  total: 1, components: [dimensionalRow],
}

test('saved report PUT sends the exact request and time filters with CSRF', async () => {
  resetCsrf()
  const definition = { request_id: 'req & 1', from: '2026-12-01T00:00:00.000000001Z', to: '2026-12-02T00:00:00Z' }
  let writes = 0
  globalThis.fetch = async (input, init) => {
    if (input === '/auth/csrf') return Response.json({ csrf_token: 'fixture-csrf' })
    writes++
    assert.equal(String(input), `/api/admin/dimensions/report-presets?org_id=${dimensionalOrg}`)
    assert.equal(init?.method, 'PUT')
    assert.equal(new Headers(init?.headers).get('X-CSRF-Token'), 'fixture-csrf')
    assert.deepEqual(JSON.parse(String(init?.body)), definition)
    return new Response(null, { status: 204 })
  }
  await saveDimensionalReport(dimensionalOrg, definition)
  assert.equal(writes, 1)
  resetCsrf()
})

test('saved report reopens by organization and page without overriding its persisted scope', async () => {
  globalThis.fetch = async (input, init) => {
    assert.equal(String(input), `/api/admin/dimensions/report-presets?org_id=${dimensionalOrg}&page=1`)
    assert.equal(init?.cache, 'no-store')
    return Response.json(savedReport)
  }
  const data = await fetchDimensionalReport(dimensionalOrg, 1)
  const rendered = renderToStaticMarkup(createElement(I18nextProvider, { i18n: renderI18n },
    createElement(DimensionalComponentsResult, { data, page: 1, onPageChange: () => {}, showProvenance: true }),
  ))
  assert.match(rendered, /req &amp; 1/)
  assert.match(rendered, /9007199254740993\.000001/)
  assert.match(rendered, /kWh/)
  assert.match(rendered, /measured · v1/)
})

test('saved report rejects a different tenant, unknown definition version and revoked scope', async () => {
  response({ ...savedReport, tenant_id: foreignDimensionalOrg })
  await assert.rejects(fetchDimensionalReport(dimensionalOrg, 1), /Invalid dimensional component response/)
  response({ ...savedReport, definition_version: 2 })
  await assert.rejects(fetchDimensionalReport(dimensionalOrg, 1), /Invalid saved dimensional report response/)
  globalThis.fetch = async () => new Response('', { status: 404 })
  await assert.rejects(fetchDimensionalReport(dimensionalOrg, 1), error => error instanceof ApiError && error.status === 404)
})

test('saved report GET conflict shows translated replacement guidance and preserves the API error', async () => {
  const serverMessage = 'saved report definition is invalid; save a replacement'
  globalThis.fetch = async () => Response.json({ error: serverMessage }, { status: 409 })
  await assert.rejects(fetchDimensionalReport(dimensionalOrg, 1), error =>
    error instanceof ApiError && error.status === 409 && error.message === `API error 409: ${serverMessage}`)

  const { default: es } = await import('../i18n/es.json', { with: { type: 'json' } })
  const i18n = createInstance()
  await i18n.init({ lng: 'es', resources: { es: { translation: es } } })
  await assert.rejects(loadSavedDimensionalReport(dimensionalOrg, 1, new AbortController().signal, i18n.t), {
    message: 'El informe guardado no es válido. Guarda uno válido para sustituirlo.',
  })
})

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
  assert.equal(url.searchParams.has('meter'), false)
  assert.equal(url.searchParams.has('unit'), false)
  assert.equal(url.searchParams.get('page_size'), '50')
  assert.equal(url.searchParams.get('page'), '2')
  assert.equal(page.tenant_id, dimensionalOrg)
  assert.equal(page.components[0].quantity, '9007199254740993.000001')
  assert.equal(page.components[1].quantity, undefined)
})

test('dimensional meter and unit scope preserves known and unknown rows', async () => {
  const group = { meter: 'usage.cost', unit: 'USD' }
  const exact = { ...dimensionalRow, ...group, quantity: '0.02', precision: 'exact' }
  const unknown = { ...exact, component_id: 'unknown', quantity: undefined, precision: 'unknown' }
  const payload = { org_id: dimensionalOrg, tenant_id: dimensionalOrg, ...group, total: 2, components: [exact, unknown] }
  globalThis.fetch = async input => {
    const url = new URL(String(input), 'https://example.test')
    assert.deepEqual(url.searchParams.getAll('meter'), ['usage.cost'])
    assert.deepEqual(url.searchParams.getAll('unit'), ['USD'])
    return Response.json(payload)
  }
  const page = await fetchDimensionalComponents(dimensionalOrg, '', 1, { group })
  assert.equal(page.total, 2)
  assert.deepEqual(page.components.map(row => [row.quantity, row.precision]), [['0.02', 'exact'], [undefined, 'unknown']])
  const html = renderToStaticMarkup(createElement(I18nextProvider, { i18n: renderI18n },
    createElement(DimensionalComponentsResult, { data: page, page: 1, onPageChange: () => {} }),
  ))
  assert.match(html, /<dt>Meter:<\/dt><dd[^>]*>usage\.cost<\/dd><dt>Unit:<\/dt><dd[^>]*>USD<\/dd>/)
  assert.match(html, /<td>0\.02<\/td><td[^>]*>USD<\/td><td>exact<\/td>/)
  assert.match(html, /<td>Unknown<\/td><td[^>]*>USD<\/td><td>unknown<\/td>/)

  for (const invalid of [
    { ...payload, unit: undefined },
    { ...payload, components: [exact, { ...unknown, unit: 'EUR' }] },
    { ...payload, components: [exact, { ...unknown, meter: 'usage.baseline' }] },
  ]) {
    response(invalid)
    await assert.rejects(fetchDimensionalComponents(dimensionalOrg, '', 1, { group }), /Invalid dimensional component response/)
  }
})

test('dimensional pair URL preserves escaped values exactly once', async () => {
  const group = { meter: 'energy+heat', unit: 'kW h ' }
  globalThis.fetch = async input => {
    const { searchParams } = new URL(String(input), 'https://example.test')
    assert.deepEqual(searchParams.getAll('meter'), ['energy+heat'])
    assert.deepEqual(searchParams.getAll('unit'), ['kW h '])
    return Response.json({ org_id: dimensionalOrg, tenant_id: dimensionalOrg, ...group, total: 0, components: [] })
  }
  const page = await fetchDimensionalComponents(dimensionalOrg, '', 1, { group })
  assert.equal(page.unit, 'kW h ')
})

test('dimensional read rejects malformed envelopes before validating rows', async () => {
  for (const payload of [null, { org_id: dimensionalOrg, tenant_id: dimensionalOrg, total: 0, components: {} }]) {
    response(payload)
    await assert.rejects(fetchDimensionalComponents(dimensionalOrg, '', 1), /Invalid dimensional component response/)
  }
})

test('dimensional pair inputs reference shared help and the empty notice includes the applied pair', () => {
  const form = renderToStaticMarkup(createElement(I18nextProvider, { i18n: renderI18n },
    createElement(DimensionalComponents, { orgId: dimensionalOrg }),
  ))
  const descriptions = [...form.matchAll(/<input[^>]*aria-describedby="([^"]+)"/g)].map(match => match[1])
  assert.equal(descriptions.length, 2)
  assert.equal(descriptions[0], descriptions[1])
  assert.ok(form.includes(`id="${descriptions[0]}" class="basis-full text-sm">Both fields are optional together.`))

  const data = { org_id: dimensionalOrg, tenant_id: dimensionalOrg, request_id: 'req-1', meter: 'usage.cost', unit: 'USD ', total: 0, components: [] }
  const html = renderToStaticMarkup(createElement(I18nextProvider, { i18n: renderI18n },
    createElement(DimensionalComponentsResult, { data, page: 1, onPageChange: () => {} }),
  ))
  assert.match(html, /role="status".*No observations in this scope\..*Request: req-1.*<dd[^>]*>usage\.cost<\/dd>.*<dd[^>]*>USD <\/dd>/)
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

function renderDimensionalResult(total: number, page: number, components = [dimensionalRow]) {
  const data = { org_id: dimensionalOrg, tenant_id: dimensionalOrg, total, components }
  return renderToStaticMarkup(createElement(I18nextProvider, { i18n: renderI18n },
    createElement(DimensionalComponentsResult, { data, page, onPageChange: () => {} }),
  ))
}

test('rendered dimensional pagination distinguishes 50 from 51 and empty-page from scope-empty', () => {
  const atFifty = renderDimensionalResult(50, 1)
  assert.match(atFifty, /<button[^>]*disabled="">Previous page<\/button>/)
  assert.match(atFifty, /<button[^>]*disabled="">Next page<\/button>/)

  const atFiftyOne = renderDimensionalResult(51, 1)
  assert.match(atFiftyOne, /<button[^>]*disabled="">Previous page<\/button>/)
  assert.match(atFiftyOne, /<button[^>]*>Next page<\/button>/)
  assert.doesNotMatch(atFiftyOne, /<button[^>]*disabled="">Next page<\/button>/)

  const emptyLaterPage = renderDimensionalResult(51, 2, [])
  assert.match(emptyLaterPage, /This page has no observations, but 51 exist in this scope\./)
  assert.doesNotMatch(emptyLaterPage, /No observations in this scope\./)
  assert.match(emptyLaterPage, /<button type="button" class="btn-secondary">Previous page<\/button>/)
  assert.doesNotMatch(emptyLaterPage, /<button type="button" class="btn-secondary" disabled="">Previous page<\/button>/)
  assert.match(emptyLaterPage, /<button[^>]*disabled="">Next page<\/button>/)

  const emptyScope = renderDimensionalResult(0, 1, [])
  assert.match(emptyScope, /No observations in this scope\./)
  assert.doesNotMatch(emptyScope, /This page has no observations/)
  assert.match(emptyScope, /<button[^>]*disabled="">Previous page<\/button>/)
  assert.match(emptyScope, /<button[^>]*disabled="">Next page<\/button>/)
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
