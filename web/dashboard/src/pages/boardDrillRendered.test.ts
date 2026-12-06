import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const src = join(dirname(fileURLToPath(import.meta.url)), '..')
const harness = `
import React from 'react'
import { createRoot } from 'react-dom/client'
import ${JSON.stringify(join(src, 'i18n/index.ts'))}
import { BoardPanelCard } from ${JSON.stringify(join(src, 'components/astra/BoardPanelCard.tsx'))}
import { drillPanelPoint } from ${JSON.stringify(join(src, 'lib/boardPanels.ts'))}
import { resolveBoard, explorerHash } from ${JSON.stringify(join(src, 'lib/boards.ts'))}
const win = { from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z' }
const resolved = resolveBoard('reliability', ['git.repo'], { team: '', repo: 'a "quoted" repo', issue: '' })[0]
const panel = { id: 'test', titleKey: 'analytics.title', hidden: false, slower: false, query: {
  metrics: ['requests'], groupBy: ['label:issue', 'model'], granularity: 'none', filter: resolved.query.filter, top: 20, chart: 'bar'
} }
const result = { query: { filter: resolved.query.filter }, source: 'raw', columns: [
  { name: 'label:issue', type: 'string' }, { name: 'model', type: 'string' }, { name: 'requests', type: 'number' }
], rows: [['PAY / 1', 'gpt', 3]], totals: { requests: 3 }, coverage: {}, truncated: false }
if (new URLSearchParams(location.search).has('collision')) result.rows.push(['PAY', '1 / gpt', 2])
if (new URLSearchParams(location.search).has('bad')) result.rows[0][1] = \`both ' and "\`
if (new URLSearchParams(location.search).has('unsupported')) result.query.filter = 'team = team-a'
if (new URLSearchParams(location.search).has('overflow')) result.query.filter = 'label.git.repo = ' + 'a'.repeat(1950)
if (new URLSearchParams(location.search).has('unfiltered')) result.query.filter = ''
if (new URLSearchParams(location.search).has('missing')) delete result.query.filter
createRoot(document.getElementById('root')).render(<BoardPanelCard panel={panel} result={result}
  explorerHref={explorerHash('org-a', win.from, win.to, panel, { extraFilter: resolved.query.filter })} metricFmt={{locale:'en', currency:'USD'}}
  onPointClick={drillPanelPoint(panel, result, 'org-a', win)} />)
`

test('rendered board bar preserves its source tuple and refuses collisions', async () => {
  const esbuild = await import('esbuild')
  const bundle = await esbuild.build({ stdin: { contents: harness, resolveDir: src, loader: 'tsx' }, bundle: true, write: false, format: 'iife', platform: 'browser' })
  const server = createServer((req, res) => {
    if (req.url?.startsWith('/bundle.js')) { res.setHeader('content-type', 'text/javascript'); res.end(bundle.outputFiles[0].text); return }
    res.setHeader('content-type', 'text/html')
    res.end('<!doctype html><html><body><div id="root" style="width:1000px"></div><script src="/bundle.js"></script></body></html>')
  })
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  const { chromium } = await import('@playwright/test')
  const browser = await chromium.launch()
  try {
    const page = await browser.newPage()
    const origin = `http://127.0.0.1:${address.port}`
    await page.goto(origin)
    const href = await page.locator('a[href^="#analytics?"]').getAttribute('href')
    assert.equal(new URLSearchParams(href!.split('?')[1]).get('f'), `label.git.repo = 'a "quoted" repo'`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    const hash = await page.evaluate(() => location.hash)
    const query = new URLSearchParams(hash.split('?')[1])
    assert.equal(query.get('org'), 'org-a')
    assert.equal(query.get('query'), `(label.git.repo = 'a "quoted" repo') and label.issue = "PAY / 1" and model = gpt and created >= 2026-09-01T00:00:00Z and created < 2026-09-08T00:00:00Z`)
    await page.goto(`${origin}/?collision=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?bad=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?unsupported=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?overflow=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?missing=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?unfiltered=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#requests-explorer\?/)
  } finally {
    await browser.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})
