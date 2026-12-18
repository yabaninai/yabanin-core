import assert from 'node:assert/strict'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, expect, type Browser, type Locator, type Page, type Request } from '@playwright/test'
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

type Inventory = { version?: AlphaVersion; listedActive?: string; revision?: unknown; unavailable?: boolean; listUnavailable?: boolean }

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
      active_version: inventory.listedActive ?? 'beta@7',
      previous_version: '',
      packs: [
        { dir: 'alpha', pack_id: 'alpha', pack_version: inventory.version ?? '1', files: 1, signature_declared: false },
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
      const inventory = { unavailable: true, revision: 6 }
      const page = await mount(t, browser, code, inventory)
      const url = `${packs}/${action}`
      const oldHash = 'e'.repeat(64)
      const stale = action === 'validate' ? { ...validationReply('1'), manifest_sha256: oldHash } : {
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
        await retryReads(page, 'status', 6)
        await validateAlpha(page, '1')
      } finally {
        release()
      }
      const response = await pending.response()
      if (response) await response.finished()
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
