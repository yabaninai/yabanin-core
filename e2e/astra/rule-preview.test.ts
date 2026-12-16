import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { createRequire } from 'node:module'
import { dirname, join, resolve } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { checkRuleActivation } from './rule-activation.ts'

const dashboard = resolve(fileURLToPath(new URL('../../web/dashboard/', import.meta.url)))
const require = createRequire(join(dashboard, 'package.json'))
const source = join(dashboard, 'src')
const component = join(source, 'pages/rules/RuleFormDrawer.tsx')
const harness = `
import React, { useState } from 'react'
import { createRoot } from 'react-dom/client'
import ${JSON.stringify(join(source, 'i18n/index.ts'))}
import { RuleFormDrawer } from ${JSON.stringify(component)}
window.pending = []
window.fetch = (url, options) => {
  if (String(url).includes('/auth/csrf')) return Promise.resolve(new Response(JSON.stringify({csrf_token:'token'})))
  window.pending.push({ body: JSON.parse(options.body), org: new Headers(options.headers).get('X-Yabanin-Org-Id') })
  return new Promise((resolve, reject) => { window.pending[window.pending.length - 1].resolve = resolve; window.pending[window.pending.length - 1].reject = reject })
}
window.reply = (i, body) => window.pending[i].resolve(new Response(JSON.stringify(body), {status:200}))
window.answer = (i, target) => window.reply(i, {org_id:window.pending[i].org,results:[{matched:true,effective_model:target,terms:[]}]})
window.fail = i => window.pending[i].reject(new Error('stale failure'))
window.flush = () => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))
function App() {
  const [open, setOpen] = useState(true)
  const [org, setOrg] = useState('org-a')
  return <><button id="org" onClick={() => setOrg(org === 'org-a' ? 'org-b' : 'org-a')}>org</button><button id="open" onClick={() => setOpen(true)}>open</button>
    <RuleFormDrawer open={open} editing={null} orgId={org} models={[]} onClose={() => setOpen(false)} onSaved={() => {}} /> </>
}
createRoot(document.getElementById('root')).render(<App />)
`

test('rule preview ignores delayed verdicts and errors across edits and drawer scope', async () => {
  const esbuild = require('esbuild')
  const { chromium } = require('@playwright/test')
  const alias = { react: dirname(require.resolve('react/package.json')), 'react-dom': dirname(require.resolve('react-dom/package.json')) }
  const control = process.env.RULE_PREVIEW_COMPONENT
  const plugins = control ? [{ name: 'control', setup(build: any) {
    build.onLoad({ filter: /RuleFormDrawer\.tsx$/ }, () => ({ contents: readFileSync(control, 'utf8'), loader: 'tsx', resolveDir: dirname(component) }))
  } }] : []
  const bundle = await esbuild.build({ stdin: { contents: harness, resolveDir: dashboard, loader: 'tsx' }, nodePaths: (process.env.NODE_PATH || '').split(':').filter(Boolean), alias, plugins, bundle: true, write: false, format: 'iife', platform: 'browser' })
  const server = createServer((req, res) => {
    if (req.url === '/bundle.js') { res.setHeader('content-type', 'text/javascript'); res.end(bundle.outputFiles[0].text); return }
    res.end('<!doctype html><style>form > div:first-child {height:160px;overflow:auto}</style><div id="root"></div><script src="/bundle.js"></script>')
  })
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  let browser: Awaited<ReturnType<typeof chromium.launch>> | undefined
  try {
    browser = await chromium.launch()
    const page = await browser.newPage()
    await page.goto(`http://127.0.0.1:${address.port}`)
    await page.locator('#rf-expr').fill('model_requested == foo')
    await page.locator('#rf-target').fill('model-a')
    const check = page.getByRole('button', { name: /^(Check|Checking…)$/ })
    const submit = page.getByRole('button', { name: 'Create rule', exact: true })
    const sameBar = await check.evaluate(
      (el: Element, submitButton: Element | null) => submitButton?.parentElement?.contains(el) === true,
      (await submit.elementHandle()) as unknown as Element | null)
    assert.equal(sameBar, true, 'Check must sit in the drawer action bar with the submit button')
    await checkRuleActivation(browser, dashboard)
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 1)
    assert.equal(await check.isDisabled(), true)
    assert.equal(await page.evaluate(() => (window as any).pending[0].org), 'org-a')
    await page.locator('#rf-target').fill('model-b')
    await page.locator('#rf-target').fill('model-a')
    await page.evaluate(async () => { (window as any).answer(0, 'obsolete-target'); await (window as any).flush() })
    await check.waitFor({ state: 'visible' })
    assert.equal(await page.getByText('Matches the sample — routes to obsolete-target').count(), 0)
    await check.focus()
    await page.keyboard.press('Enter')
    await page.waitForFunction(() => (window as any).pending.length === 2)
    await page.keyboard.press('Enter')
    await page.evaluate(() => (window as any).answer(1, 'fresh-target'))
    const fresh = page.getByText('Matches the sample — routes to fresh-target')
    await fresh.waitFor()
    const besideActions = await fresh.evaluate((el: Element) =>
      el.closest('[role="status"]')?.nextElementSibling?.querySelector('button[type="submit"]') != null)
    assert.equal(besideActions, true, 'The preview summary must stay outside the scrolling body beside the action bar')
    assert.equal(await page.locator('#rf-preview-status').getAttribute('tabindex'), '0')
    assert.equal(await check.evaluate((el: Element) => el === document.activeElement), true)
    assert.equal(await page.evaluate(() => (window as any).pending.length), 2)
    await page.locator('#rf-priority').fill('101')
    assert.equal(await fresh.count(), 0)
    const stale = page.getByText('Inputs changed. Check again.', { exact: true })
    await stale.waitFor()

    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 3)
    await page.getByRole('textbox', { name: 'model_requested', exact: true }).fill('changed')
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 4)
    await page.evaluate(async () => { (window as any).answer(2, 'stale-during-pending'); await (window as any).flush() })
    assert.equal(await page.getByText('Matches the sample — routes to stale-during-pending').count(), 0)
    assert.equal(await check.isDisabled(), true)
    await page.evaluate(() => (window as any).answer(3, 'overlap-fresh'))
    await page.getByText('Matches the sample — routes to overlap-fresh').waitFor()

    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 5)
    await page.getByRole('textbox', { name: 'model_requested', exact: true }).fill('newer sample')
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 6)
    await page.evaluate(() => (window as any).answer(5, 'verdict-before-stale-completion'))
    await page.getByText('Matches the sample — routes to verdict-before-stale-completion').waitFor()
    await page.evaluate(async () => { (window as any).answer(4, 'stale-after-fresh'); await (window as any).flush() })
    assert.equal(await page.getByText('Matches the sample — routes to verdict-before-stale-completion').count(), 1)
    assert.equal(await page.getByText('Matches the sample — routes to stale-after-fresh').count(), 0)

    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 7)
    await page.getByRole('textbox', { name: 'session_id', exact: true }).fill('different')
    await page.evaluate(async () => { (window as any).fail(6); await (window as any).flush() })
    assert.equal(await page.getByText('stale failure').count(), 0)
    assert.equal(await stale.count(), 1)
    assert.equal(await page.getByText('Preview unavailable. Try again.').count(), 0)
    const assertIdle = async (scope: 'org' | 'reopen') => {
      assert.equal(await page.locator('#rf-preview-status').textContent(), '')
      assert.equal(await check.textContent(), 'Check')
      assert.equal(await check.isDisabled(), scope === 'reopen')
    }
    const releaseObsolete = async (index: number, outcome: 'success' | 'failure', scope: 'org' | 'reopen') => {
      await assertIdle(scope)
      const field = page.locator('#rf-priority')
      await field.focus()
      const body = page.locator('form > div:first-child')
      await body.evaluate((el: Element) => { el.scrollTop = 24 })
      await page.evaluate(async ([i, result]: [number, string]) => {
        if (result === 'failure') (window as any).fail(i)
        else (window as any).answer(i, 'obsolete-scope')
        await (window as any).flush()
      }, [index, outcome])
      await assertIdle(scope)
      assert.equal(await field.evaluate((el: Element) => el === document.activeElement), true)
      assert.equal(await body.evaluate((el: Element) => el.scrollTop), 24)
    }
    for (const [index, org, outcome] of [[7, 'org-a', 'success'], [8, 'org-b', 'failure']] as const) {
      await check.click()
      await page.waitForFunction((i: number) => (window as any).pending.length === i + 1, index)
      assert.equal(await page.evaluate((i: number) => (window as any).pending[i].org, index), org)
      await page.evaluate(() => document.getElementById('org')!.click())
      await releaseObsolete(index, outcome, 'org')
    }
    for (const [index, outcome] of [[9, 'success'], [10, 'failure']] as const) {
      await check.click()
      await page.waitForFunction((i: number) => (window as any).pending.length === i + 1, index)
      await page.getByRole('button', { name: 'Close', exact: true }).click()
      await page.locator('#open').click()
      await releaseObsolete(index, outcome, 'reopen')
      await page.locator('#rf-expr').fill('model_requested == foo')
      await page.locator('#rf-target').fill('model-b')
    }
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 12)
    await page.evaluate(() => (window as any).reply(11, { org_id: 'org-a', results: [{ matched: false, effective_model: '', terms: null }] }))
    await page.getByText('Preview unavailable. Try again.').waitFor()
    assert.equal(await page.getByText(/Does not match the sample/).count(), 0)
  } finally {
    await browser?.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})
