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
window.writes = []
window.fetch = (url, options) => {
  if (String(url).includes('/auth/csrf')) return Promise.resolve(new Response(JSON.stringify({csrf_token:'token'})))
  if (url !== '/api/rules/preview' || options.method !== 'POST') {
    window.writes.push({url, method:options.method, body:JSON.parse(options.body)})
    return Promise.resolve(new Response('{}', {status:200}))
  }
  window.pending.push({ body: JSON.parse(options.body), org: new Headers(options.headers).get('X-Yabanin-Org-Id') })
  return new Promise((resolve, reject) => { window.pending[window.pending.length - 1].resolve = resolve; window.pending[window.pending.length - 1].reject = reject })
}
window.reply = (i, body, status = 200) => window.pending[i].resolve(new Response(JSON.stringify(body), {status}))
window.answer = (i, matched) => {
  const {org, body:{samples:[sample], ...draft}} = window.pending[i]
  const model = sample.model_requested
  const terms = [{field:'model_requested',operator:'==',value:'foo',actual:model,matched}]
  window.reply(i, {org_id:org,...draft,summary:{total:1,matched:Number(matched)},results:[{
    index:0,requested_model:model,matched,effective_model:matched ? draft.target_model : model,terms
  }]})
}
window.fail = i => window.pending[i].reject(new Error('stale failure'))
window.flush = () => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))
const existing = {id:'rule-a',org_id:'org-a',match_expr:'model_requested == foo',target_model:'model-a',priority:100,enabled:true}
const otherRule = {...existing,id:'rule-b',match_expr:'session_id == next',target_model:'model-b',priority:101}
function App() {
  const [open, setOpen] = useState(true)
  const [org, setOrg] = useState('org-a')
  const [editing, setEditing] = useState(location.search === '?edit' ? existing : null)
  return <><button id="org" onClick={() => setOrg(org === 'org-a' ? 'org-b' : 'org-a')}>org</button><button id="open" onClick={() => setOpen(true)}>open</button>
    {editing && <button id="edit-other" onClick={() => setEditing(otherRule)}>edit another rule</button>}
    <RuleFormDrawer open={open} editing={editing} orgId={org} models={[]} onClose={() => setOpen(false)} onSaved={() => {}} /> </>
}
createRoot(document.getElementById('root')).render(<App />)
`

type Page = import('../../web/dashboard/node_modules/@playwright/test').Page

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
    const url = `http://127.0.0.1:${address.port}/`
    await page.goto(url)
    await page.locator('#rf-expr').fill('model_requested == foo')
    await page.locator('#rf-target').fill('model-a')
    const model = page.getByRole('textbox', { name: 'model_requested', exact: true })
    await model.fill('foo')
    const stale = page.getByText('Inputs changed. Check again.', { exact: true })
    const miss = page.getByText('Does not match the sample — the requested model keeps its route', { exact: true })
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
    await page.evaluate(async () => { (window as any).answer(0, true); await (window as any).flush() })
    await check.waitFor({ state: 'visible' })
    assert.equal(await stale.count(), 1)
    await check.focus()
    await page.keyboard.press('Enter')
    await page.waitForFunction(() => (window as any).pending.length === 2)
    await page.keyboard.press('Enter')
    await page.evaluate(() => (window as any).answer(1, true))
    const fresh = page.getByText('Matches the sample — routes to model-a')
    await fresh.waitFor()
    const besideActions = await fresh.evaluate((el: Element) =>
      el.closest('[role="status"]')?.nextElementSibling?.querySelector('button[type="submit"]') != null)
    assert.equal(besideActions, true, 'The preview summary must stay outside the scrolling body beside the action bar')
    assert.equal(await page.locator('#rf-preview-status').getAttribute('tabindex'), '0')
    assert.equal(await check.evaluate((el: Element) => el === document.activeElement), true)
    assert.equal(await page.evaluate(() => (window as any).pending.length), 2)
    await page.locator('#rf-priority').fill('101')
    assert.equal(await fresh.count(), 0)
    await stale.waitFor()
    assert.equal(await page.getByRole('listitem').count(), 0)

    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 3)
    await model.fill('changed')
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 4)
    await page.evaluate(async () => { (window as any).answer(2, true); await (window as any).flush() })
    assert.equal(await fresh.count(), 0)
    assert.equal(await check.isDisabled(), true)
    await page.evaluate(() => (window as any).answer(3, false))
    await miss.waitFor()
    await page.getByText('model_requested == foo → changed', { exact: false }).waitFor()

    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 5)
    await model.fill('foo')
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 6)
    await page.evaluate(() => (window as any).answer(5, true))
    await fresh.waitFor()
    await page.evaluate(async () => { (window as any).answer(4, false); await (window as any).flush() })
    assert.equal(await fresh.count(), 1)
    assert.equal(await miss.count(), 0)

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
        else (window as any).answer(i, true)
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
      assert.deepEqual(await page.evaluate((i: number) => (window as any).pending[i].body.samples[0], index), org === 'org-a'
        ? { model_requested: 'foo', session_id: 'different', client_ip: '', user_agent: '' }
        : { model_requested: '', session_id: '', client_ip: '', user_agent: '' })
      await page.evaluate(() => document.getElementById('org')!.click())
      assert.equal(await model.inputValue(), '')
      assert.equal(await page.getByRole('textbox', { name: 'session_id', exact: true }).inputValue(), '')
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
      await model.fill('foo')
    }
    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 12)
    await page.evaluate(() => (window as any).reply(11, {
      org_id: 'org-a', match_expr: 'model_requested == foo', target_model: 'model-b', priority: 100,
      summary: { total: 1, matched: 1 }, results: [{ index: 0, requested_model: 'foo', matched: true, effective_model: 'model-b', terms: null }],
    }))
    await page.getByText('Preview unavailable. Try again.').waitFor()
    assert.equal(await page.getByText(/Does not match the sample/).count(), 0)

    await check.click()
    await page.waitForFunction(() => (window as any).pending.length === 13)
    await page.locator('#rf-expr').fill('session_id == different')
    await page.evaluate(async () => { (window as any).answer(12, true); await (window as any).flush() })
    assert.equal(await page.getByText(/Matches the sample/).count(), 0)
    assert.equal(await stale.count(), 1)
    assert.deepEqual(await page.evaluate(() => (window as any).writes), [])

    await page.goto(url)
    await checkResponseBinding(page)
    await page.goto(url)
    await checkOrganizationSwitch(page)
    for (const mode of ['create', 'edit'] as const) {
      await page.goto(`${url}?${mode}`)
      await checkSubmission(page, mode)
    }
    await checkRuleConstructor(page, url)
  } finally {
    await browser?.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})

async function checkRuleConstructor(page: Page, url: string) {
  await page.goto(url)
  await checkConstructorOrgSwitch(page)
  await checkConstructorReopen(page)
  await page.goto(`${url}?edit`)
  await checkConstructorRuleChange(page)
}

function constructorControls(page: Page) {
  return {
    field: page.getByRole('combobox', { name: 'Field', exact: true }),
    operator: page.getByRole('combobox', { name: 'Operator', exact: true }),
    value: page.getByLabel('Value', { exact: true }),
    insert: page.getByRole('button', { name: 'Insert clause', exact: true }),
  }
}

async function fillConstructor(page: Page, value: string) {
  const controls = constructorControls(page)
  await controls.field.selectOption('session_id')
  await controls.operator.selectOption({ label: 'contains' })
  await controls.value.fill(value)
}

async function assertEmptyConstructor(page: Page) {
  const { field, operator, value, insert } = constructorControls(page)
  assert.equal(await field.inputValue(), 'model_requested')
  assert.equal(await operator.inputValue(), ' starts_with ')
  assert.equal(await value.inputValue(), '')
  assert.equal(await insert.isDisabled(), true)
}

async function checkConstructorOrgSwitch(page: Page) {
  const expression = page.locator('#rf-expr')
  const target = page.locator('#rf-target')
  const priority = page.locator('#rf-priority')
  const { field, operator, value, insert } = constructorControls(page)
  await fillConstructor(page, 'org-a-only')
  await expression.fill('model_requested == foo')
  await target.fill('model-b')
  await priority.fill('101')
  assert.equal(await field.inputValue(), 'session_id')
  assert.equal(await operator.inputValue(), ' contains ')
  assert.equal(await value.inputValue(), 'org-a-only')
  assert.equal(await insert.isEnabled(), true)

  await page.locator('#org').click()
  // Send a pointer click without waiting for the disabled button to become enabled.
  await insert.click({ force: true })
  assert.equal(await expression.inputValue(), 'model_requested == foo', 'An org switch must prevent inserting the old value')
  assert.equal(await target.inputValue(), 'model-b')
  assert.equal(await priority.inputValue(), '101')
  await assertEmptyConstructor(page)
  await value.press('Tab')
  assert.equal(await page.locator('button:focus').textContent(), 'Clear')

  await value.fill('org-b-model')
  await value.press('Tab')
  assert.equal(await page.locator('button:focus').textContent(), 'Insert clause')
  await page.keyboard.press('Enter')
  assert.equal(await expression.inputValue(), 'model_requested == foo && model_requested starts_with "org-b-model"')
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
}

async function checkConstructorReopen(page: Page) {
  const expression = page.locator('#rf-expr')
  const { value, insert } = constructorControls(page)
  await fillConstructor(page, 'before-close')
  await page.keyboard.press('Escape')
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  await page.locator('#open').click()
  await assertEmptyConstructor(page)
  assert.equal(await expression.inputValue(), '')
  assert.equal(await page.locator('#rf-target').inputValue(), '')

  await value.fill('after-reopen')
  await insert.click()
  assert.equal(await expression.inputValue(), 'model_requested starts_with "after-reopen"')
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
}

async function checkConstructorRuleChange(page: Page) {
  await fillConstructor(page, 'rule-a-only')
  await page.locator('#edit-other').click()
  await assertEmptyConstructor(page)
  assert.equal(await page.locator('#rf-expr').inputValue(), 'session_id == next')
  assert.equal(await page.locator('#rf-target').inputValue(), 'model-b')
}

async function checkOrganizationSwitch(page: Page) {
  const status = page.locator('#rf-preview-status')
  const model = page.getByRole('textbox', { name: 'model_requested', exact: true })
  const session = page.getByRole('textbox', { name: 'session_id', exact: true })
  const submit = page.getByRole('button', { name: 'Create rule', exact: true })
  const matched = page.getByText('Matches the sample — routes to model-a')
  const sentSample = (index: number) =>
    page.evaluate((i: number) => (window as any).pending[i].body.samples[0], index)
  const sentOrg = (index: number) =>
    page.evaluate((i: number) => (window as any).pending[i].org, index)
  const refuseWithoutWrite = async (state: string) => {
    await submit.click()
    await page.evaluate(() => (window as any).flush())
    assert.deepEqual(await page.evaluate(() => (window as any).writes), [], state)
    assert.equal(await page.getByRole('dialog').isVisible(), true, state)
  }

  await page.locator('#rf-expr').fill('model_requested == foo')
  await page.locator('#rf-target').fill('model-a')
  await model.fill('foo')
  await session.fill('s-a')
  await page.getByLabel('client_ip', { exact: true }).fill('192.0.2.1')
  await page.getByLabel('user_agent', { exact: true }).fill('sample-a')
  const first = await startCheck(page)
  assert.equal(await sentOrg(first), 'org-a')
  assert.deepEqual(await sentSample(first), { model_requested: 'foo', session_id: 's-a', client_ip: '192.0.2.1', user_agent: 'sample-a' })
  await page.evaluate((i: number) => (window as any).answer(i, true), first)
  await matched.waitFor()

  await page.evaluate(() => document.getElementById('org')!.click())
  assert.equal(await status.textContent(), '')
  assert.equal(await model.inputValue(), '')
  assert.equal(await session.inputValue(), '')
  assert.equal(await page.locator('#rf-expr').inputValue(), 'model_requested == foo')
  assert.equal(await page.locator('#rf-target').inputValue(), 'model-a')

  await refuseWithoutWrite('submit without a fresh preview after the org change')
  assert.equal(await status.textContent(), 'Preview against a sample request')
  assert.equal(await page.locator('button:focus').textContent(), 'Check')

  await model.fill('foo')
  await session.fill('s-b')
  const second = await startCheck(page)
  assert.equal(await sentOrg(second), 'org-b')
  assert.deepEqual(await sentSample(second), { model_requested: 'foo', session_id: 's-b', client_ip: '', user_agent: '' })

  await page.evaluate(() => document.getElementById('org')!.click())
  assert.equal(await status.textContent(), '')
  assert.equal(await model.inputValue(), '')
  assert.equal(await session.inputValue(), '')
  await page.evaluate(async (i: number) => { (window as any).answer(i, true); await (window as any).flush() }, second)
  assert.equal(await status.textContent(), '')
  assert.equal(await matched.count(), 0)

  await model.fill('foo')
  const third = await startCheck(page)
  assert.equal(await sentOrg(third), 'org-a')
  assert.deepEqual(await sentSample(third), { model_requested: 'foo', session_id: '', client_ip: '', user_agent: '' })
  await page.evaluate((i: number) => (window as any).answer(i, true), third)
  await matched.waitFor()
  await submit.click()
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [{
    url: '/api/rules', method: 'POST',
    body: { org_id: 'org-a', match_expr: 'model_requested == foo', target_model: 'model-a', priority: 100 },
  }])
}

const draft = { match_expr: 'model_requested == foo', target_model: 'model-a', priority: 100 }
const term = { field: 'model_requested', operator: '==', value: 'foo', actual: 'foo', matched: true }
const match = { index: 0, requested_model: 'foo', matched: true, effective_model: 'model-a', terms: [term] }
const hit = { org_id: 'org-a', ...draft, results: [match], summary: { total: 1, matched: 1 } }
const miss = {
  index: 0, requested_model: 'near', matched: false, effective_model: 'near',
  terms: [{ ...term, actual: 'near', matched: false }],
}
const noHit = { ...hit, results: [miss], summary: { total: 1, matched: 0 } }

async function startCheck(page: Page) {
  const index = await page.evaluate(() => (window as any).pending.length)
  await page.getByRole('button', { name: 'Check', exact: true }).click()
  await page.waitForFunction((i: number) => (window as any).pending.length === i + 1, index)
  return index
}

async function finishCheck(page: Page, index: number, response: unknown, status = 200) {
  await page.evaluate(async ({ index, response, status }) => {
    (window as any).reply(index, response, status)
    await (window as any).flush()
  }, { index, response, status })
  return page.locator('#rf-preview-status').textContent()
}

async function checkResponseBinding(page: Page) {
  await page.locator('#rf-expr').fill('  model_requested == foo ')
  await page.locator('#rf-target').fill(' model-a ')
  const sample = page.getByLabel('model_requested', { exact: true })
  await sample.fill('foo')
  const first = await startCheck(page)
  assert.deepEqual(await page.evaluate(() => (window as any).pending[0].body), {
    ...draft, samples: [{ model_requested: 'foo', session_id: '', client_ip: '', user_agent: '' }],
  })
  assert.equal(await finishCheck(page, first, hit), 'Matches the sample — routes to model-a')
  const accepted: string[] = []
  const reject = async (field: string, reply: unknown) => {
    const text = await finishCheck(page, await startCheck(page), reply)
    if (text !== 'Preview unavailable. Try again.' || await page.getByRole('listitem').count()) accepted.push(field)
  }
  await reject('scope', { ...hit, org_id: 'org-b' })
  await reject('expression', { ...hit, match_expr: 'model_requested == bar' })
  await reject('target', { ...hit, target_model: 'other' })
  await reject('priority', { ...hit, priority: 101 })
  await reject('no results', { ...hit, results: [] })
  await reject('extra result', { ...hit, results: [match, match] })
  await reject('index', { ...hit, results: [{ ...match, index: 1 }] })
  await reject('requested model', { ...hit, results: [{ ...match, requested_model: 'near' }] })
  await reject('matched route', { ...hit, results: [{ ...match, effective_model: 'other' }] })
  await reject('empty terms', { ...hit, results: [{ ...match, terms: [] }] })
  await reject('actual', { ...hit, results: [{ ...match, terms: [{ ...term, actual: 'other' }] }] })
  await reject('operator', { ...hit, results: [{ ...match, terms: [{ ...term, operator: '!=' }] }] })
  await reject('expected', { ...hit, results: [{ ...match, terms: [{ ...term, value: 'bar' }] }] })
  await reject('summary', { ...hit, summary: { total: 1, matched: 0 } })
  await sample.fill('near')
  await reject('miss route', { ...noHit, results: [{ ...miss, effective_model: 'model-a' }] })
  assert.deepEqual(accepted, [])
  assert.equal(await finishCheck(page, await startCheck(page), noHit), 'Does not match the sample — the requested model keeps its route')
  await checkTraceCoverage(page)
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
}

async function checkTraceCoverage(page: Page) {
  const sample = page.getByLabel('model_requested', { exact: true })
  await sample.fill('')
  await page.locator('#rf-expr').fill('session_id == s1 && org_id == org-a')
  await page.getByLabel('session_id', { exact: true }).fill('s1')
  const session = { field: 'session_id', operator: '==', value: 's1', actual: 's1', matched: true }
  const scope = { field: 'org_id', operator: '==', value: 'org-a', actual: 'org-a', matched: true }
  const sessionHit = { ...hit, match_expr: 'session_id == s1 && org_id == org-a',
    results: [{ ...match, requested_model: '', terms: [session, scope] }] }
  assert.equal(await finishCheck(page, await startCheck(page), sessionHit), 'Matches the sample — routes to model-a')
  const unknown = { ...session, field: 'unknown', actual: '' }
  for (const terms of [[scope], [unknown, scope], [scope, scope], [scope, session]]) {
    const response = { ...sessionHit, results: [{ ...sessionHit.results[0], terms }] }
    assert.equal(await finishCheck(page, await startCheck(page), response), 'Preview unavailable. Try again.')
    await page.locator('button[type="submit"]').click()
    await page.evaluate(() => (window as any).flush())
    assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
    assert.equal(await page.getByRole('dialog').isVisible(), true)
  }
  await page.getByLabel('session_id', { exact: true }).fill('s2')
  assert.equal(await finishCheck(page, await startCheck(page), sessionHit), 'Preview unavailable. Try again.')
  await page.locator('#rf-expr').fill('session_id == "s1||s2" || model_requested in "foo","bar"')
  await sample.fill('foo')
  const terms = [
    { ...session, value: 's1||s2', actual: 's2', matched: false },
    { ...term, operator: 'in', value: '"foo","bar"' },
  ]
  const mixed = { ...hit, match_expr: 'session_id == "s1||s2" || model_requested in "foo","bar"', results: [{ ...match, terms }] }
  assert.equal(await finishCheck(page, await startCheck(page), mixed), 'Matches the sample — routes to model-a')
  const expression = 'session_id == s1 || model_requested == foo && org_id == org-a'
  await page.locator('#rf-expr').fill(expression)
  const mixedTerms = [{ ...session, actual: 's2', matched: false }, term, scope]
  const precedence = { ...hit, match_expr: expression, results: [{ ...match, terms: mixedTerms }] }
  assert.equal(await finishCheck(page, await startCheck(page), precedence), 'Matches the sample — routes to model-a')
  const invalid = { ...precedence, results: [{ ...match, terms: [mixedTerms[0], term, { ...scope, matched: false }] }] }
  assert.equal(await finishCheck(page, await startCheck(page), invalid), 'Preview unavailable. Try again.')
  const decisiveTerms = [{ ...mixedTerms[0], matched: true }, { ...term, matched: false }, { ...scope, matched: false }]
  const decisive = { ...precedence, results: [{ ...match, terms: decisiveTerms }] }
  assert.equal(await finishCheck(page, await startCheck(page), decisive), 'Matches the sample — routes to model-a')
  const falseVerdict = { ...decisive, summary: { total: 1, matched: 0 },
    results: [{ ...match, matched: false, effective_model: 'foo', terms: decisiveTerms }] }
  assert.equal(await finishCheck(page, await startCheck(page), falseVerdict), 'Preview unavailable. Try again.')
}

async function checkSubmission(page: Page, mode: 'create' | 'edit') {
  const sample = page.getByLabel('model_requested', { exact: true })
  const submit = page.locator('button[type="submit"]')
  const status = page.locator('#rf-preview-status')
  const refuse = async (state: string) => {
    await submit.click()
    await page.evaluate(() => (window as any).flush())
    assert.deepEqual(await page.evaluate(() => (window as any).writes), [], `${mode}: ${state}`)
    assert.equal(await page.getByRole('dialog').isVisible(), true)
  }
  if (mode === 'edit') {
    await page.evaluate(() => document.getElementById('org')!.click())
    assert.equal(await page.getByRole('button', { name: 'Check', exact: true }).isDisabled(), true)
    await refuse('wrong organization')
    await page.evaluate(() => document.getElementById('org')!.click())
  } else {
    await page.locator('#rf-expr').fill(draft.match_expr)
    await page.locator('#rf-target').fill(draft.target_model)
  }
  await sample.fill('foo')
  await sample.press('Enter')
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
  assert.equal(await page.locator('button:focus').textContent(), 'Check')
  assert.equal(await status.textContent(), 'Preview against a sample request')
  assert.equal(await finishCheck(page, await startCheck(page), hit), 'Matches the sample — routes to model-a')
  await page.locator('#rf-target').fill('model-b')
  assert.equal(await status.textContent(), 'Inputs changed. Check again.')
  await refuse('target changed after a successful check')
  await page.locator('#rf-target').fill('model-a')
  assert.equal(await finishCheck(page, await startCheck(page), hit), 'Matches the sample — routes to model-a')
  const retry = await startCheck(page)
  await refuse('pending recheck')
  assert.equal(await finishCheck(page, retry, { error: 'denied' }, 403), 'You don’t have permission to preview this rule.')
  await refuse('denied')
  assert.match(await finishCheck(page, await startCheck(page), { reason: 'invalid_match_expression' }, 400) ?? '', /^The server rejected the expression:/)
  await refuse('invalid')
  assert.equal(await finishCheck(page, await startCheck(page), {}, 503), 'Preview unavailable. Try again.')
  await refuse('unavailable')
  assert.equal(await finishCheck(page, await startCheck(page), hit), 'Matches the sample — routes to model-a')
  await sample.fill('near')
  assert.equal(await status.textContent(), 'Inputs changed. Check again.')
  assert.equal(await page.getByRole('listitem').count(), 0)
  await refuse('sample edit')
  const obsolete = await startCheck(page)
  await sample.fill('foo')
  await sample.fill('near')
  assert.equal(await finishCheck(page, obsolete, noHit), 'Inputs changed. Check again.')
  await refuse('late check after reverting sample')
  const pending = await startCheck(page)
  await page.locator('#rf-priority').fill('101')
  assert.equal(await finishCheck(page, pending, noHit), 'Inputs changed. Check again.')
  await refuse('late check after draft edit')
  assert.equal(await finishCheck(page, await startCheck(page), noHit), 'Preview unavailable. Try again.')
  await refuse('contradictory priority')
  await sample.fill('foo')
  await page.locator('#rf-priority').fill('100')
  await checkContradictions(page, mode)
  await page.locator('#rf-priority').fill('101')
  if (mode === 'create') await sample.fill('near')
  const current = { ...(mode === 'edit' ? hit : noHit), priority: 101 }
  assert.equal(await finishCheck(page, await startCheck(page), current), mode === 'edit'
    ? 'Matches the sample — routes to model-a' : 'Does not match the sample — the requested model keeps its route')
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
  assert.equal(await page.getByRole('alert').count(), 0)
  await submit.click()
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  const body = { ...draft, priority: 101 }
  assert.deepEqual(await page.evaluate(() => (window as any).writes), [mode === 'edit'
    ? { url: '/api/rules/rule-a', method: 'PUT', body }
    : { url: '/api/rules', method: 'POST', body: { ...body, org_id: 'org-a' } }])
}

async function checkContradictions(page: Page, mode: 'create' | 'edit') {
  const expression = 'model_requested == foo && session_id == s1'
  await page.locator('#rf-expr').fill(expression)
  await page.getByLabel('session_id', { exact: true }).fill('s1')
  const terms = [term, { field: 'session_id', operator: '==', value: 's1', actual: 's1', matched: true }]
  for (const matched of [true, false]) {
    const response = { ...hit, match_expr: expression, summary: { total: 1, matched: Number(matched) },
      results: [{ ...match, matched, effective_model: matched ? 'model-a' : 'foo', terms: terms.map(t => ({ ...t, matched: !matched })) }] }
    assert.equal(await finishCheck(page, await startCheck(page), response), 'Preview unavailable. Try again.', `${mode}: contradictory ${matched}`)
    assert.equal(await page.getByRole('listitem').count(), 0)
    await page.locator('button[type="submit"]').click()
    await page.evaluate(() => (window as any).flush())
    assert.deepEqual(await page.evaluate(() => (window as any).writes), [])
    assert.equal(await page.locator('button:focus').textContent(), 'Check')
  }
  await page.locator('#rf-expr').fill(draft.match_expr)
}
