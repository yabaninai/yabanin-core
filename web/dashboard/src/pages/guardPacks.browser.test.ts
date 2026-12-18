import assert from 'node:assert/strict'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, expect, type Browser, type Locator, type Page } from '@playwright/test'
import { build } from 'vite'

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

async function mount(t: TestContext, browser: Browser, code: string, inventory: { version?: AlphaVersion; listedActive?: string } = {}) {
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1360, height: 900 }, serviceWorkers: 'block' })
  t.after(() => page.close())
  page.setDefaultTimeout(5000)
  await page.route('**/*', route => route.abort())
  await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: '<main id="root"></main>' }))
  await page.route(`${origin}/auth/csrf`, route => route.fulfill({ json: { csrf_token: 'fixture' } }))
  await page.route(url => url.origin === origin && url.pathname === '/api/audit-logs', route => route.fulfill({ json: { audit_logs: [] } }))
  await page.route(packs, route => route.fulfill({ json: {
    active_version: inventory.listedActive ?? 'beta@7',
    previous_version: '',
    packs: [
      { dir: 'alpha', pack_id: 'alpha', pack_version: inventory.version ?? '1', files: 1, signature_declared: false },
      { dir: 'beta', pack_id: 'beta', pack_version: '7', files: 1, signature_declared: false },
    ],
  } }))
  await page.route(`${packs}/status`, route => route.fulfill({ json: {
    active_version: 'beta@7', previous_version: '', staged_version: '', revision: 4,
    active_manifest_sha256: activeManifest,
    runtime: { active_pack_loadable: true, check: 'Fixture manifest loaded' },
  } }))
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

async function expectActiveStatus(page: Page) {
  await expect(page.getByTestId('guardpacks-status-active')).toHaveText('beta@7')
  await expect(page.getByTestId('guardpacks-status-active-sha256')).toHaveText(activeManifest)
}

async function clickPost(page: Page, action: string, button: Locator, body: object) {
  const [request] = await Promise.all([page.waitForRequest(`${packs}/${action}`), button.click()])
  assert.equal(request.method(), 'POST')
  assert.deepEqual(request.postDataJSON(), body)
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

async function validateAlpha(page: Page, version: AlphaVersion) {
  await page.route(`${packs}/validate`, route => route.fulfill({ json: validationReply(version) }), { times: 1 })
  await clickPost(page, 'validate', page.getByTestId('guardpacks-validate-alpha'), { pack_id: 'alpha', version })
  await expect(page.getByTestId('guardpacks-validation-manifest-sha256-alpha')).toHaveText(alphaManifests[version])
  await expect(page.getByTestId('guardpacks-activate-alpha')).toBeEnabled()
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
        pack_id: 'alpha', version: '1', expected_manifest_sha256: alphaManifests['1'],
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
