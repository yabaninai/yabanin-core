import assert from 'node:assert/strict'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, expect, type Page } from '@playwright/test'
import { build } from 'esbuild'

async function mount(page: Page) {
  const bundle = await build({
    stdin: {
      resolveDir: fileURLToPath(new URL('.', import.meta.url)),
      loader: 'tsx',
      contents: `
        import { createRoot } from 'react-dom/client'
        import '../../i18n/index'
        import { AliasesTab } from './AliasesTab'
        const root = createRoot(document.querySelector('main'))
        root.render(<AliasesTab knownModels={new Map([['route-b', true]])} />)
      `,
    },
    bundle: true, write: false, jsx: 'automatic',
  })
  await page.route('http://dashboard.test/', route => route.fulfill({ contentType: 'text/html', body: '<main></main>' }))
  await page.goto('http://dashboard.test/')
  await page.addScriptTag({ content: bundle.outputFiles[0].text })
}

async function settle(page: Page) {
  await page.evaluate(() => new Promise<void>(resolve => {
    requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(resolve, 0)))
  }))
}

test('Aliases reads once on mount, retry, create and removal, not on idle renders', async t => {
  const browser = await chromium.launch()
  t.after(() => browser.close())
  const page = await browser.newPage()
  page.setDefaultTimeout(5000)
  const pair = { alias: 'fast', target_model: 'route-b' }
  const calls: string[] = []
  let available = false
  let created = false
  await page.route('**/auth/csrf', route => route.fulfill({ json: { csrf_token: 'fixture' } }))
  await page.route('**/api/model-aliases**', route => {
    const request = route.request()
    const method = request.method()
    calls.push(method)
    if (method === 'POST') {
      assert.deepEqual(request.postDataJSON(), pair)
      created = true
      return route.fulfill({ status: 201, json: pair })
    }
    if (method === 'DELETE') {
      assert.equal(new URL(request.url()).pathname, '/api/model-aliases/fast')
      created = false
      return route.fulfill({ status: 204 })
    }
    if (!available) return route.fulfill({ status: 503, json: { error: 'aliases unavailable' } })
    return route.fulfill({ json: created ? [pair] : [] })
  })
  await mount(page)
  await expect.poll(() => calls.length).toBeGreaterThan(0)
  await settle(page)
  assert.equal(calls.length, 1, 'a failed read must wait for Retry')
  await expect(page.getByText(/aliases unavailable/)).toBeVisible()
  available = true
  await page.getByRole('button', { name: 'Retry' }).click()
  const empty = page.getByText(/No aliases yet/)
  await expect(empty).toBeVisible()
  await settle(page)
  assert.deepEqual(calls, ['GET', 'GET'])

  await page.getByRole('button', { name: 'Add alias' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Alias', { exact: true }).fill(pair.alias)
  await dialog.getByLabel('Target model').fill(pair.target_model)
  await dialog.getByRole('button', { name: 'Add alias' }).click()
  const row = page.getByRole('row').filter({ hasText: pair.alias })
  await expect(row).toContainText(pair.target_model)
  await settle(page)
  assert.deepEqual(calls, ['GET', 'GET', 'POST', 'GET'])

  await row.getByRole('button', { name: 'Actions' }).click()
  await row.getByRole('menuitem', { name: 'Remove' }).click()
  await dialog.locator('#action-dialog-name').fill(pair.alias)
  await dialog.getByRole('button', { name: 'Remove' }).click()
  await expect(empty).toBeVisible()
  await settle(page)
  assert.deepEqual(calls, ['GET', 'GET', 'POST', 'GET', 'DELETE', 'GET'])
})
