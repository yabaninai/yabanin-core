import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import type { RatesCatalogBody } from '../api/currencies'
import { ApiError } from '../api/transport.ts'
import { ratesCatalogFailure, tokenRateState } from './ratesPageState.ts'

const here = dirname(fileURLToPath(import.meta.url))
const pageSource = readFileSync(join(here, 'RatesPage.tsx'), 'utf8')
const appSource = readFileSync(join(here, '..', 'App.tsx'), 'utf8')

test('catalog stays read-only — mutations live only in the root-gated promotion section', () => {
  assert.ok(pageSource.includes('getRatesCatalog'), 'the catalog must load via the typed client')
  for (const banned of ['postJSON', 'sendMutation', '/rates/diff', '/rates/promote']) {
    assert.ok(!pageSource.includes(banned), `the page must not call mutations directly: ${banned}`)
  }
  assert.ok(pageSource.includes('RatesPromotionSection'), 'slice 5 mounts the promotion workflow below the catalog')
})

const offlinePack = JSON.parse(readFileSync(new URL(
  '../../../../pkg/pricing/testdata/offline-rates-next.pack.json', import.meta.url,
), 'utf8')) as { catalog: RatesCatalogBody }

for (const [model, expected] of [['known', 'known'], ['free', 'free'], ['unknown', 'unknown']]) {
  test(`catalog token rates: ${model}`, () => {
    const entry = offlinePack.catalog.models.find(row => row.model === model)
    assert.ok(entry)
    assert.equal(tokenRateState(entry.rates), expected)
  })
}

test('an absent token rate is unknown, even alongside an explicit zero', () => {
  assert.equal(tokenRateState(undefined), 'unknown')
  assert.equal(tokenRateState([{ axis: 'input', unit: 'per_1m_tokens', amount: 0 }]), 'unknown')
})

test('a zero and a positive token rate are known, not free', () => {
  assert.equal(tokenRateState([
    { axis: 'output', unit: 'per_1m_tokens', amount: 2.5 },
    { axis: 'input', unit: 'per_1m_tokens', amount: 0 },
  ]), 'known')
})

test('non-finite amounts do not count as known token rates', () => {
  assert.equal(tokenRateState([
    { axis: 'input', unit: 'per_1m_tokens', amount: Infinity },
    { axis: 'output', unit: 'per_1m_tokens', amount: 0 },
  ]), 'unknown')
})

test('an unavailable catalog is distinct from session and load failures', () => {
  assert.deepEqual(ratesCatalogFailure(new ApiError(501, 'not mounted')), { kind: 'unavailable' })
  assert.deepEqual(ratesCatalogFailure(new ApiError(401, 'unauthorized')), { kind: 'session' })
  assert.deepEqual(ratesCatalogFailure(new ApiError(403, 'forbidden')), { kind: 'session' })
  assert.deepEqual(ratesCatalogFailure(new ApiError(500, 'catalog failed')), { kind: 'failed', message: 'catalog failed' })
  assert.deepEqual(ratesCatalogFailure(new TypeError('Failed to fetch')), { kind: 'failed' })
})

test('loading is a distinct state, never a blank panel', () => {
  assert.ok(pageSource.includes('<StateNotice state="loading" />'))
})

test('the citation is the audit anchor: digest renders copyable (IdChip)', () => {
  assert.ok(pageSource.includes('IdChip value={catalog.ref.digest}'), 'the committed digest must be copyable in full')
  assert.ok(pageSource.includes('IdChip value={catalog.ref.pack_digest}'))
})

test('catalog notices surface as warnings, never silently dropped', () => {
  assert.ok(pageSource.includes('catalog.ref.notices?.length'))
  assert.ok(pageSource.includes('state="warning"'))
})

test('entries render through the Astra DataTable with an explicit empty answer', () => {
  assert.ok(pageSource.includes('DataTable'))
  assert.ok(pageSource.includes('empty={t(\'rates.emptyModels\')}'))
})

test('App wires the route as anySession (server gate = any admin session)', () => {
  assert.match(appSource, /const pageComponents = \{[^}]*\brates:\s*RatesPage\b/, 'the rates route must map to RatesPage')
  assert.match(appSource, /const CurrentPage = pageComponents\[page\][\s\S]*<CurrentPage\s*\/>/, 'App must render the registered component')
  assert.match(appSource, /id: 'rates',[^\n]*access: \{ anySession: true \}/, 'the rates nav item must allow any admin session')
  assert.ok(appSource.includes('anySession?: boolean'), 'NavAccess documents the anySession gate')
})
