import assert from 'node:assert/strict'
import { createRequire } from 'node:module'
import { join } from 'node:path'
import type { Browser, Page, Route } from '../../web/dashboard/node_modules/@playwright/test'

const conflict = 'This item changed since it was loaded (409 conflict)'
const disable = { enabled: false, expected_enabled: true }
const enable = { enabled: true, expected_enabled: false }
const button = (page: Page, name: string) => page.getByRole('button', { name, exact: true })

function fixture() {
  const state = { enabled: true, failList: false, root: true, reads: [] as string[], writes: [] as unknown[] }
  async function route(request: Route) {
    const { pathname, searchParams } = new URL(request.request().url())
    if (pathname === '/') return request.fulfill({ contentType: 'text/html', body: '<div id="root"></div>' })
    if (pathname === '/api/me') return request.fulfill({ json: { is_root: state.root } })
    if (pathname === '/auth/csrf') return request.fulfill({ json: { csrf_token: 'test' } })
    if (pathname === '/api/rules') {
      const org = searchParams.get('org_id')!
      state.reads.push(org)
      if (state.failList) return request.fulfill({ status: 503, json: { error: 'unavailable' } })
      const suffix = searchParams.get('page') === '2' ? `${org}-second` : org
      const row = { id: `rule-${suffix}`, org_id: org, enabled: state.enabled, priority: 100,
        match_expr: `model_requested == ${suffix}`, target_model: 'model-a' }
      return request.fulfill({ json: { data: [row], pagination: { total: 101, total_pages: 3 } } })
    }
    if (request.request().method() !== 'GET') state.writes.push(`unexpected ${pathname}`)
    return request.fulfill({ json: { data: [] } })
  }
  return { state, route }
}

async function checkConflicts(page: Page, state: ReturnType<typeof fixture>['state']) {
  const error = page.getByText(conflict, { exact: true })
  const undo = button(page, 'Undo')
  const act = async (name: string, body: typeof enable, status: number) => {
    const [request] = await Promise.all([
      page.waitForRequest('**/api/rules/rule-a/enable'),
      button(page, name).press('Enter'),
    ])
    assert.equal(request.method(), 'PUT')
    assert.deepEqual(request.postDataJSON(), body)
    assert.equal((await request.response())?.status(), status)
    if (status === 409) await error.waitFor()
    else await error.waitFor({ state: 'hidden' })
    await button(page, state.enabled ? 'Disable' : 'Enable').waitFor()
    assert.equal(await undo.isVisible(), status === 200 && name !== 'Undo')
  }

  state.enabled = false
  await act('Disable', disable, 409)
  state.enabled = true
  await act('Enable', enable, 409)
  await act('Disable', disable, 200)
  state.enabled = true
  await act('Undo', enable, 409)
  await act('Disable', disable, 200)
  await act('Undo', enable, 200)
  assert.deepEqual(state.writes, [disable, enable, disable, enable, disable, enable])
  assert.deepEqual(state.reads, Array(7).fill('a'))

  state.enabled = false
  state.failList = true
  await button(page, 'Disable').click()
  await error.waitFor()
  await page.getByText('refresh failed', { exact: true }).waitFor()
  assert.ok(await button(page, 'Disable').isDisabled())
  assert.equal(await undo.count(), 0)
  state.failList = false
  await button(page, 'Retry').click()
  await button(page, 'Enable').waitFor()
  assert.equal(state.writes.length, 7)
}

async function delayedDisable(page: Page, state: ReturnType<typeof fixture>['state'], status: number, navigate: () => Promise<void>) {
  let release!: () => void
  const delayed = new Promise<void>(resolve => { release = resolve })
  await page.route('**/api/rules/rule-a/enable', async route => {
    state.writes.push(route.request().postDataJSON())
    await delayed
    await route.fulfill({ status, json: status === 409 ? { error: 'conflict' } : { status: 'ok' } })
  }, { times: 1 })
  await Promise.all([page.waitForRequest('**/api/rules/rule-a/enable'), button(page, 'Disable').click()])
  await navigate()
  const reads = state.reads.slice()
  const done = page.waitForResponse('**/api/rules/rule-a/enable')
  release()
  await (await done).finished()
  await page.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
  assert.deepEqual(state.reads, reads)
  assert.equal(await button(page, 'Undo').count(), 0)
  assert.equal(await page.getByText(conflict).count(), 0)
}

async function checkScope(page: Page, state: ReturnType<typeof fixture>['state']) {
  const switchOrg = async (org: string) => {
    await page.evaluate(value => { location.hash = `rules?org=${value}` }, org)
    await button(page, `model_requested == ${org}`).waitFor()
    assert.equal(await button(page, 'Undo').count(), 0)
    assert.equal(await page.getByText(conflict).count(), 0)
  }
  await button(page, 'Enable').click()
  await button(page, 'Undo').waitFor()
  await button(page, 'Disable').waitFor()
  await switchOrg('b')
  await switchOrg('a')
  await delayedDisable(page, state, 200, () => switchOrg('b'))
  await switchOrg('a')
  await delayedDisable(page, state, 409, async () => {
    await switchOrg('b')
    await switchOrg('a')
  })
  await delayedDisable(page, state, 409, async () => {
    await button(page, 'Next').click()
    await button(page, 'model_requested == a-second').waitFor()
  })
  assert.equal(new URL(page.url()).searchParams.get('page'), '2')
  state.failList = true
  await button(page, 'Next').click()
  await button(page, 'Retry').waitFor()
  await page.getByText('Page 3 / 3', { exact: true }).waitFor()
  assert.equal(await button(page, 'Disable').count(), 0)
  state.failList = false
  await button(page, 'Prev').click()
  await button(page, 'model_requested == a-second').waitFor()
  await button(page, 'Prev').click()
  await button(page, 'model_requested == a').waitFor()
  assert.deepEqual(state.writes.slice(6), [disable, enable, disable, disable, disable])
}

async function checkSort(page: Page, state: ReturnType<typeof fixture>['state']) {
  await button(page, 'Disable').click()
  await button(page, 'Undo').waitFor()
  await button(page, 'Enable').waitFor()
  state.failList = true
  const [failed] = await Promise.all([
    page.waitForResponse('**/api/rules?*'),
    button(page, 'Priority').click(),
  ])
  assert.equal(new URL(failed.url()).searchParams.get('sort'), 'priority')
  assert.equal(failed.status(), 503)
  await button(page, 'Retry').waitFor()
  assert.equal(await button(page, 'Undo').count(), 0)
  assert.equal(await button(page, 'Enable').count(), 0)
  state.failList = false
  await button(page, 'Retry').click()
  await button(page, 'Enable').waitFor()
  assert.equal(state.writes.length, 12)
}

export async function checkRuleActivation(browser: Browser, dashboard: string) {
  const require = createRequire(join(dashboard, 'package.json'))
  const bundle = await require('esbuild').build({
    stdin: { resolveDir: dashboard, loader: 'tsx', contents: `
      import { createRoot } from 'react-dom/client'
      import './src/i18n/index.ts'
      import { requestMe } from './src/hooks/usePermissions.ts'
      import { RulesPage } from './src/pages/rules/RulesPage.tsx'
      requestMe().then(me => {
        document.body.dataset.root = String(me?.is_root)
        createRoot(document.getElementById('root')).render(<RulesPage />)
      })` },
    jsx: 'automatic', bundle: true, write: false, format: 'iife', platform: 'browser',
  })
  const page = await browser.newPage({ locale: 'en-US' })
  page.setDefaultTimeout(5000)
  const { state, route } = fixture()
  const errors: string[] = []
  page.on('pageerror', error => errors.push(error.message))
  await page.route('**/*', route)
  await page.route('**/api/rules/rule-a/enable', async route => {
    const body = route.request().postDataJSON()
    state.writes.push(body)
    if (body.expected_enabled !== state.enabled) {
      return route.fulfill({ status: 409, json: { error: 'conflict', current: { id: 'rule-a', enabled: state.enabled } } })
    }
    state.enabled = body.enabled
    await route.fulfill({ json: { status: 'ok' } })
  })
  const load = async (name: string) => {
    await page.goto('http://127.0.0.1/#rules?org=a')
    await page.addScriptTag({ content: bundle.outputFiles[0].text })
    await page.getByRole('button', { name, exact: true, disabled: !state.root }).waitFor()
    assert.equal(await page.locator('body').getAttribute('data-root'), String(state.root))
  }
  try {
    await load('Disable')
    await checkConflicts(page, state)
    await checkScope(page, state)
    await checkSort(page, state)
    state.root = false
    await page.reload()
    await load('Enable')
    assert.ok(await button(page, 'Enable').isDisabled())
    assert.deepEqual(errors, [])
  } finally {
    await page.close()
  }
}
