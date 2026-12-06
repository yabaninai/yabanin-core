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
import { analyticsResultDrillYql } from ${JSON.stringify(join(src, 'lib/analyticsDrill.ts'))}
import { rowDrillYql, pointDrillYql } from ${JSON.stringify(join(src, 'lib/analyticsQuery.ts'))}
import { explorerLink } from ${JSON.stringify(join(src, 'lib/explorerLink.ts'))}
const filter = 'status >= 400'
const result = { query: { filter }, columns: [
  { name: 'time', type: 'time' }, { name: 'model', type: 'string' }, { name: 'requests', type: 'number' }
], rows: [['2026-09-02T00:00:00Z', 'model-a', 3]] }
const params = { from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z', granularity: 'day' }
const mismatch = new URLSearchParams(location.search).has('mismatch')
const applied = mismatch ? 'status >= 500' : filter
const row = analyticsResultDrillYql(result, applied, rowDrillYql(result, result.rows[0], params))
const point = analyticsResultDrillYql(result, applied, pointDrillYql(result, 'model-a · requests', result.rows[0][0], params, true))
function App() { return <>
  {row && <a data-testid="row" href={explorerLink({org:'org-a', from:params.from, to:params.to, yql:row})}>row</a>}
  {point && <button data-testid="point" onClick={() => { location.hash = explorerLink({org:'org-a', from:params.from, to:params.to, yql:point}) }}>point</button>}
</> }
createRoot(document.getElementById('root')).render(<App />)
`

test('rendered analytics row and point drills retain result filters and scope; stale filters fail closed', async () => {
  const esbuild = await import('esbuild')
  const bundle = await esbuild.build({ stdin: { contents: harness, resolveDir: src, loader: 'tsx' }, bundle: true, write: false, format: 'iife', platform: 'browser' })
  const server = createServer((req, res) => {
    if (req.url?.startsWith('/bundle.js')) { res.setHeader('content-type', 'text/javascript'); res.end(bundle.outputFiles[0].text); return }
    res.setHeader('content-type', 'text/html')
    res.end('<!doctype html><html><body><div id="root"></div><script src="/bundle.js"></script></body></html>')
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
    const href = await page.getByTestId('row').getAttribute('href')
    const row = new URLSearchParams(href!.split('?')[1])
    assert.equal(row.get('org'), 'org-a')
    assert.equal(row.get('from'), '2026-09-01T00:00:00Z')
    assert.equal(row.get('to'), '2026-09-08T00:00:00Z')
    assert.equal(row.get('query'), 'status >= 400 and model = model-a and created >= 2026-09-02T00:00:00Z and created < 2026-09-03T00:00:00Z')
    await page.getByTestId('point').click()
    const point = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
    assert.equal(point.get('query'), row.get('query'))
    await page.goto(`${origin}/?mismatch=1`)
    assert.equal(await page.getByTestId('row').count(), 0)
    assert.equal(await page.getByTestId('point').count(), 0)
  } finally {
    await browser.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})
