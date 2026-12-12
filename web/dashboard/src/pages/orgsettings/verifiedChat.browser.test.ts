import assert from 'node:assert/strict'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, expect, type Page } from '@playwright/test'
import { build } from 'vite'

async function mount(page: Page) {
  const entry = fileURLToPath(new URL('./providerAccess.harness.tsx', import.meta.url))
  const source = `
    import { createRoot } from 'react-dom/client'
    import { ProviderKeysSection } from './ProviderAccess'
    import '../../i18n/index'
    const root = createRoot(document.getElementById('root'))
    function render() { root.render(<ProviderKeysSection org={location.hash.slice(1)} />) }
    addEventListener('hashchange', render)
    render()
  `
  const result = await build({
    root: fileURLToPath(new URL('../../../', import.meta.url)),
    configFile: false, logLevel: 'error',
    plugins: [{
      name: 'provider-access-test',
      resolveId: id => id === entry ? entry : undefined,
      load: id => id === entry ? source : undefined,
    }],
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false, emptyOutDir: false, copyPublicDir: false,
      lib: { entry, formats: ['iife'], name: 'ProviderTest' },
    },
  })
  const outputs = Array.isArray(result) ? result : 'output' in result ? [result] : []
  const chunk = outputs.flatMap(out => out.output).find(file => file.type === 'chunk' && file.isEntry)
  assert.ok(chunk?.type === 'chunk')
  await page.route('http://dashboard.test/', route => route.fulfill({ contentType: 'text/html', body: '<main id="root"></main>' }))
  await page.goto('http://dashboard.test/#alpha')
  await page.addScriptTag({ content: chunk.code })
}

async function accept(page: Page, name: string) {
  const dialog = page.getByRole('dialog')
  await dialog.locator('#action-dialog-name').fill(name)
  await dialog.getByRole('button').last().click()
  await expect(dialog).toHaveCount(0)
}

test('verified chat clears credentials, binds revisions and drops a pending confirmation on org change', async t => {
  const browser = await chromium.launch()
  t.after(() => browser.close())
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1360, height: 900 } })
  page.setDefaultTimeout(5000)
  const writes: string[] = []
  let replaced = false
  const model = 'glm-5.4'
  const secret = 'browser-fixture'
  await page.route('**/auth/csrf', route => route.fulfill({ json: { csrf_token: 'fixture' } }))
  await page.route('**/api/**', async route => {
    const req = route.request()
    const path = new URL(req.url()).pathname
    if (!path.includes('/verified-chat-models')) {
      return route.fulfill({ json: path === '/api/models' ? { data: [], pagination: { total_pages: 1 } } : [] })
    }
    if (req.method() === 'GET') {
      const active = writes.length === 1 && path.includes('/alpha/')
      const row = { model_name: model, provider: 'zai-coding', upstream_url: 'https://example.test', enabled: true, key_version: 1, chat_verified_at: '2026-01-01T00:00:00Z' }
      if (replaced) Object.assign(row, { provider: 'openai', upstream_url: 'https://other.test', key_version: 2 })
      return route.fulfill({ json: { available: true, data: active ? [row] : [] } })
    }
    writes.push(req.method() + ' ' + req.url())
    if (req.method() === 'POST') {
      assert.deepEqual(req.postDataJSON(), { model_name: model, upstream_url: 'https://example.test', provider: 'zai-coding', upstream_api_key: secret, revision: 0 })
    }
    return route.fulfill({ json: { enabled: req.method() === 'POST' } })
  })
  await mount(page)
  const panel = page.locator('section[aria-labelledby="verified-chat-title"]')
  const password = panel.locator('input[type=password]')
  await panel.getByLabel('Model', { exact: true }).fill(model)
  await panel.locator('input[type=url]').fill('https://example.test')
  await password.fill(secret)
  await panel.locator('button[type=submit]').click()
  await expect(page.getByRole('dialog')).toContainText('alpha')
  await page.evaluate(() => { location.hash = 'beta' })
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(password).toHaveValue('')
  assert.deepEqual(writes, [])
  const switched = page.waitForResponse('**/api/orgs/alpha/verified-chat-models')
  await page.evaluate(() => { location.hash = 'alpha' })
  await switched
  await panel.getByLabel('Model', { exact: true }).fill(model)
  await panel.locator('input[type=url]').fill('https://example.test')
  await password.fill(secret)
  await panel.locator('button[type=submit]').click()
  await accept(page, model)
  await expect(panel.getByRole('button', { name: 'Disable', exact: true })).toBeVisible()
  await expect(password).toHaveValue('')
  assert.ok(!(await page.content()).includes(secret))
  await panel.locator('input[type=url]').fill('https://draft.test')
  await password.fill('unsubmitted-draft-key')
  replaced = true
  await panel.getByRole('button', { name: 'Load', exact: true }).click()
  await expect(panel.locator('li')).toContainText('https://other.test')
  await expect(password).toHaveValue('')
  await expect(panel.locator('select')).toHaveValue('openai')
  await expect(panel.locator('input[type=url]')).toHaveValue('https://other.test')
  await panel.getByRole('button', { name: 'Disable', exact: true }).click()
  await accept(page, model)
  await expect(panel.getByRole('button', { name: 'Disable', exact: true })).toHaveCount(0)
  assert.deepEqual(writes, [
    'POST http://dashboard.test/api/orgs/alpha/verified-chat-models',
    'DELETE http://dashboard.test/api/orgs/alpha/verified-chat-models/glm-5.4?revision=2',
  ])
})
