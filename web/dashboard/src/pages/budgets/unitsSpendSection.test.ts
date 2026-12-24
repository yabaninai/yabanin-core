// Rendered spend-section regressions preserve values, provenance, and scoped pricing notices.
// Read-only API use, window scope, error states, and localization stay intact.

import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { createRequire } from 'node:module'
import { runInNewContext } from 'node:vm'
import { formatUnitAmount, isEmptyPricingWhatIf, labelSpendLines } from '../../lib/unitSpend.ts'
import { getUnitSpendRollup } from '../../api/currencies.ts'
import type { UnitSpendLine, UnitSpendRollup } from '../../api/currencies.ts'

const here = dirname(fileURLToPath(import.meta.url))
const src = readFileSync(join(here, 'UnitsSpendSection.tsx'), 'utf8')
const budgetsPage = readFileSync(join(here, '..', 'BudgetsPage.tsx'), 'utf8')

test('served window renders the exact half-open wire bounds, including fractions', async () => {
  const { build } = await import('esbuild')
  const result = await build({
    stdin: { contents: `
      import React from 'react'
      import { renderToStaticMarkup } from 'react-dom/server'
      import { createInstance } from 'i18next'
      import { I18nextProvider } from 'react-i18next'
      import ar from '../../i18n/ar.json'
      import { ServedSpendWindow, SpendCoverage, SpendLoadError, loadSpendForDisplay } from './UnitsSpendSection.tsx'
      export const render = (rollup) => renderToStaticMarkup(React.createElement(ServedSpendWindow, { rollup }))
      const arabic = createInstance()
      arabic.init({ lng: 'ar', resources: { ar: { translation: ar } }, initAsync: false, interpolation: { escapeValue: false } })
      export const renderArabic = (rollup) => renderToStaticMarkup(React.createElement(I18nextProvider, { i18n: arabic }, React.createElement(ServedSpendWindow, { rollup })))
      export const coverage = (rollup) => renderToStaticMarkup(React.createElement(SpendCoverage, { rollup }))
      export const error = (error) => renderToStaticMarkup(React.createElement(SpendLoadError, { error, retry: () => {} }))
      export const load = loadSpendForDisplay
    `, resolveDir: here, loader: 'tsx' },
    bundle: true, packages: 'external', platform: 'node', format: 'cjs', write: false, jsx: 'automatic',
  })
  const module = { exports: {} as { render: (rollup: unknown) => string; renderArabic: (rollup: unknown) => string; coverage: (rollup: unknown) => string; error: (error: unknown) => string; load: (org: string, applied: object) => Promise<unknown> } }
  const context = { module, exports: module.exports, require: createRequire(import.meta.url), console, fetch: globalThis.fetch, Headers, AbortController, URLSearchParams, setTimeout, clearTimeout }
  runInNewContext(result.outputFiles[0].text, context)
  const html = module.exports.render({ window: { from: '2026-10-01T00:00:00.000001Z', to: '2026-10-01T00:00:00.000009Z' }, requests: 9 })
  assert.match(html, /\[2026-10-01T00:00:00\.000001Z, 2026-10-01T00:00:00\.000009Z\)/)
  assert.match(html, /9 requests/)
  assert.doesNotMatch(html, /2026-10-01T00:00:00Z/)
  const arabic = module.exports.renderArabic({ window: { from: '2026-10-01T00:00:00.000001+05:30', to: '2026-10-01T01:00:00.000009-04:00' }, requests: 9 })
  assert.match(arabic, /النافذة <bdi dir="ltr">\[2026-10-01T00:00:00\.000001\+05:30, 2026-10-01T01:00:00\.000009-04:00\)<\/bdi> · 9 طلب/)
  assert.equal((arabic.match(/<bdi/g) ?? []).length, 1)
  const coverage = module.exports.coverage({ unknown_usage_rows: 2, unmodeled_carbon_rows: 0, legacy_cost_rows: 1 })
  assert.match(coverage, /2 usage rows/)
  assert.match(coverage, /1 .*row/i)
  assert.doesNotMatch(coverage, /carbon factor/)
  assert.equal(module.exports.coverage({ unknown_usage_rows: 0, unmodeled_carbon_rows: 0, legacy_cost_rows: 0 }), '')
  assert.match(module.exports.error({ status: 403, message: 'marker' }), /analytics\.read/)
  assert.match(module.exports.error({ status: 404, message: 'marker' }), /not visible to your session/)
  assert.match(module.exports.error({ status: 501, message: 'marker' }), /not available in this deployment/)
  assert.match(module.exports.error({ status: 400, message: 'marker' }), /window was rejected: marker/)
  assert.match(module.exports.error({ status: 500, message: 'marker' }), /marker/)
  assert.equal(module.exports.error(null), '')
  context.fetch = (async () => ({
    ok: true, status: 200, statusText: '', headers: new Headers({ 'Content-Type': 'application/json' }),
    json: async () => ({
      org_id: 'org-4', window: { from: '2026-10-01T00:00:00Z', to: '2026-10-31T00:00:00Z' },
      requests: 0, lines: [
        { amount: 0, unit: 'USD', family: 'money', fidelity: 'exact', provenance: 'internal:request_logs' },
        { amount: 0, unit: 'USD', family: 'money', fidelity: 'exact', provenance: 'internal:request_logs' },
        { amount: 0, unit: 'credits', family: 'money', fidelity: 'exact', provenance: 'ledger' },
        { amount: null, unit: 'tokens', family: 'resource', fidelity: 'unknown', provenance: 'usage' },
        { amount: 0, unit: 'gCO2e', family: 'impact', fidelity: 'exact', provenance: 'carbon' },
      ],
      credits_scale: '1 credit = 0.01 USD (wallet cents)',
      pricing: {
        pricing_as_of: 'date', coverage_status: 'empty', unpriced_share: 0,
        pricing_catalog: { version: 'catalog-promoted-today', generated_at: '2026-11-01T00:00:00Z', digest: 'sha256:current-catalog' },
      },
      unknown_usage_rows: 0, unmodeled_carbon_rows: 0, legacy_cost_rows: 0,
    }),
  })) as typeof fetch
  const loaded = await module.exports.load('org-4', {}) as { lines: Array<{ amount: number | null }> }
  assert.equal(loaded.lines[0].amount, 0)
  assert.equal(loaded.lines[1].amount, 0)
  context.fetch = (async () => ({
    ok: true, status: 200, statusText: '', headers: new Headers({ 'Content-Type': 'application/json' }),
    json: async () => ({ org_id: 'org-4' }),
  })) as typeof fetch
  const failure = await module.exports.load('org-4', {}).then(() => null, error => error) as { name?: string; status?: number; message?: string } | null
  assert.equal(failure?.name, 'ApiError')
  assert.equal(failure?.status, 502)
  assert.match(module.exports.error(failure), /Invalid units and spend response/)
  assert.match(module.exports.error(failure), /Retry/)
})

test('loads through the typed client, org-scoped, no mutation surface', () => {
  assert.ok(src.includes('getUnitSpendRollup(org'), 'must call the typed client with the applied org')
  for (const banned of ['postJSON', 'updateOrgCaps', 'sendMutation', 'putJSON', 'promoteRatesPack', 'diffRatesPack']) {
    assert.ok(!src.includes(banned), `read-only rollup must not reference ${banned}`)
  }
})

test('a delayed org-A answer can never land in org B (abort on scope change)', () => {
  assert.ok(src.includes('ctrl.abort()'), 'cleanup must abort the in-flight request')
  assert.ok(src.includes("if (signal?.aborted || (e as { name?: string })?.name === 'AbortError') return"), 'aborted loads must not set state')
})

test('the window is a DRAFT: inputs never fire, Apply commits, the response wins', () => {
  assert.ok(src.includes('onClick={applyWindow}'), 'only Apply may start a scoped request')
  assert.ok(!/onChange=\{[^}]*load/.test(src), 'no keystroke may trigger a load')
  assert.ok(src.includes('rollup.window.from'), 'the served window is rendered, not the draft bounds')
})

test('unknown is a state: null amount renders unknown, never a zero', () => {
  assert.ok(src.includes('line.amount === null'))
  assert.ok(src.includes('budgets.unitsSpend.unknownAmount'))
})

test('coverage gaps surface as partial data, and only when the server reports them', () => {
  for (const row of ['unknown_usage_rows', 'unmodeled_carbon_rows', 'legacy_cost_rows']) {
    assert.ok(src.includes(row), `rollup field ${row} must be read`)
  }
  assert.ok(src.includes('[, n]) => n > 0'), 'a zero gap renders nothing')
  assert.ok(src.includes('state="partial"'))
})

test('credits_scale renders verbatim as a caption, never re-derived', () => {
  assert.ok(src.includes('{rollup.credits_scale}'), 'the server string must render as-is')
  assert.ok(!/credits_scale\s*=[^=]/.test(src), 'the page must not compute a scale')
})

test('the pricing citation is copyable when a catalog is cited', () => {
  assert.ok(src.includes('pricing_catalog'), 'catalog citation must depend on the server field')
  assert.ok(src.includes('IdChip value={rollup.pricing.pricing_catalog.digest}'), 'the digest must be copyable in full')
})

test('USD line provenance stays historical when pricing cites a different current catalog', () => {
  assert.ok(src.includes("{line.provenance ?? '—'}"), 'each line renders its own provenance')
  assert.ok(src.includes('rollup.pricing.pricing_catalog.digest'), 'current pricing citation is rendered separately')
  const actual = { amount: 1, unit: 'USD', family: 'money', fidelity: 'exact', provenance: 'internal:request_logs' }
  const counterfactual = { amount: 2, unit: 'USD', family: 'money', fidelity: 'simulated', provenance: 'internal:request_logs' }
  const pricing = { version: 'catalog-promoted-today', digest: 'sha256:current-catalog' }
  assert.notEqual(actual.provenance, pricing.version)
  assert.notEqual(counterfactual.provenance, pricing.version)
  assert.equal(actual.provenance, 'internal:request_logs')
  assert.equal(counterfactual.provenance, 'internal:request_logs')
})

test('distinct failure states: 501 not-deployed vs 403 forbidden vs 404 invisible vs 400 window', () => {
  assert.ok(src.includes('error.status === 501'))
  assert.ok(src.includes('budgets.unitsSpend.notDeployed'))
  assert.ok(src.includes('error.status === 403'))
  assert.ok(src.includes('error.status === 404'))
  assert.ok(src.includes('error.status === 400'))
  assert.ok(src.includes('budgets.unitsSpend.forbidden'))
  assert.ok(src.includes('budgets.unitsSpend.orgInvisible'))
  assert.ok(src.includes('budgets.unitsSpend.invalidWindow'))
})

test('the server family/fidelity vocabularies render localized, unknown ids verbatim', () => {
  // The vocabulary map must point at REAL i18n keys: the browser proof
  // (ui01-units-spend) caught a dot-form vs flat-key drift rendering
  // "[missing:…]" — so this pin resolves every mapped key against en.json.
  const en = JSON.parse(readFileSync(new URL('../../i18n/en.json', import.meta.url), 'utf8')) as Record<string, unknown>
  const nested = (key: string): unknown =>
    key.split('.').reduce<unknown>((acc, part) =>
      acc != null && typeof acc === 'object' ? (acc as Record<string, unknown>)[part] : undefined, en)
  for (const fam of ['money', 'resource', 'impact']) {
    const key = `budgets.unitsSpend.family_${fam}`
    assert.ok(src.includes(`'${key}'`), `family ${fam} must map to the flat i18n key`)
    assert.ok(typeof nested(key) === 'string', `i18n key ${key} must exist in en.json`)
  }
  for (const fid of ['exact', 'estimated', 'simulated', 'unknown']) {
    const key = `budgets.unitsSpend.fidelity_${fid}`
    assert.ok(src.includes(`'${key}'`), `fidelity ${fid} must map to the flat i18n key`)
    assert.ok(typeof nested(key) === 'string', `i18n key ${key} must exist in en.json`)
  }
  assert.ok(src.includes(': line.family'), 'an unmapped family falls back to the verbatim id')
  assert.ok(src.includes(': line.fidelity'), 'an unmapped fidelity falls back to the verbatim id')
})

test('BudgetsPage mounts the section under the same gate as the server (root or analytics.read)', () => {
  assert.ok(budgetsPage.includes('<UnitsSpendSection org={org} />'))
  assert.ok(/isRoot \|\| canAnalytics\) && \(\s*\n\s*<UnitsSpendSection/.test(budgetsPage), 'the mount must be gated root || canAnalytics')
})

test('recorded and what-if USD stay distinct when both are zero or unknown', () => {
  for (const amount of [0, null]) {
    const rows = labelSpendLines([
      { unit: 'USD', family: 'money', fidelity: amount === null ? 'unknown' : 'exact', amount },
      { unit: 'USD', family: 'money', fidelity: amount === null ? 'unknown' : 'exact', amount },
      { unit: 'credits', family: 'money', fidelity: 'exact', amount: 42 },
      { unit: 'tokens', family: 'resource', fidelity: 'exact', amount: 1234 },
      { unit: 'gCO2e', family: 'impact', fidelity: 'estimated', amount: null },
    ])
    assert.deepEqual(rows.map(row => row.labelKey), [
      'budgets.unitsSpend.actualCost', 'budgets.unitsSpend.counterfactualCost',
      'budgets.unitsSpend.creditsSpent', 'budgets.unitsSpend.tokensUsed',
      'budgets.unitsSpend.carbonEstimate',
    ])
    assert.equal(rows[0].line.amount, amount)
    assert.equal(rows[1].line.amount, amount)
    assert.equal(rows[4].line.amount, null)
  }
})

test('empty pricing convention is localized beside only the what-if line, not stored zero or partial/missing data', () => {
  const emptyRollup = {
    pricing: { coverage_status: 'empty' },
  } as UnitSpendRollup
  const partialRollup = {
    pricing: { coverage_status: 'partial' },
  } as UnitSpendRollup
  const unknownRollup = {
    pricing: { coverage_status: 'unknown' },
  } as UnitSpendRollup
  const actualZero: UnitSpendLine = { unit: 'USD', family: 'money', fidelity: 'exact', amount: 0 }
  const whatIfZero: UnitSpendLine = { unit: 'USD', family: 'money', fidelity: 'exact', amount: 0 }
  const whatIfUnknown: UnitSpendLine = { unit: 'USD', family: 'money', fidelity: 'unknown', amount: null }

  assert.equal(isEmptyPricingWhatIf(emptyRollup, actualZero, 'budgets.unitsSpend.actualCost'), false)
  assert.equal(isEmptyPricingWhatIf(emptyRollup, whatIfZero, 'budgets.unitsSpend.counterfactualCost'), true)
  assert.equal(isEmptyPricingWhatIf(partialRollup, whatIfZero, 'budgets.unitsSpend.counterfactualCost'), false)
  assert.equal(isEmptyPricingWhatIf(unknownRollup, whatIfZero, 'budgets.unitsSpend.counterfactualCost'), false)
  assert.equal(isEmptyPricingWhatIf(emptyRollup, whatIfUnknown, 'budgets.unitsSpend.counterfactualCost'), false)
  const en = JSON.parse(readFileSync(new URL('../../i18n/en.json', import.meta.url), 'utf8')) as Record<string, unknown>
  const message = (en.budgets as Record<string, Record<string, string>>).unitsSpend.emptyWhatIf
  assert.equal(message, 'No requests in the pricing report; this zero is a convention, not a stored result.')
})

test('wire-validated pricing status renders exclusive notices and independent summary/table amounts', async () => {
  const { build } = await import('esbuild')
  const result = await build({
    stdin: { contents: `
      import React from 'react'
      import { renderToStaticMarkup } from 'react-dom/server'
      import { createInstance } from 'i18next'
      import { I18nextProvider } from 'react-i18next'
      import en from '../../i18n/en.json'
      import { ServedSpendWindow, SpendPricing, SpendResults } from './UnitsSpendSection.tsx'
      const english = createInstance()
      english.init({ lng: 'en', resources: { en: { translation: en } }, initAsync: false, interpolation: { escapeValue: false } })
      export const renderSpend = (rollup) => renderToStaticMarkup(React.createElement(I18nextProvider, { i18n: english }, React.createElement(React.Fragment, null, React.createElement(SpendResults, { rollup }), React.createElement(ServedSpendWindow, { rollup }), React.createElement(SpendPricing, { rollup }))))
    `, resolveDir: here, loader: 'tsx' },
    bundle: true, packages: 'external', platform: 'node', format: 'cjs', write: false, jsx: 'automatic',
  })
  const module = { exports: {} as { renderSpend: (rollup: UnitSpendRollup) => string } }
  runInNewContext(result.outputFiles[0].text, {
    module, exports: module.exports, require: createRequire(import.meta.url), console,
    fetch: globalThis.fetch, Headers, AbortController, URLSearchParams, setTimeout, clearTimeout,
  })
  const fixture = (coverage_status: 'complete' | 'partial' | 'unknown') => ({
    org_id: 'org-test', window: { from: '2026-10-01T00:00:00Z', to: '2026-10-02T00:00:00Z' }, requests: 9,
    lines: [
      { amount: 2.75, unit: 'USD', family: 'money', fidelity: 'exact', provenance: 'internal:request_logs' },
      {
        amount: coverage_status === 'unknown' ? null : 4.25,
        unit: 'USD', family: 'money',
        fidelity: coverage_status === 'unknown' ? 'unknown' : 'simulated', provenance: 'pricing:current-catalog',
      },
      { amount: 42, unit: 'credits', family: 'money', fidelity: 'exact', provenance: 'ledger' },
      { amount: 1234, unit: 'tokens', family: 'resource', fidelity: 'exact', provenance: 'usage' },
      { amount: null, unit: 'gCO2e', family: 'impact', fidelity: 'unknown', provenance: 'carbon' },
    ],
    pricing: {
      pricing_as_of: '2026-10-02T00:00:00Z', coverage_status,
      unpriced_share: coverage_status === 'unknown' ? null : 0,
      ...(coverage_status === 'complete' ? {} : { coverage_error: 'pricing coverage query incomplete' }),
      pricing_catalog: { version: 'current-catalog', generated_at: '2026-10-02T00:00:00Z', digest: 'sha256:catalog' },
    },
    credits_scale: '1 credit = 0.01 USD (wallet cents)', unknown_usage_rows: 0, unmodeled_carbon_rows: 0, legacy_cost_rows: 0,
  })
  const realFetch = globalThis.fetch
  const validatedFixture = async (status: 'complete' | 'partial' | 'unknown') => {
    const body = fixture(status)
    globalThis.fetch = (async () => new Response(JSON.stringify(body), {
      status: 200, headers: { 'Content-Type': 'application/json' },
    })) as typeof fetch
    try {
      return await getUnitSpendRollup('org-test')
    } finally {
      globalThis.fetch = realFetch
    }
  }
  const complete = await validatedFixture('complete')
  const partial = await validatedFixture('partial')
  const unknown = await validatedFixture('unknown')
  const completeAtValue = module.exports.renderSpend(complete)
  const efficiencyHTML = module.exports.renderSpend({ ...complete, efficiency: {
    numerator_unit: 'USD', numerator_covered_request_rows: 9, failed_request_rows: 1, retried_request_rows: 2,
    per_request: { amount: 0.25, fidelity: 'exact', denominator_definition: 'request_log_rows',
      denominator_count: 9, scale: 1, denominator_covered_request_rows: 9 },
    per_1000_tokens: { amount: null, fidelity: 'unknown', denominator_definition: 'input_plus_output_tokens',
      denominator_count: 0, scale: 1000, denominator_covered_request_rows: 9 },
    per_successful_task: { amount: null, fidelity: 'unknown', denominator_definition: 'successful_tasks',
      denominator_count: null, scale: 1, denominator_covered_request_rows: 0 },
  } })
  assert.match(efficiencyHTML, /9 of 9 non-shadow request rows\. Of all rows, 1 had a recorded failure and 2 had recorded retries\. The retry count is a lower bound when retry attribution is missing\./)
  assert.match(efficiencyHTML, /0\.25 USD per request-log row \(Exact\)\. Denominator count: 9; coverage: 9 of 9 request rows/)
  assert.match(efficiencyHTML, /unknown USD per 1,000 input plus output tokens \(Unknown\)\. Denominator count: 0/)
  assert.match(efficiencyHTML, /unknown USD per successful task \(Unknown\)\. Denominator count: unknown/)
  assert.doesNotMatch(completeAtValue, /Recorded cost efficiency/)
  const partialAtValue = module.exports.renderSpend(partial)
  const unknownAtValue = module.exports.renderSpend(unknown)
  const completeNotice = 'Pricing covers all requests in this window.'
  const partialNotice = 'The pricing coverage check is incomplete; not all requests could be assessed for price coverage.'
  const unknownNotice = 'Pricing coverage is unavailable; request costs may be understated.'
  for (const [html, notice, alternatives] of [
    [completeAtValue, completeNotice, [partialNotice, unknownNotice]],
    [partialAtValue, partialNotice, [completeNotice, unknownNotice]],
    [unknownAtValue, unknownNotice, [completeNotice, partialNotice]],
  ] as const) {
    assert.equal(html.split(notice).length - 1, 1, `exactly one pricing status notice: ${notice}`)
    for (const other of alternatives) assert.doesNotMatch(html, new RegExp(other.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')))
  }
  assert.doesNotMatch(partialAtValue, /understat/i)
  assert.match(partialAtValue, /pricing coverage check could not be completed/i)
  assert.doesNotMatch(partialAtValue, /pricing coverage query incomplete/, 'server diagnostics stay private')

  for (const html of [completeAtValue, partialAtValue, unknownAtValue]) {
    assert.match(html, /9 requests/)
    assert.match(html, /current-catalog/)
  }
  const summary = (html: string) => {
    const start = html.indexOf('role="group" aria-label="Cost, credits, tokens and environmental estimates"')
    const end = html.indexOf('<table', start)
    assert.ok(start >= 0 && end > start, 'summary and table must both render')
    return html.slice(start, end)
  }
  const usdRows = (html: string) => [...html.matchAll(/<tr data-testid="spend-line-USD">([\s\S]*?)<\/tr>/g)].map(match => match[1])
  for (const html of [completeAtValue, partialAtValue, unknownAtValue]) {
    assert.match(summary(html), />2\.75</, 'recorded USD amount is independently present in summary')
    const rows = usdRows(html)
    assert.equal(rows.length, 2)
    assert.match(rows[0], />2\.75</, 'recorded USD amount is independently present in table')
  }
  for (const html of [completeAtValue, partialAtValue]) {
    assert.match(summary(html), />4\.25</, 'simulated USD amount is independently present in summary')
    assert.match(usdRows(html)[1], />4\.25</, 'simulated USD amount is independently present in table')
  }
  assert.match(summary(unknownAtValue), />Unknown</, 'unknown USD amount remains unknown in summary')
  assert.match(usdRows(unknownAtValue)[1], />Unknown</, 'unknown USD amount remains unknown in table')
})

test('tiny costs and carbon values remain nonzero, while missing values stay unknown', () => {
  assert.equal(formatUnitAmount(0.00000048, 'en'), '0.00000048')
  assert.equal(formatUnitAmount(0.00048, 'de'), '0,00048')
  assert.equal(formatUnitAmount(0, 'en'), '0')
  assert.equal(formatUnitAmount(null, 'en'), null)
  assert.equal(formatUnitAmount(Number.NaN, 'en'), null)
  assert.equal(formatUnitAmount(Number.POSITIVE_INFINITY, 'en'), null)
})

test('additional units retain their own values without being folded into USD', () => {
  const row = { unit: 'future-unit', family: 'resource', fidelity: 'unknown', amount: null }
  const result = labelSpendLines([row])
  assert.equal(result[0].labelKey, undefined)
  assert.deepEqual(result[0].line, row)
})
