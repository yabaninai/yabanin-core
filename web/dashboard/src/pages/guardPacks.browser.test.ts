import assert from 'node:assert/strict'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'
import { isDeepStrictEqual } from 'node:util'
import { chromium, expect, type Browser, type Locator, type Page, type Request } from '@playwright/test'
import { build } from 'vite'
import type { GuardPackRow } from '../api/guardPacks.ts'

const origin = 'http://dashboard.test'
const packs = `${origin}/api/guard-packs`
const activeManifest = 'c'.repeat(64)
const alphaManifests = { '1': 'a'.repeat(64), '2': 'b'.repeat(64) }
const sample = 'sample-id-42'
type AlphaVersion = keyof typeof alphaManifests

async function pageBundle() {
  const entry = fileURLToPath(new URL('./guardPacks.harness.tsx', import.meta.url))
  const source = `
    import { createRoot } from 'react-dom/client'
    import { GuardPacksPage } from './GuardPacksPage'
    import '../i18n/index'
    import styles from '../index.css?inline'
    const sheet = document.createElement('style')
    sheet.textContent = styles
    document.head.append(sheet)
    createRoot(document.getElementById('root')).render(<GuardPacksPage />)
  `
  const result = await build({
    root: fileURLToPath(new URL('../../', import.meta.url)),
    configFile: false, logLevel: 'error',
    plugins: [{
      name: 'guard-packs-test',
      resolveId: id => id === entry ? entry : undefined,
      load: id => id === entry ? source : undefined,
    }],
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false, emptyOutDir: false, copyPublicDir: false,
      lib: { entry, formats: ['iife'], name: 'GuardPacksTest' },
    },
  })
  const outputs = Array.isArray(result) ? result : 'output' in result ? [result] : []
  const chunk = outputs.flatMap(out => out.output).find(file => file.type === 'chunk' && file.isEntry)
  assert.ok(chunk?.type === 'chunk')
  return chunk.code
}

type Inventory = {
  version?: AlphaVersion; listedActive?: string; revision?: unknown; unavailable?: boolean; listUnavailable?: boolean; signed?: boolean
  rows?: GuardPackRow[]
  state?: { active_version: string; previous_version: string; active_manifest_sha256: string }
}

async function mount(t: TestContext, browser: Browser, code: string, inventory: Inventory = {}) {
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1360, height: 900 }, serviceWorkers: 'block' })
  t.after(() => page.close())
  page.setDefaultTimeout(5000)
  await page.route('**/*', route => route.abort())
  await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: '<main id="root"></main>' }))
  await page.route(`${origin}/auth/csrf`, route => route.fulfill({ json: { csrf_token: 'fixture' } }))
  await page.route(url => url.origin === origin && url.pathname === '/api/audit-logs', route => route.fulfill({ json: { audit_logs: [] } }))
  await page.route(packs, route => {
    if (inventory.listUnavailable) return route.fulfill({ status: 503, json: { error: 'inventory unavailable' } })
    return route.fulfill({ json: {
      active_version: inventory.listedActive ?? inventory.state?.active_version ?? 'beta@7',
      previous_version: inventory.state?.previous_version ?? '',
      packs: inventory.rows ?? [
        {
          dir: 'alpha', pack_id: 'alpha', pack_version: inventory.version ?? '1', files: 1,
          signature_declared: inventory.signed ?? false,
          coverage: [{ rule_id: 'raw-only', ev_ids: ['EV-A01'], evidence_test: 'inventory-only' }],
        },
        { dir: 'beta', pack_id: 'beta', pack_version: '7', files: 1, signature_declared: false },
      ],
    } })
  })
  await page.route(`${packs}/status`, route => {
    if (inventory.unavailable) return route.fulfill({ status: 503, json: { error: 'status unavailable' } })
    return route.fulfill({ json: {
      active_version: 'beta@7', previous_version: '', staged_version: '',
      revision: 'revision' in inventory ? inventory.revision : 4,
      active_manifest_sha256: activeManifest,
      runtime: { active_pack_loadable: true, check: 'Fixture manifest loaded' },
      ...inventory.state,
    } })
  })
  await page.goto(`${origin}/`)
  await page.addScriptTag({ content: code })
  return page
}

function packRow(page: Page, id: string) {
  return page.getByTestId('guardpacks-packs').getByRole('row').filter({ has: page.getByText(id, { exact: true }) })
}

function packProof(version: AlphaVersion) {
  return { pack_id: 'alpha', pack_version: version, digest: 'd'.repeat(64), manifest_sha256: alphaManifests[version] }
}

function validationReply(version: AlphaVersion) {
  return { status: 'valid', ...packProof(version), detectors: 1 }
}

function signedReply() {
  const validation = validationReply('1')
  const signedCoverage = {
    pack_id: 'alpha', pack_version: '1', digest: validation.digest, key_id: 'test-2026',
    scenarios: [
      { ev_id: 'EV-A01', state: 'unknown', reason: '' },
      { ev_id: 'EV-A02', state: 'covered', reason: '' },
      { ev_id: 'EV-A03', state: 'partial', reason: '<em>Needs review</em>' },
      { ev_id: 'EV-A04', state: 'not_covered', reason: 'Outside pack scope' },
      { ev_id: 'EV-A05', state: 'unknown', reason: '' },
      { ev_id: 'EV-A06', state: 'covered', reason: '' },
      { ev_id: 'EV-A07', state: 'unknown', reason: '' },
      { ev_id: 'EV-A08', state: 'unknown', reason: '' },
    ],
  }
  return { ...validation, signed_coverage: signedCoverage }
}

const comparisonURL = `${packs}/compare-coverage`
const comparisonBody = {
  pack_id: 'alpha',
  current: { version: '2', manifest_sha256: alphaManifests['2'], digest: 'e'.repeat(64), key_id: 'test-2027' },
  previous: { version: '1', manifest_sha256: alphaManifests['1'], digest: 'd'.repeat(64), key_id: 'test-2026' },
}
const comparisonReply = {
  current: {
    pack_id: 'alpha', pack_version: '2', digest: 'e'.repeat(64), key_id: 'test-2027',
    scenarios: [
      { ev_id: 'EV-A01', state: 'covered', reason: '' },
      { ev_id: 'EV-A02', state: 'covered', reason: '' },
      { ev_id: 'EV-A03', state: 'partial', reason: 'Review limited\r\nto receipts' },
      { ev_id: 'EV-A04', state: 'not_covered', reason: 'Outside pack scope' },
      { ev_id: 'EV-A05', state: 'unknown', reason: '' },
      { ev_id: 'EV-A06', state: 'unknown', reason: '' },
      { ev_id: 'EV-A07', state: 'unknown', reason: '' },
      { ev_id: 'EV-A08', state: 'unknown', reason: '' },
    ],
  },
  previous: signedReply().signed_coverage,
  changed_scenarios: ['EV-A01', 'EV-A03', 'EV-A06'],
}

async function selectSignedPair(t: TestContext, browser: Browser, code: string) {
  const page = await mount(t, browser, code, { rows: [
    { dir: 'alpha/versions/1', pack_id: 'alpha', pack_version: '1', files: 1, signature_declared: true },
    { dir: 'alpha/versions/2', pack_id: 'alpha', pack_version: '2', files: 1, signature_declared: true },
  ] })
  const panel = page.getByTestId('guardpacks-comparison')
  const current = panel.getByTestId('guardpacks-comparison-current')
  const previous = panel.getByTestId('guardpacks-comparison-previous')
  const submit = panel.getByTestId('guardpacks-comparison-submit')
  const requests: string[] = []
  page.on('request', request => { if (request.method() !== 'GET') requests.push(request.url()) })
  await page.getByTestId('guardpacks-simulate-pick-alpha/versions/2').click()
  await page.getByTestId('guardpacks-sample-input').fill(sample)
  const reviews = [
    signedReply(),
    { ...validationReply('2'), digest: 'e'.repeat(64), signed_coverage: comparisonReply.current },
  ]
  for (const review of reviews) {
    const version = review.pack_version
    await expect(panel).toHaveCount(0)
    await page.route(`${packs}/validate`, route => route.fulfill({ json: review }), { times: 1 })
    const validate = page.getByTestId(`guardpacks-validate-alpha/versions/${version}`)
    await clickPost(page, 'validate', validate, { pack_id: 'alpha', version })
    await expect(page.getByTestId(`guardpacks-activate-alpha/versions/${version}`)).toBeEnabled()
  }
  await expect(current).toHaveValue('')
  await expect(previous).toHaveValue('')
  await expect(submit).toBeDisabled()
  await current.selectOption('alpha/versions/2')
  await expect(previous.locator('option[value="alpha/versions/2"]')).toHaveCount(0)
  await expect(submit).toBeDisabled()
  await previous.selectOption('alpha/versions/1')
  await expect(submit).toBeEnabled()
  assert.deepEqual(requests, [`${packs}/validate`, `${packs}/validate`])
  requests.length = 0
  return { page, current, previous, submit, requests }
}

async function expectComparisonReadOnly(page: Page) {
  await expectActiveStatus(page)
  await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision 4')
  await expect(page.getByTestId('guardpacks-simulate-pack')).toHaveText('Pack under preview: alpha@2')
  await expect(page.getByTestId('guardpacks-sample-input')).toHaveValue(sample)
}

async function expectSignedReviewsCleared(page: Page) {
  await expect(page.getByTestId('guardpacks-comparison')).toHaveCount(0)
  await expect(page.getByTestId('guardpacks-comparison-result')).toHaveCount(0)
  await expect(page.getByTestId(/^guardpacks-coverage-alpha(?:\/versions\/[12])?$/)).toHaveCount(0)
  await expect(page.getByTestId('guardpacks-activate-alpha/versions/1')).toBeDisabled()
  await expect(page.getByTestId('guardpacks-activate-alpha/versions/2')).toBeDisabled()
}

async function expectSignedComparison(result: Locator) {
  await expect(result).toBeVisible()
  await expect(result.getByRole('status')).toContainText('3 of 8 scenarios changed')
  const headers = result.getByRole('columnheader')
  await expect(headers.nth(1)).toContainText('alpha@2')
  await expect(headers.nth(1)).toContainText('test-2027')
  await expect(headers.nth(1)).toContainText('e'.repeat(64))
  await expect(headers.nth(2)).toContainText('alpha@1')
  await expect(headers.nth(2)).toContainText('test-2026')
  await expect(headers.nth(2)).toContainText('d'.repeat(64))
  const rows = result.locator('tbody tr')
  await expect(rows).toHaveCount(8)
  const expected = [
    ['EV-A01', 'true', /^Covered$/, /^Unknown$/],
    ['EV-A02', 'false', /^Covered$/, /^Covered$/],
    ['EV-A03', 'true', /^Partially covered\s*"Review limited\\r\\nto receipts"$/, /^Partially covered\s*<em>Needs review<\/em>$/],
    ['EV-A04', 'false', /^Not covered\s*Outside pack scope$/, /^Not covered\s*Outside pack scope$/],
    ['EV-A05', 'false', /^Unknown$/, /^Unknown$/],
    ['EV-A06', 'true', /^Unknown$/, /^Covered$/],
    ['EV-A07', 'false', /^Unknown$/, /^Unknown$/],
    ['EV-A08', 'false', /^Unknown$/, /^Unknown$/],
  ] as const
  for (const [index, [id, changed, current, previous]] of expected.entries()) {
    const row = rows.nth(index)
    await expect(row.getByRole('rowheader')).toContainText(id)
    await expect(row).toHaveAttribute('data-changed', changed)
    await expect(row.getByRole('cell')).toHaveText([current, previous])
  }
  await expect(rows.nth(0).getByText('Claim changed', { exact: true })).toBeVisible()
  await expect(rows.nth(2).getByText('Reason changed', { exact: true })).toBeVisible()
  await expect(result.locator('em')).toHaveCount(0)
}

async function whileComparisonPending(
  page: Page, submit: Locator, change: () => Promise<void>,
  fixture: { action: string; body: object; reply: object } = {
    action: 'compare-coverage', body: comparisonBody, reply: comparisonReply,
  },
) {
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  await page.route(`${packs}/${fixture.action}`, async route => {
    await held
    await route.fulfill({ json: fixture.reply })
  }, { times: 1 })
  let pending: Request
  try {
    pending = await clickPost(page, fixture.action, submit, fixture.body)
    await expect(submit).toBeDisabled()
    await change()
  } finally {
    release()
  }
  const late = await pending.response()
  if (fixture.action === 'compare-sample') {
    assert.equal(late, null)
    assert.match(pending.failure()?.errorText ?? '', /ERR_ABORTED/)
  } else if (late) await late.finished()
  await expect(page.getByTestId('guardpacks-comparison-error')).toHaveCount(0)
  await expectComparisonReadOnly(page)
}

async function signedComparisonTests(t: TestContext, browser: Browser, code: string) {
  await t.test('explicit signed pair shows both declarations and reason-only changes without writing', async t => {
    const { page, previous, submit, requests } = await selectSignedPair(t, browser, code)
    await page.route(comparisonURL, route => route.fulfill({ json: comparisonReply }))
    const request = await clickPost(page, 'compare-coverage', submit, comparisonBody)
    assert.equal(request.headers()['x-csrf-token'], 'fixture')
    const result = page.getByTestId('guardpacks-comparison-result')
    await expectSignedComparison(result)
    await expectNoSampleEcho(result, [sample])
    await expectComparisonReadOnly(page)
    await expect(page.getByTestId('guardpacks-activate-alpha/versions/1')).toBeEnabled()
    await expect(page.getByTestId('guardpacks-activate-alpha/versions/2')).toBeEnabled()
    await previous.selectOption('')
    await expect(result).toHaveCount(0)
    await expect(submit).toBeDisabled()
    assert.deepEqual(requests, [comparisonURL])
  })

  const { previous, current } = comparisonReply
  for (const [name, status, json] of [
    ['access denied', 403, { error: 'private access detail' }],
    ['stale pins', 409, { error: 'private stale detail' }],
    ['substituted signer', 200, { ...comparisonReply, previous: { ...previous, key_id: current.key_id } }],
    ['missing reason change', 200, { ...comparisonReply, changed_scenarios: ['EV-A01', 'EV-A06'] }],
  ] as const) {
    await t.test(`comparison clears old declarations and reviews on ${name}`, async t => {
      const { page, submit, requests } = await selectSignedPair(t, browser, code)
      const result = page.getByTestId('guardpacks-comparison-result')
      await page.route(comparisonURL, route => route.fulfill({ json: comparisonReply }), { times: 1 })
      await clickPost(page, 'compare-coverage', submit, comparisonBody)
      await expect(result).toBeVisible()
      await page.route(comparisonURL, route => route.fulfill({ status, json }), { times: 1 })
      await clickPost(page, 'compare-coverage', submit, comparisonBody)
      const error = page.getByTestId('guardpacks-comparison-error')
      await expect(error).toBeVisible()
      await expect(error).toHaveAttribute('role', 'alert')
      await expectNoSampleEcho(error, [sample, 'private access detail', 'private stale detail'])
      await expectSignedReviewsCleared(page)
      await expectComparisonReadOnly(page)
      assert.deepEqual(requests, [comparisonURL, comparisonURL])
    })
  }

  await t.test('late comparison cannot overwrite a newly selected pair', async t => {
    const { page, current, previous, submit, requests } = await selectSignedPair(t, browser, code)
    const first = page.getByTestId('guardpacks-comparison-EV-A01').getByRole('cell')
    await whileComparisonPending(page, submit, async () => {
      await current.selectOption('alpha/versions/1')
      await expect(previous).toHaveValue('')
      await previous.selectOption('alpha/versions/2')
      await page.route(comparisonURL, route => route.fulfill({ json: {
        current: comparisonReply.previous, previous: comparisonReply.current, changed_scenarios: ['EV-A01', 'EV-A03', 'EV-A06'],
      } }))
      await clickPost(page, 'compare-coverage', submit, {
        pack_id: 'alpha', current: comparisonBody.previous, previous: comparisonBody.current,
      })
      await expect(first).toHaveText(['Unknown', 'Covered'])
    })
    await expect(first).toHaveText(['Unknown', 'Covered'])
    assert.deepEqual(requests, [comparisonURL, comparisonURL])
  })

  await t.test('late comparison cannot restore declarations after revalidation loses access', async t => {
    const { page, submit, requests } = await selectSignedPair(t, browser, code)
    await whileComparisonPending(page, submit, async () => {
      await page.route(`${packs}/validate`, route => route.fulfill({ status: 403, json: { error: 'access denied' } }))
      const validate = page.getByTestId('guardpacks-validate-alpha/versions/1')
      await clickPost(page, 'validate', validate, { pack_id: 'alpha', version: '1' })
      await expect(page.getByTestId('guardpacks-validation-alpha/versions/1')).toContainText('access denied')
    })
    await expectSignedReviewsCleared(page)
    assert.deepEqual(requests, [comparisonURL, `${packs}/validate`])
  })
}

const compareSampleURL = `${packs}/compare-sample`
const pairText = '  Ω🚀 VAULT-Z4  '
const sampleBody = { ...comparisonBody, sample: pairText }
const secondSampleBody = { ...comparisonBody, sample: '    🚀 CHECK-Q8' }
const sampleCanaries = [sample, 'VAULT-Z4', 'CHECK-Q8', '🚀', 'server detail']
const changedMatches = {
  current: {
    pack_id: 'alpha', pack_version: '2', key_id: 'test-2027', digest: 'e'.repeat(64), at_finding_limit: false,
    matches: [
      { rule_id: 'token', rule_version: 'r2', start_byte: 2, end_byte: 4 },
      { rule_id: 'token', rule_version: 'r2', start_byte: 9, end_byte: 17 },
    ],
  },
  previous: {
    pack_id: 'alpha', pack_version: '1', key_id: 'test-2026', digest: 'd'.repeat(64), at_finding_limit: false,
    matches: [{ rule_id: 'marker', rule_version: 'r1', start_byte: 4, end_byte: 8 }],
  },
  matches_changed: true, comparison_at_limit: false,
}
const sameMatches = {
  ...changedMatches, matches_changed: false,
  current: { ...changedMatches.current, matches: changedMatches.previous.matches },
}

async function sampleComparison(t: TestContext, browser: Browser, code: string) {
  const pair = await selectSignedPair(t, browser, code)
  const { page } = pair
  const containsSample = (text: string) => sampleCanaries.some(value => text.includes(value))
  let leaked = false
  page.on('console', message => { leaked ||= containsSample(message.text()) })
  page.on('request', request => { leaked ||= containsSample(request.url()) })
  t.after(() => assert.equal(leaked, false, 'comparison input appeared in a URL or console message'))
  const field = (name: string) => page.getByTestId('guardpacks-sample-compare-' + name)
  const input = field('input')
  const run = field('submit')
  await expect(input).toHaveValue('')
  await expect(run).toBeDisabled()
  return { ...pair, field, input, run, result: field('result') }
}

async function expectPrivateSample(page: Page) {
  await expectNoSampleEcho(page.locator('body'), sampleCanaries)
  const retained = await page.evaluate(needles => {
    const persisted = JSON.stringify([localStorage, sessionStorage, document.cookie, location.href])
    return needles.some(text => persisted.includes(text))
  }, sampleCanaries)
  assert.equal(retained, false, 'comparison input should not persist in browser storage')
  await expectComparisonReadOnly(page)
}

async function expectMatchColumns(current: Locator, previous: Locator) {
  await expect(current).toContainText('alpha@2')
  await expect(current).toContainText('test-2027')
  await expect(current).toContainText('e'.repeat(64))
  await expect(previous).toContainText('alpha@1')
  await expect(previous).toContainText('test-2026')
  await expect(previous).toContainText('d'.repeat(64))
  await expect(current.locator('tbody td')).toHaveText(['token', 'r2', '[2, 4)', 'token', 'r2', '[9, 17)'])
  await expect(previous.locator('tbody td')).toHaveText(['marker', 'r1', '[4, 8)'])
}

async function expectNoMatchJump(page: Page) {
  await expect(page.getByTestId(/^guardpacks-sample-compare-(jump|difference)-/)).toHaveCount(0)
  await expect(page.getByText(/First difference at match|No match at this position/)).toHaveCount(0)
}

async function jumpToDifference(page: Page, side: 'current' | 'previous', key: 'Enter' | 'Space') {
  const jump = page.getByTestId('guardpacks-sample-compare-jump-' + side)
  await expect(jump).toHaveAccessibleName('Go to difference in ' + side + ' version')
  await expect(jump).toHaveJSProperty('tagName', 'BUTTON')
  await jump.focus()
  await page.keyboard.press(key)
  const target = page.getByTestId('guardpacks-sample-compare-difference-' + side)
  await expect(target).toHaveAttribute('tabindex', '-1')
  await expect(target).toBeFocused()
  await expect(target).toBeInViewport({ ratio: 0.9 })
  return target
}

async function expectScrolledMatch(target: Locator) {
  const viewport = await target.evaluate(row => {
    const table = row.closest('table')!
    const pane = table.parentElement!
    const header = table.tHead!
    return {
      scrolled: pane.scrollTop > 0 && pane.scrollHeight > pane.clientHeight,
      sticky: getComputedStyle(header).position === 'sticky',
      visible: row.getBoundingClientRect().top >= header.getBoundingClientRect().bottom,
    }
  })
  assert.deepEqual(viewport, { scrolled: true, sticky: true, visible: true })
}

function numberedMatches(count: number) {
  return Array.from({ length: count }, (_, index) => ({
    rule_id: 'number-' + (index + 1), rule_version: 'r1', start_byte: 4, end_byte: 8,
  }))
}

async function matchNavigationTests(t: TestContext, browser: Browser, code: string) {
  await t.test('keyboard jumps align independently paged results and focus the first changed version', async t => {
    const { page, input, run, result, requests, field } = await sampleComparison(t, browser, code)
    const matches = numberedMatches(123)
    matches[99].rule_version = 'r2'
    matches[100].rule_id = 'later'
    await page.route(compareSampleURL, route => route.fulfill({ json: {
      ...changedMatches,
      current: { ...changedMatches.current, matches },
      previous: { ...changedMatches.previous, matches: numberedMatches(123) },
    } }))
    await input.fill(pairText)
    await clickPost(page, 'compare-sample', run, sampleBody)
    await expect(input).toHaveValue('')
    await expect(result).toContainText('First difference at match 100')
    const now = field('difference-current')
    const prior = field('difference-previous')
    await expect(now).toHaveCount(0)
    await expect(prior).toHaveCount(0)
    await field('previous-next').click()
    await expect(prior.getByRole('cell')).toHaveText(['number-100', 'r1', '[4, 8)'])
    await expect(now).toHaveCount(0)
    await field('previous-next').click()
    await expect(prior).toHaveCount(0)
    await expect(field('previous').locator('tbody tr').first()).toContainText('number-101')

    await jumpToDifference(page, 'current', 'Enter')
    await expectScrolledMatch(now)
    await expectScrolledMatch(prior)
    await expect(now.getByRole('cell')).toHaveText(['number-100', 'r2', '[4, 8)'])
    await expect(prior.getByRole('cell')).toHaveText(['number-100', 'r1', '[4, 8)'])
    await field('current-next').click()
    await expect(now).toHaveCount(0)
    await expect(prior).toBeVisible()
    await jumpToDifference(page, 'previous', 'Space')
    await expect(now.getByRole('cell')).toHaveText(['number-100', 'r2', '[4, 8)'])
    await expect(input).toHaveValue('')
    await expectPrivateSample(page)
    await input.fill(secondSampleBody.sample)
    await expectNoMatchJump(page)
    await expect(result).toHaveCount(0)
    assert.deepEqual(requests, [compareSampleURL])
  })

  await t.test('a shorter version focuses its missing-match notice on the last full page', async t => {
    const { page, input, run, result, requests, field } = await sampleComparison(t, browser, code)
    await page.route(compareSampleURL, route => route.fulfill({ json: {
      ...changedMatches,
      current: { ...changedMatches.current, matches: numberedMatches(101) },
      previous: { ...changedMatches.previous, matches: numberedMatches(100) },
    } }))
    await input.fill(pairText)
    await clickPost(page, 'compare-sample', run, sampleBody)
    await expect(result).toContainText('First difference at match 101')
    const notice = await jumpToDifference(page, 'previous', 'Enter')
    await expect(notice).toContainText('No match at this position')
    const previousRows = field('previous').locator('tbody tr')
    await expect(previousRows).toHaveCount(50)
    await expect(previousRows.first()).toContainText('number-51')
    await expect(previousRows.last()).toContainText('number-100')
    await expect(field('previous-next')).toBeDisabled()
    await expect(field('current').locator('tbody tr')).toHaveCount(1)
    const match = await jumpToDifference(page, 'current', 'Space')
    await expect(match.getByRole('cell')).toHaveText(['number-101', 'r1', '[4, 8)'])
    await expect(input).toHaveValue('')
    await expectPrivateSample(page)
    await page.getByTestId('guardpacks-comparison-dismiss').click()
    await expectNoMatchJump(page)
    assert.deepEqual(requests, [compareSampleURL])
  })
}

async function sampleComparisonTests(t: TestContext, browser: Browser, code: string) {
  await t.test('only an explicit comparison sends the separate sample and shows ordered UTF-8 byte ranges', async t => {
    const { page, input, run, field, submit, previous, result, requests } = await sampleComparison(t, browser, code)
    await input.fill('Ω'.repeat(8193))
    await expect(field('invalid')).toBeVisible()
    await expect(run).toBeDisabled()
    await input.fill(' ')
    await expect(run).toBeEnabled()
    await input.fill(pairText)
    await page.route(comparisonURL, route => route.fulfill({ json: comparisonReply }))
    await clickPost(page, 'compare-coverage', submit, comparisonBody)
    const claims = page.getByTestId('guardpacks-comparison-result')
    await expect(claims).toBeVisible()
    await expect(input).toHaveValue(pairText)
    await expectPrivateSample(page)
    assert.deepEqual(requests, [comparisonURL])

    await page.route(compareSampleURL, route => route.fulfill({ json: changedMatches }), { times: 1 })
    const request = await clickPost(page, 'compare-sample', run, sampleBody)
    assert.equal(request.headers()['x-csrf-token'], 'fixture')
    await expect(input).toHaveValue('')
    await expect(result).toContainText('Reported matches changed.')
    await expect(field('limit')).toHaveCount(0)
    await expectMatchColumns(field('current'), field('previous'))
    await expectPrivateSample(page)
    await expect(page.getByTestId('guardpacks-activate-alpha/versions/1')).toBeEnabled()
    await expect(page.getByTestId('guardpacks-activate-alpha/versions/2')).toBeEnabled()

    await input.fill(secondSampleBody.sample)
    await expect(result).toHaveCount(0)
    await expect(claims).toBeVisible()
    await page.route(compareSampleURL, route => route.fulfill({ json: sameMatches }), { times: 1 })
    await clickPost(page, 'compare-sample', run, secondSampleBody)
    await expect(input).toHaveValue('')
    await expect(result).toContainText('Reported matches are identical.')
    await expectNoMatchJump(page)
    for (const side of ['current', 'previous']) {
      await expect(field(side).locator('tbody td')).toHaveText(['marker', 'r1', '[4, 8)'])
    }
    await previous.selectOption('')
    await expect(result).toHaveCount(0)
    await expect(claims).toHaveCount(0)
    await expect(input).toHaveCount(0)
    await expectPrivateSample(page)
    assert.deepEqual(requests, [comparisonURL, compareSampleURL, compareSampleURL])
  })

  await t.test('a capped side stays labelled while paging through bounded results without another POST', async t => {
    const { page, input, run, field, requests } = await sampleComparison(t, browser, code)
    const text = 'x'.repeat(10000) + 'Ω'.repeat(3192)
    const matches = Array.from({ length: 10000 }, (_, i) => ({
      rule_id: 'repeat', rule_version: 'v2', start_byte: i, end_byte: i + 1,
    }))
    await page.route(compareSampleURL, route => route.fulfill({ json: {
      current: { ...changedMatches.current, matches, at_finding_limit: true },
      previous: { ...changedMatches.previous, matches: [] },
      matches_changed: true, comparison_at_limit: true,
    } }))
    await input.fill(text)
    await clickPost(page, 'compare-sample', run, { ...comparisonBody, sample: text })
    await expect(input).toHaveValue('')
    await expect(field('limit')).toBeVisible()
    await expect(field('current').getByText('Limit reached', { exact: true })).toBeVisible()
    await expect(field('previous').getByText('Limit reached', { exact: true })).toHaveCount(0)
    const rows = field('current').locator('tbody tr')
    await expect(rows).toHaveCount(50)
    await expect(rows.last()).toContainText('[49, 50)')
    await field('current-next').click()
    await expect(rows).toHaveCount(50)
    await expect(rows.first()).toContainText('[50, 51)')
    await expect(field('limit')).toBeVisible()
    await expect(field('current').getByText('Limit reached', { exact: true })).toBeVisible()
    await expect(field('previous').getByText('Limit reached', { exact: true })).toHaveCount(0)
    await field('current-prev').click()
    await expect(rows.first()).toContainText('[0, 1)')
    const missing = await jumpToDifference(page, 'previous', 'Enter')
    await expect(missing).toContainText('No match at this position')
    await expect(field('limit')).toBeVisible()
    await expect(field('current').getByText('Limit reached', { exact: true })).toBeVisible()
    await expect(field('previous').getByText('Limit reached', { exact: true })).toHaveCount(0)
    await expectComparisonReadOnly(page)
    assert.deepEqual(requests, [compareSampleURL])
  })

  await t.test('identical capped reports show the limit without suggesting a jump', async t => {
    const { page, input, run, field, requests } = await sampleComparison(t, browser, code)
    const matches = numberedMatches(10_000)
    await page.route(compareSampleURL, route => route.fulfill({ json: {
      current: { ...changedMatches.current, matches, at_finding_limit: true },
      previous: { ...changedMatches.previous, matches, at_finding_limit: true },
      matches_changed: false, comparison_at_limit: true,
    } }))
    await input.fill(pairText)
    await clickPost(page, 'compare-sample', run, sampleBody)
    await expect(input).toHaveValue('')
    await expect(field('limit')).toBeVisible()
    await expectNoMatchJump(page)
    await expectPrivateSample(page)
    assert.deepEqual(requests, [compareSampleURL])
  })

  const { previous } = changedMatches
  const splitEmoji = { ...previous.matches[0], start_byte: 5 }
  const refusal = { error: 'server detail ' + pairText }
  const duplicate = '{"matches_changed":false,' + JSON.stringify(changedMatches).slice(1)
  for (const [name, status, body] of [
    ['denied access', 403, JSON.stringify(refusal)],
    ['stale pins', 409, JSON.stringify(refusal)],
    ['wrong signer', 200, JSON.stringify({ ...changedMatches, previous: { ...previous, key_id: 'test-2027' } })],
    ['a split emoji', 200, JSON.stringify({ ...changedMatches, previous: { ...previous, matches: [splitEmoji] } })],
    ['incorrect change flag', 200, JSON.stringify({ ...changedMatches, matches_changed: false })],
    ['duplicate JSON field', 200, duplicate],
  ] as const) {
    await t.test(`sample comparison disposes of both reviews and hides input on ${name}`, async t => {
      const { page, submit, input, run, result, requests } = await sampleComparison(t, browser, code)
      await page.route(comparisonURL, route => route.fulfill({ json: comparisonReply }))
      await clickPost(page, 'compare-coverage', submit, comparisonBody)
      await expect(page.getByTestId('guardpacks-comparison-result')).toBeVisible()
      await page.route(compareSampleURL, route => route.fulfill({ status, contentType: 'application/json', body }))
      await input.fill(pairText)
      await clickPost(page, 'compare-sample', run, sampleBody)
      await expect(page.getByTestId('guardpacks-comparison-error')).toBeVisible()
      await expect(result).toHaveCount(0)
      await expect(input).toHaveCount(0)
      await expectSignedReviewsCleared(page)
      await expectPrivateSample(page)
      assert.deepEqual(requests, [comparisonURL, compareSampleURL])
    })
  }

  await t.test('a dismissed sample request cannot replace a later result for the same pair', async t => {
    const { page, input, current, previous, submit, run, requests, result } = await sampleComparison(t, browser, code)
    await page.route(comparisonURL, route => route.fulfill({ json: comparisonReply }))
    await clickPost(page, 'compare-coverage', submit, comparisonBody)
    const claims = page.getByTestId('guardpacks-comparison-result')
    await expect(claims).toBeVisible()
    await input.fill(pairText)
    await whileComparisonPending(page, run, async () => {
      await expect(input).toHaveValue('')
      await expect(input).toBeDisabled()
      await page.getByTestId('guardpacks-comparison-dismiss').click()
      await expect(claims).toHaveCount(0)
      await expect(input).toHaveCount(0)
      await expect(current).toHaveValue('')
      await expect(previous).toHaveValue('')
      await current.selectOption('alpha/versions/2')
      await previous.selectOption('alpha/versions/1')
      await expect(input).toHaveValue('')
      await page.route(compareSampleURL, route => route.fulfill({ json: sameMatches }))
      await input.fill(secondSampleBody.sample)
      await clickPost(page, 'compare-sample', run, secondSampleBody)
      await expect(result).toContainText('Reported matches are identical.')
    }, { action: 'compare-sample', body: sampleBody, reply: changedMatches })
    await expect(result).toContainText('Reported matches are identical.')
    await expectNoMatchJump(page)
    await expect(claims).toHaveCount(0)
    await expectPrivateSample(page)
    assert.deepEqual(requests, [comparisonURL, compareSampleURL, compareSampleURL])
  })
}

async function expectActiveStatus(page: Page) {
  await expect(page.getByTestId('guardpacks-status-active')).toHaveText('beta@7')
  await expect(page.getByTestId('guardpacks-status-active-sha256')).toHaveText(activeManifest)
}

async function clickPost(page: Page, action: string, button: Locator, body: object) {
  const [request] = await Promise.all([page.waitForRequest(`${packs}/${action}`), button.click()])
  assert.equal(request.method(), 'POST')
  assert.deepEqual(request.postDataJSON(), body)
  return request
}

async function expectSampleSelection(input: Locator, start: number, end: number) {
  await expect(input).toBeFocused()
  await expect(input).toHaveJSProperty('selectionStart', start)
  await expect(input).toHaveJSProperty('selectionEnd', end)
}

async function expectNoSampleEcho(panel: Locator, canaries: string[]) {
  const echo = await panel.evaluate((panel, canaries) => {
    const containsCanary = (value: string) => canaries.some(canary => value.includes(canary))
    const elements = [panel, ...panel.querySelectorAll('*')]
    return {
      text: elements.some(element => !element.matches('textarea') && Array.from(element.childNodes)
        .some(node => node.nodeType === Node.TEXT_NODE && containsCanary(node.textContent ?? ''))),
      attributes: elements.some(element =>
        Array.from(element.attributes).some(attribute => containsCanary(attribute.value))),
    }
  }, canaries)
  assert.deepEqual(echo, { text: false, attributes: false })
}

async function expectBlockedDuringPost(
  page: Page, action: string, trigger: Locator, blocked: Locator, fixture: { body: object; reply: object },
) {
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  await page.route(`${packs}/${action}`, async route => {
    await held
    await route.fulfill({ json: fixture.reply })
  }, { times: 1 })
  await expect(blocked).toBeEnabled()
  try {
    await clickPost(page, action, trigger, fixture.body)
    await expect(blocked).toBeDisabled()
  } finally {
    release()
  }
  await expect(blocked).toBeEnabled()
}

async function reviewAlpha(page: Page, version: AlphaVersion) {
  await page.route(`${packs}/validate`, route => route.fulfill({ json: validationReply(version) }), { times: 1 })
  await clickPost(page, 'validate', page.getByTestId('guardpacks-validate-alpha'), { pack_id: 'alpha', version })
  await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveText(alphaManifests[version])
}

async function validateAlpha(page: Page, version: AlphaVersion) {
  await reviewAlpha(page, version)
  await expect(page.getByTestId('guardpacks-activate-alpha')).toBeEnabled()
}

async function retryReads(page: Page, panel: 'status' | 'packs', revision: number) {
  const retry = page.getByTestId('guardpacks-' + panel).getByRole('button', { name: 'Retry', exact: true })
  const requests: string[] = []
  const record = (request: Request) => {
    if (request.url().startsWith(packs) || request.method() !== 'GET') requests.push(request.method() + ' ' + request.url())
  }
  page.on('request', record)
  try {
    await retry.press('Enter')
    await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision ' + revision)
    await expect(retry).toHaveCount(0)
    await expect(page.getByTestId('guardpacks-rollback')).toBeEnabled()
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
    await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveCount(0)
    assert.deepEqual(requests.sort(), [`GET ${packs}`, `GET ${packs}/status`])
  } finally {
    page.off('request', record)
  }
}

test('Guard Packs desktop keeps inventory, review and activation consistent', async t => {
  const code = await pageBundle()
  const browser = await chromium.launch()
  t.after(() => browser.close())

  await t.test('durable status determines which inventory row is marked active', async t => {
    const page = await mount(t, browser, code, { listedActive: 'alpha@1' })
    await expectActiveStatus(page)
    await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision 4')
    await expect(packRow(page, 'beta').getByRole('cell', { name: 'Requested', exact: true })).toBeVisible()
    await expect(packRow(page, 'alpha').getByRole('cell', { name: '—', exact: true })).toBeVisible()
  })

  await t.test('installed revisions are reviewed and activated by exact pack identity', async t => {
    const inventory: Inventory = {
      rows: [
        { dir: 'alpha/versions/1', pack_id: 'alpha', pack_version: '1', files: 1, signature_declared: false },
        { dir: 'alpha/versions/2', pack_id: 'alpha', pack_version: '2', files: 1, signature_declared: false },
      ],
      state: { active_version: 'alpha@1', previous_version: '', active_manifest_sha256: alphaManifests['1'] },
      revision: 4,
    }
    const page = await mount(t, browser, code, inventory)
    const table = page.getByTestId('guardpacks-packs')
    const row = (version: AlphaVersion) => packRow(page, `alpha/versions/${version}`)
    const requested = (row: Locator) => row.getByRole('cell', { name: 'Requested', exact: true })
    const first = row('1')
    const second = row('2')
    const activateFirst = first.locator('[data-testid^="guardpacks-activate-"]')
    const activateSecond = second.locator('[data-testid^="guardpacks-activate-"]')

    const target = { pack_id: 'alpha', version: '2' }
    const simulation = { ...target, sample }
    const activation = { ...target, expected_manifest_sha256: alphaManifests['2'], expected_revision: 4 }
    const requests = {
      validate: { body: target, reply: validationReply('2') },
      simulate: { body: simulation, reply: { status: 'simulated', ...packProof('2'), total_findings: 0, truncated: false, findings: [] } },
      activate: { body: activation, reply: { status: 'activated', active_version: 'alpha@2', previous_version: 'alpha@1' } },
    }
    for (const [action, { body, reply }] of Object.entries(requests)) {
      await page.route(`${packs}/${action}`, route => {
        const request = route.request()
        if (request.method() !== 'POST' || !isDeepStrictEqual(request.postDataJSON(), body)) {
          return route.fulfill({ status: 400, json: { error: 'Expected the exact alpha@2 request' } })
        }
        if (action === 'activate') {
          inventory.state = { active_version: 'alpha@2', previous_version: 'alpha@1', active_manifest_sha256: alphaManifests['2'] }
          inventory.revision = 5
        }
        return route.fulfill({ json: reply })
      })
    }

    const posts: string[] = []
    page.on('request', request => { if (request.method() === 'POST') posts.push(request.url()) })
    const dryRuns = [`${packs}/validate`, `${packs}/simulate`]

    await expect(page.getByTestId('guardpacks-status-active')).toHaveText('alpha@1')
    await expect(requested(first)).toBeVisible()
    await expect(requested(table)).toHaveCount(1)
    await expect(activateFirst).toBeDisabled()
    await expect(activateSecond).toBeDisabled()

    await clickPost(page, 'validate', second.locator('[data-testid^="guardpacks-validate-"]'), target)
    await expect(table.getByText(alphaManifests['2'], { exact: true })).toBeVisible()
    await expect(activateSecond).toBeEnabled()
    await expect(activateFirst).toBeDisabled()

    await second.locator('[data-testid^="guardpacks-simulate-pick-"]').click()
    await expect(page.getByTestId('guardpacks-simulate-pack')).toHaveText('Pack under preview: alpha@2')
    await page.getByTestId('guardpacks-sample-input').fill(sample)
    await clickPost(page, 'simulate', page.getByTestId('guardpacks-simulate-run'), simulation)
    await expect(page.getByTestId('guardpacks-simulation-manifest-sha256')).toHaveText(alphaManifests['2'])
    await expect(activateSecond).toBeEnabled()
    await expect(activateFirst).toBeDisabled()

    await expect(requested(first)).toBeVisible()
    assert.deepEqual(posts, dryRuns)
    await clickPost(page, 'activate', activateSecond, activation)
    await expect(page.getByTestId('guardpacks-status-active')).toHaveText('alpha@2')
    await expect(page.getByTestId('guardpacks-status-active-sha256')).toHaveText(alphaManifests['2'])
    await expect(page.getByTestId('guardpacks-status-previous')).toHaveText('alpha@1')
    await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision 5')
    await expect(requested(second)).toBeVisible()
    await expect(requested(table)).toHaveCount(1)
    await expect(activateFirst).toBeDisabled()
    assert.deepEqual(posts, [...dryRuns, `${packs}/activate`])
  })

  await t.test('signed coverage opens by keyboard without requests and clears on a digest mismatch', async t => {
    const page = await mount(t, browser, code, { signed: true })
    const validate = page.getByTestId('guardpacks-validate-alpha')
    const activate = page.getByTestId('guardpacks-activate-alpha')
    const coverage = page.getByTestId('guardpacks-coverage-alpha')
    const summary = coverage.locator('summary')
    const url = `${packs}/validate`
    const body = { pack_id: 'alpha', version: '1' }
    const validation = signedReply()
    await expect(validate).toBeEnabled()
    await expect(coverage).toHaveCount(0)
    await expect(page.locator('body')).not.toContainText('inventory-only')
    await page.route(url, route => route.fulfill({ json: validation }), { times: 1 })
    await clickPost(page, 'validate', validate, body)
    await expect(activate).toBeEnabled()
    const manifest = page.getByTestId('guardpacks-validation-manifest-sha256-alpha')
    await expect(manifest).toHaveText(alphaManifests['1'])
    await expect(page.getByTestId('guardpacks-validation-alpha').locator('details')).toHaveCount(1)
    await expect(summary).toHaveText('Signed coverage')
    await expect(coverage).toHaveJSProperty('open', false)

    const requests: Request[] = []
    page.on('request', request => { requests.push(request) })
    await summary.press('Enter')
    await expect(coverage).toHaveJSProperty('open', true)
    await expect(coverage.getByText('test-2026')).toBeVisible()
    await expect(coverage.getByText('d'.repeat(64))).toBeVisible()
    await expect(coverage.getByRole('rowheader')).toHaveCount(8)
    const rows = coverage.locator('tr').filter({ has: page.locator('td') })
    await expect(rows).toHaveCount(8)
    assert.deepEqual(await rows.evaluateAll(elements => elements.map(row =>
      Array.from(row.querySelectorAll('th[scope="row"], td'), cell => cell.textContent?.trim()),
    )), [
      ['EV-A01', 'Unknown', ''],
      ['EV-A02', 'Covered', ''],
      ['EV-A03', 'Partially covered', '<em>Needs review</em>'],
      ['EV-A04', 'Not covered', 'Outside pack scope'],
      ['EV-A05', 'Unknown', ''],
      ['EV-A06', 'Covered', ''],
      ['EV-A07', 'Unknown', ''],
      ['EV-A08', 'Unknown', ''],
    ])
    await expect(coverage.locator('td em')).toHaveCount(0)
    assert.equal(requests.length, 0, 'opening coverage must not make any request')

    await page.route(url, route => route.fulfill({ json: {
      ...validation, signed_coverage: { ...validation.signed_coverage, digest: validation.manifest_sha256 },
    } }), { times: 1 })
    await Promise.all([page.waitForResponse(url), clickPost(page, 'validate', validate, body)])
    await expect(validate).toBeEnabled()
    await expect(coverage).toHaveCount(0)
    await expect(activate).toBeDisabled()
    assert.deepEqual(requests.filter(request => request.method() !== 'GET').map(request => request.url()), [url])
  })

  await signedComparisonTests(t, browser, code)
  await sampleComparisonTests(t, browser, code)
  await matchNavigationTests(t, browser, code)

  await t.test('changed simulation and revoked access clear signed reviews before any write', async t => {
    const page = await mount(t, browser, code, { signed: true })
    const disclosure = page.getByTestId('guardpacks-coverage-alpha')
    const activate = page.getByTestId('guardpacks-activate-alpha')
    const posts: string[] = []
    page.on('request', request => { if (request.method() === 'POST') posts.push(request.url()) })
    const approve = async () => {
      await page.route(`${packs}/validate`, route => route.fulfill({ json: signedReply() }), { times: 1 })
      await page.getByTestId('guardpacks-validate-alpha').click()
      await expect(activate).toBeEnabled()
      await expect(disclosure).toBeVisible()
    }

    await approve()
    await page.route(`${packs}/simulate`, route => route.fulfill({ json: {
      status: 'simulated', ...packProof('1'), manifest_sha256: 'e'.repeat(64), total_findings: 0, truncated: false, findings: [],
    } }))
    await page.getByTestId('guardpacks-sample-input').fill(sample)
    await page.getByTestId('guardpacks-simulate-run').click()
    await expect(disclosure).toHaveCount(0)
    await expect(activate).toBeDisabled()

    await approve()
    await page.route(`${packs}/validate`, route => route.fulfill({ status: 403, json: { error: 'access denied' } }))
    await page.getByTestId('guardpacks-validate-beta').click()
    await expect(page.getByTestId('guardpacks-validation-beta')).toContainText('access denied')
    await expect(disclosure).toHaveCount(0)
    await expect(activate).toBeDisabled()
    assert.deepEqual(posts, ['validate', 'simulate', 'validate', 'validate'].map(action => `${packs}/${action}`))
  })

  await t.test('unsigned validation does not offer signed coverage', async t => {
    const page = await mount(t, browser, code)
    await validateAlpha(page, '1')
    await expect(page.getByTestId('guardpacks-coverage-alpha')).toHaveCount(0)
  })

  await t.test('validation and simulation block one another while replies are pending', async t => {
    const page = await mount(t, browser, code)
    const simulate = page.getByTestId('guardpacks-simulate-run')
    const validate = page.getByTestId('guardpacks-validate-alpha')
    await page.getByTestId('guardpacks-sample-input').fill(sample)
    const simulation = {
      body: { pack_id: 'alpha', version: '1', sample },
      reply: {
        status: 'simulated', ...packProof('1'), total_findings: 1, truncated: false,
        findings: [{ detector: 'fixture-detector', category: 'fixture-category', start: 0, end: 12, confidence: 1 }],
        categories: ['fixture-category'],
      },
    }
    await expectBlockedDuringPost(page, 'simulate', simulate, validate, simulation)
    const simulatedHash = page.getByTestId('guardpacks-simulation-manifest-sha256')
    await expect(simulatedHash).toHaveText(alphaManifests['1'])
    await expect(page.getByTestId('guardpacks-simulation-findings')).toContainText('fixture-detector · fixture-category · [0, 12)')
    await expectBlockedDuringPost(page, 'validate', validate, simulate, {
      body: { pack_id: 'alpha', version: '1' }, reply: validationReply('1'),
    })
    await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveText(alphaManifests['1'])
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeEnabled()

    const changedHash = 'f'.repeat(64)
    await page.route(`${packs}/simulate`, route => route.fulfill({
      json: { ...simulation.reply, manifest_sha256: changedHash },
    }), { times: 1 })
    await clickPost(page, 'simulate', simulate, simulation.body)
    await expect(simulatedHash).toHaveText(changedHash)
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
    await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveCount(0)
  })

  await t.test('finding actions select exact Unicode ranges without re-sending the sample', async t => {
    const page = await mount(t, browser, code)
    const panel = page.getByTestId('guardpacks-simulate')
    const input = panel.getByTestId('guardpacks-sample-input')
    const unicodeSample = 'xЖ🚀Яz'
    const canaries = ['Ж', '🚀', 'Я']
    const findings = [
      { detector: 'letter-to-emoji', start: 1, end: 7 },
      { detector: 'emoji-to-letter', start: 3, end: 9 },
      { detector: 'split-letter', start: 2, end: 7 },
      { detector: 'split-emoji', start: 1, end: 5 },
      ...Array.from({ length: 96 }, (_, i) => ({ detector: `extra-${i}`, start: 3, end: 7 })),
    ]
    const posts: Request[] = []
    page.on('request', request => { if (request.method() === 'POST') posts.push(request) })
    await page.route(`${packs}/simulate`, route => route.fulfill({ json: {
      status: 'simulated', ...packProof('1'), total_findings: 104, truncated: true,
      findings: findings.map(finding => ({ ...finding, category: 'fixture-category', confidence: 1 })),
    } }), { times: 1 })
    await input.fill(unicodeSample)
    await panel.getByTestId('guardpacks-simulate-run').click()
    await expect(panel.getByTestId('guardpacks-simulation-total')).toHaveText('104 finding(s) — showing the first 100.')

    const list = panel.getByTestId('guardpacks-simulation-findings')
    const rows = list.locator('li')
    const actions = list.getByRole('button', { name: /Select in sample/ }).and(list.locator('button:enabled'))
    await expect(rows).toHaveCount(100)
    await expect(actions).toHaveCount(98)
    await expectNoSampleEcho(panel, canaries)

    const letters = rows.filter({ hasText: 'letter-to-emoji' })
    await expect(letters).toContainText('letter-to-emoji · fixture-category · [1, 7)')
    const mouseAction = actions.and(letters.locator('button'))
    await expect(mouseAction).toHaveAccessibleName(/letter-to-emoji/)
    await mouseAction.click()
    await expectSampleSelection(input, 1, 4)

    const emoji = rows.filter({ hasText: 'emoji-to-letter' })
    await expect(emoji).toContainText('emoji-to-letter · fixture-category · [3, 9)')
    const keyboardAction = actions.and(emoji.locator('button'))
    await expect(keyboardAction).toHaveAccessibleName(/emoji-to-letter/)
    await keyboardAction.press('Enter')
    await expectSampleSelection(input, 2, 5)

    for (const [detector, range] of [['split-letter', '[2, 7)'], ['split-emoji', '[1, 5)']]) {
      const row = rows.filter({ hasText: detector })
      await expect(row).toContainText(`${detector} · fixture-category · ${range}`)
      await expect(row.locator('button:enabled')).toHaveCount(0)
    }
    await expectNoSampleEcho(panel, canaries)
    assert.equal(posts.length, 1, 'only the explicit simulation may send a POST')
    assert.equal(posts[0].url(), `${packs}/simulate`)
    assert.ok(posts[0].postDataJSON().sample === unicodeSample, 'the simulation submits the original sample')
    await page.getByTestId('guardpacks-simulate-pick-beta').click()
    await expect(list).toHaveCount(0)
    await expect.poll(() => input.evaluate((el: HTMLTextAreaElement) => el.selectionStart === el.selectionEnd)).toBe(true)
  })

  await t.test('finding actions reveal offscreen matches in the existing textarea', async t => {
    const page = await mount(t, browser, code)
    const input = page.getByTestId('guardpacks-sample-input')
    const list = page.getByTestId('guardpacks-simulation-findings')
    await page.route(`${packs}/simulate`, route => route.fulfill({ json: {
      status: 'simulated', ...packProof('1'), total_findings: 2, truncated: false,
      findings: [
        { detector: 'last-line', category: 'fixture', confidence: 1, start: 320, end: 323 },
        { detector: 'first-line', category: 'fixture', confidence: 1, start: 0, end: 1 },
      ],
    } }))
    await input.fill('a\n'.repeat(160) + 'end')
    await page.getByTestId('guardpacks-simulate-run').click()
    await expect(list).toBeVisible()
    await input.evaluate(el => { el.scrollTop = 0 })
    const below = () => input.evaluate(el => el.scrollHeight - el.scrollTop - el.clientHeight)
    assert.ok(await below() > 100)
    await list.getByRole('button', { name: /last-line/ }).click()
    await expectSampleSelection(input, 320, 323)
    await expect.poll(below).toBeLessThan(8)
    await list.getByRole('button', { name: /first-line/ }).press('Space')
    await expectSampleSelection(input, 0, 1)
    await expect.poll(() => input.evaluate(el => el.scrollTop)).toBeLessThan(8)
  })

  await t.test('edited samples and old replies cannot restore finding actions', async t => {
    const page = await mount(t, browser, code)
    const url = `${packs}/simulate`
    const input = page.getByTestId('guardpacks-sample-input')
    const run = page.getByTestId('guardpacks-simulate-run')
    const verdict = page.getByTestId('guardpacks-simulation')
    const reply = {
      status: 'simulated', ...packProof('1'), total_findings: 1, truncated: false,
      findings: [{ detector: 'draft-detector', category: 'fixture-category', start: 0, end: 1, confidence: 1 }],
    }
    await page.route(url, route => route.fulfill({ json: reply }), { times: 1 })
    await input.fill('first draft')
    await run.click()
    await expect(verdict.getByRole('button', { name: /Select in sample/ })).toBeEnabled()
    await expect(verdict.getByTestId('guardpacks-simulation-total')).toHaveText('1 finding(s) (detector-level, all confidence tiers).')
    await input.fill('other draft')
    await expect(verdict).toHaveCount(0)

    for (const invalidate of [
      () => input.fill('third draft'),
      () => page.getByTestId('guardpacks-simulate-pick-beta').click(),
    ]) {
      let release!: () => void
      const held = new Promise<void>(resolve => { release = resolve })
      await page.route(url, async route => {
        await held
        await route.fulfill({ json: reply })
      }, { times: 1 })
      let pending: Request
      try {
        [pending] = await Promise.all([page.waitForRequest(url), run.click()])
        await expect(run).toBeDisabled()
        await invalidate()
      } finally {
        release()
      }
      const response = await pending.response()
      assert.ok(response)
      assert.equal(response.status(), 200)
      await response.finished()
      await expect(run).toBeEnabled()
      await expect(verdict).toHaveCount(0)
      await expect(page.getByTestId('guardpacks-simulate-error')).toHaveCount(0)
    }
    await expect(page.getByTestId('guardpacks-simulate-pack')).toHaveText('Pack under preview: beta@7')
  })

  await t.test('proportional wrapped findings remain visible with and without range geometry', async t => {
    const page = await mount(t, browser, code)
    const input = page.getByTestId('guardpacks-sample-input')
    const run = page.getByTestId('guardpacks-simulate-run')
    const select = page.getByTestId('guardpacks-simulation-findings').getByRole('button')
    await page.route(`${packs}/simulate`, route => route.fulfill({ json: {
      status: 'simulated', ...packProof('1'), total_findings: 1, truncated: false,
      findings: [{ detector: 'middle', category: 'fixture', confidence: 1, start: 3000, end: 3006 }],
    } }))
    await input.evaluate(el => {
      el.style.font = '14px/20px sans-serif'
      el.style.width = '750px'
    })
    for (const fallback of [false, true]) {
      if (fallback) await input.evaluate(el => { Object.defineProperty(el, 'createValueRange', { value: undefined }) })
      for (const [first, last] of [['W', 'i'], ['i', 'W']]) {
        await input.fill(first.repeat(3000) + '🚀Я' + last.repeat(3000))
        await run.click()
        await expect(select).toBeEnabled()
        await input.evaluate(el => { el.scrollTop = 0 })
        await select.click()
        await expectSampleSelection(input, 3000, 3003)
        const visible = await input.evaluate((el: HTMLTextAreaElement) => {
          // The prototype remains available to the test when the field hides its method.
          const prototype = HTMLTextAreaElement.prototype as HTMLTextAreaElement & {
            createValueRange(start: number, end: number): { getBoundingClientRect(): DOMRect; disconnect(): void }
          }
          const range = prototype.createValueRange.call(el, el.selectionStart, el.selectionEnd)
          const rect = range.getBoundingClientRect()
          range.disconnect()
          const field = el.getBoundingClientRect()
          return rect.height > 0 && rect.top >= field.top && rect.bottom <= field.bottom
        })
        assert.ok(visible, `middle of ${first}-first sample, fallback=${fallback}`)
      }
    }
  })

  await t.test('uneven wrapped lines still reveal findings without native range geometry', async t => {
    const page = await mount(t, browser, code)
    const input = page.getByTestId('guardpacks-sample-input')
    const list = page.getByTestId('guardpacks-simulation-findings')
    await page.route(`${packs}/simulate`, route => route.fulfill({ json: {
      status: 'simulated', ...packProof('1'), total_findings: 2, truncated: false,
      findings: [
        { detector: 'before-wrap', category: 'fixture', confidence: 1, start: 240, end: 241 },
        { detector: 'after-wrap', category: 'fixture', confidence: 1, start: 2641, end: 2642 },
      ],
    } }))
    await input.fill('a\n'.repeat(120) + 'z'.repeat(2400) + '\n' + 'b\n'.repeat(80) + 'end')
    await input.evaluate(el => {
      Object.defineProperty(el, 'createValueRange', { value: undefined })
      Object.defineProperty(document, 'caretPositionFromPoint', { value: undefined })
      el.style.lineHeight = '20px'
      el.style.padding = '0'
    })
    await page.getByTestId('guardpacks-simulate-run').click()
    await expect(list).toBeVisible()
    const height = await input.evaluate(el => el.scrollHeight)
    assert.ok(height > 202 * 20, 'the long line must wrap')
    for (const [name, start, top] of [['before-wrap', 240, 120 * 20], ['after-wrap', 2641, height - 81 * 20]] as const) {
      await list.getByRole('button', { name: new RegExp(name) }).click()
      await expectSampleSelection(input, start, start + 1)
      assert.ok(await input.evaluate((el, y) => el.scrollTop <= y && el.scrollTop + el.clientHeight >= y + 20, top), name)
    }
  })

  await t.test('malformed simulation replies fail closed and permit a fresh simulation', async t => {
    const page = await mount(t, browser, code)
    const url = `${packs}/simulate`
    const panel = page.getByTestId('guardpacks-simulate')
    const run = panel.getByTestId('guardpacks-simulate-run')
    const error = panel.getByTestId('guardpacks-simulate-error')
    const verdict = panel.getByTestId('guardpacks-simulation')
    const select = panel.getByRole('button', { name: /Select in sample/ })
    const activate = page.getByTestId('guardpacks-activate-alpha')
    const envelope = { status: 'simulated', ...packProof('1'), total_findings: 1, truncated: false }
    const finding = { detector: 'fixture-detector', category: 'fixture-category', start: 0, end: 1, confidence: 1 }
    const valid = { ...envelope, findings: [finding], categories: ['fixture-category'] }
    const malformed = {
      'missing findings': envelope,
      'null finding': { ...valid, findings: [null] },
      'object categories': { ...valid, categories: { length: 1 } },
      'object finding category': { ...valid, findings: [{ ...finding, category: {} }] },
      'string count': { ...valid, total_findings: '1' },
      'null envelope': null,
    }
    const empty = { ...envelope, total_findings: 0, findings: [], categories: null }
    let attempts = 0
    page.on('request', request => { if (request.url() === url) attempts++ })
    async function simulate(json: unknown) {
      await page.route(url, route => route.fulfill({ json }), { times: 1 })
      await run.click()
    }

    await panel.getByTestId('guardpacks-sample-input').fill(sample)
    for (const [name, reply] of Object.entries(malformed)) {
      await validateAlpha(page, '1')
      await simulate(valid)
      await expect(select).toBeEnabled()
      await expect(activate).toBeEnabled()

      await simulate(reply)
      await expect(error, name).toHaveText(/\S/)
      await expect(error).toBeVisible()
      await expectActiveStatus(page)
      await expect(run).toBeEnabled()
      await expect(verdict).toHaveCount(0)
      await expect(select).toHaveCount(0)
      await expect(activate).toBeDisabled()
      await expect(page.getByTestId('guardpacks-validation-alpha')).toHaveCount(0)

      await simulate(empty)
      await expect(verdict.getByTestId('guardpacks-simulation-total')).toHaveText('0 finding(s) (detector-level, all confidence tiers).')
      await expect(error).toHaveCount(0)
      await expect(activate).toBeDisabled()
    }
    assert.equal(attempts, 3 * Object.keys(malformed).length, 'only explicit runs may submit a simulation')
  })

  await t.test('simulation errors never show the submitted sample', async t => {
    const page = await mount(t, browser, code)
    const url = `${packs}/simulate`
    const panel = page.getByTestId('guardpacks-simulate')
    const input = panel.getByTestId('guardpacks-sample-input')
    const run = panel.getByTestId('guardpacks-simulate-run')
    const canaries = ['GPQ7Z', 'MRX83']
    const submitted = canaries.join(' ')
    const failures = [
      [{ status: 409, json: { error: submitted } }, 'HTTP 409 · Preview unavailable. Try again.'],
      [{ status: 404, json: { error: submitted } }, 'Not found'],
      [{ status: 503, json: { error: submitted } }, 'Guard pack surface not configured'],
      [{ contentType: 'application/json', body: `{"error":${submitted}}` }, 'Preview unavailable. Try again.'],
    ] as const
    const attempts: Request[] = []
    page.on('request', request => { if (request.url() === url) attempts.push(request) })
    await input.fill(submitted)
    for (const [failure, label] of failures) {
      await page.route(url, route => route.fulfill(failure), { times: 1 })
      await run.click()
      await expect(run).toBeEnabled()
      await expect(panel.getByTestId('guardpacks-simulate-error')).toHaveText(label)
      await expect(panel.getByTestId('guardpacks-simulation')).toHaveCount(0)
      assert.ok(await input.evaluate((field, value) => field instanceof HTMLTextAreaElement && field.value === value, submitted),
        'the original input retains the sample')
      await expectNoSampleEcho(page.locator('body'), canaries)
    }
    assert.equal(attempts.length, failures.length, 'only explicit runs may submit a simulation')
    for (const request of attempts) {
      assert.equal(request.method(), 'POST')
      assert.ok(request.postDataJSON()?.sample === submitted, 'the simulation submits the original sample')
    }
  })

  await t.test('activation pins the reviewed hash alongside a real zero revision', async t => {
    const inventory = { revision: 0 }
    const page = await mount(t, browser, code, inventory)
    await validateAlpha(page, '1')
    await page.route(`${packs}/activate`, route => {
      inventory.revision = 8
      return route.fulfill({ status: 409, json: {
        error: 'conflict', current: { revision: 7, active_version: 'earlier@3', previous_version: 'earlier@2' },
      } })
    })
    await clickPost(page, 'activate', page.getByTestId('guardpacks-activate-alpha'), {
      pack_id: 'alpha', version: '1', expected_manifest_sha256: alphaManifests['1'], expected_revision: 0,
    })
    await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision 8')
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
    await expectActiveStatus(page)
    await expect(page.getByTestId('guardpacks-status-previous')).toHaveText('core')
    await expect(page.getByTestId('guardpacks-outcome-error')).toContainText('Saved versions at the time of the conflict')
    await expect(page.getByTestId('guardpacks-outcome-conflict-state')).toHaveText(
      'When the conflict occurred, the server listed earlier@3 as active and earlier@2 as the previous version.',
    )
  })

  await t.test('a rollback conflict refreshes the status and requires a second deliberate click', async t => {
    const inventory: Inventory = { revision: 0 }
    const page = await mount(t, browser, code, inventory)
    await validateAlpha(page, '1')
    const rollback = page.getByTestId('guardpacks-rollback')
    const attempts: unknown[] = []
    await page.route(`${packs}/rollback`, route => {
      attempts.push(route.request().postDataJSON())
      inventory.revision = 13
      inventory.version = '2'
      return route.fulfill({ status: 409, json: { error: 'conflict', current: { active_version: 'beta@7' } } })
    })
    await clickPost(page, 'rollback', rollback, { expected_revision: 0 })
    await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision 13')
    await expect(packRow(page, 'alpha').getByRole('cell', { name: '2', exact: true })).toBeVisible()
    await expect(page.getByTestId('guardpacks-outcome-conflict-state')).toContainText('beta@7')
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
    await expect(rollback).toBeEnabled()
    assert.deepEqual(attempts, [{ expected_revision: 0 }])
    await clickPost(page, 'rollback', rollback, { expected_revision: 13 })
    await expect(rollback).toBeEnabled()
    assert.deepEqual(attempts, [{ expected_revision: 0 }, { expected_revision: 13 }])
  })

  for (const revision of [undefined, null, -1, '0', 1.5, Number.MAX_SAFE_INTEGER + 1]) {
    await t.test(`untrusted revision ${JSON.stringify(revision)} permits review only`, async t => {
      const page = await mount(t, browser, code, { revision })
      await reviewAlpha(page, '1')
      await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
      await expect(page.getByTestId('guardpacks-rollback')).toBeDisabled()
      await expect(page.getByTestId('guardpacks-status')).toContainText('Revision unavailable')
      await expect(page.getByTestId('guardpacks-status-revision')).toHaveCount(0)
    })
  }

  await t.test('a failed status read keeps inventory and dry runs available but prevents both writes', async t => {
    const inventory = { unavailable: true, revision: 6 }
    const page = await mount(t, browser, code, inventory)
    await expect(page.getByTestId('guardpacks-status')).toContainText('status unavailable')
    await expect(page.getByTestId('guardpacks-rollback')).toBeDisabled()
    await reviewAlpha(page, '1')
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
    await expect(packRow(page, 'beta').getByRole('cell', { name: 'Requested', exact: true })).toHaveCount(0)
    await page.route(`${packs}/simulate`, route => route.fulfill({ json: {
      status: 'simulated', ...packProof('1'), total_findings: 0, truncated: false, findings: [],
    } }))
    await page.getByTestId('guardpacks-sample-input').fill(sample)
    await clickPost(page, 'simulate', page.getByTestId('guardpacks-simulate-run'), {
      pack_id: 'alpha', version: '1', sample,
    })
    await expect(page.getByTestId('guardpacks-simulation-manifest-sha256')).toHaveText(alphaManifests['1'])
    await expect(page.getByTestId('guardpacks-activate-alpha')).toBeDisabled()
    await expect(page.getByTestId('guardpacks-rollback')).toBeDisabled()

    inventory.unavailable = false
    await retryReads(page, 'status', 6)
    await expect(page.getByTestId('guardpacks-simulation')).toHaveCount(0)
    await expect(page.getByTestId('guardpacks-sample-input')).toHaveValue(sample)
    await validateAlpha(page, '1')
  })

  await t.test('failed inventory can be retried in place with a fresh revision', async t => {
    const inventory: Inventory = { listUnavailable: true, revision: 4 }
    const page = await mount(t, browser, code, inventory)
    await expect(page.getByTestId('guardpacks-status-revision')).toHaveText('Revision 4')
    await expect(page.getByTestId('guardpacks-packs')).toContainText('inventory unavailable')
    await expect(page.getByTestId('guardpacks-validate-alpha')).toHaveCount(0)
    inventory.listUnavailable = false
    inventory.revision = 5
    await retryReads(page, 'packs', 5)
    await validateAlpha(page, '1')
  })

  await t.test('retry replaces a missing revision with an observed zero', async t => {
    const inventory: Inventory = { revision: undefined }
    const page = await mount(t, browser, code, inventory)
    await expect(page.getByTestId('guardpacks-rollback')).toBeDisabled()
    await reviewAlpha(page, '1')
    inventory.revision = 0
    await retryReads(page, 'status', 0)
    await validateAlpha(page, '1')
  })

  for (const action of ['validate', 'simulate']) {
    await t.test(`retry supersedes an unfinished ${action} request`, async t => {
      const inventory = { unavailable: true, revision: 6, signed: action === 'validate' }
      const page = await mount(t, browser, code, inventory)
      const url = `${packs}/${action}`
      const oldHash = 'e'.repeat(64)
      const stale = action === 'validate' ? { ...signedReply(), manifest_sha256: oldHash } : {
        status: 'simulated', ...packProof('1'), manifest_sha256: oldHash, total_findings: 0, truncated: false, findings: [],
      }
      let release!: () => void
      const held = new Promise<void>(resolve => { release = resolve })
      await page.route(url, async route => {
        await held
        await route.fulfill({ json: stale })
      }, { times: 1 })
      const trigger = page.getByTestId(action === 'validate' ? 'guardpacks-validate-alpha' : 'guardpacks-simulate-run')
      await page.getByTestId('guardpacks-sample-input').fill(sample)
      const [pending] = await Promise.all([page.waitForRequest(url), trigger.click()])
      try {
        inventory.unavailable = false
        inventory.signed = false
        await retryReads(page, 'status', 6)
        await validateAlpha(page, '1')
      } finally {
        release()
      }
      const response = await pending.response()
      if (response) await response.finished()
      await expect(page.getByTestId('guardpacks-coverage-alpha')).toHaveCount(0)
      await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveText(alphaManifests['1'])
      await expect(page.getByTestId('guardpacks-activate-alpha')).toBeEnabled()
      await expect(page.getByTestId('guardpacks-simulation')).toHaveCount(0)
      await expect(page.getByTestId('guardpacks-simulate-error')).toHaveCount(0)
    })
  }

  await t.test('retry after a rejected write keeps the refusal without presenting outdated live state', async t => {
    const inventory: Inventory = { revision: 4 }
    const page = await mount(t, browser, code, inventory)
    await validateAlpha(page, '1')
    await page.route(`${packs}/activate`, route => {
      inventory.unavailable = true
      return route.fulfill({ status: 409, json: { error: 'conflict', current: { active_version: 'earlier@3', revision: 5 } } })
    })
    await clickPost(page, 'activate', page.getByTestId('guardpacks-activate-alpha'), {
      pack_id: 'alpha', version: '1', expected_manifest_sha256: alphaManifests['1'], expected_revision: 4,
    })
    await expect(page.getByTestId('guardpacks-status')).toContainText('status unavailable')
    await expect(page.getByTestId('guardpacks-outcome-conflict-state')).toContainText('earlier@3')
    inventory.unavailable = false
    inventory.revision = 6
    await retryReads(page, 'status', 6)
    await expectActiveStatus(page)
    await expect(page.getByTestId('guardpacks-outcome-error')).toContainText('API error 409: conflict')
    await expect(page.getByTestId('guardpacks-outcome-conflict-state')).toHaveCount(0)
  })

  const refusals = [
    { status: 404, json: { error: 'guard pack version not found: alpha@1' } },
    { status: 409, json: { error: 'guard pack changed since validation; validate again' } },
    { status: 409, json: { error: 'conflict', current: { active_version: 'beta@7', previous_version: '' } } },
  ]
  for (const refusal of refusals) {
    await t.test(`activation refusal refreshes inventory and preserves the error for ${refusal.json.error}`, async t => {
      const inventory: { version: AlphaVersion } = { version: '1' }
      const page = await mount(t, browser, code, inventory)
      const alpha = packRow(page, 'alpha')
      const activate = page.getByTestId('guardpacks-activate-alpha')
      await expect(alpha.getByRole('cell', { name: '1', exact: true })).toBeVisible()
      await expect(activate).toBeDisabled()
      await validateAlpha(page, '1')
      const requests: string[] = []
      page.on('request', request => {
        if (request.url().startsWith(packs)) requests.push(request.method() + ' ' + request.url())
      })
      await page.route(`${packs}/activate`, route => {
        inventory.version = '2'
        return route.fulfill(refusal)
      })
      await clickPost(page, 'activate', activate, {
        pack_id: 'alpha', version: '1', expected_manifest_sha256: alphaManifests['1'], expected_revision: 4,
      })
      await expect(alpha.getByRole('cell', { name: '2', exact: true })).toBeVisible()
      await expectActiveStatus(page)
      assert.deepEqual(requests.sort(), [`GET ${packs}`, `GET ${packs}/status`, `POST ${packs}/activate`])
      const error = page.getByTestId('guardpacks-outcome-error')
      await expect(error).toBeVisible()
      await expect(error).toContainText(`API error ${refusal.status}: ${refusal.json.error}`)
      await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveCount(0)
      await expect(activate).toBeDisabled()
      await validateAlpha(page, '2')
      await expect(error).toHaveCount(0)
    })
  }
})
