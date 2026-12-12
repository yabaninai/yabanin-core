// Real-Chromium tests for the start guard of useScopedQuery: a `load` that
// outlived its scope, or its hook, starts nothing (probe: useScopedQuery.harness.tsx).

import { test, before } from 'node:test'
import assert from 'node:assert/strict'
import { mkdirSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

type Page = import('@playwright/test').Page
type Snapshot = { org: string; data: string | null; loading: boolean; error: string }

const here = dirname(fileURLToPath(import.meta.url))
const dashboard = join(here, '..', '..', '..')
const cacheDir = join(dashboard, 'node_modules', '.cache', 'use-scoped-query-test')

before(async () => {
  // Bundling, launching and closing are setup: a failure here fails every
  // test below instead of skipping it — a skip would report a required
  // gate green with no case run.
  mkdirSync(cacheDir, { recursive: true })
  const esbuild = await import('esbuild')
  await esbuild.build({
    entryPoints: [join(here, '../../test-fixtures/useScopedQuery.harness.tsx')],
    bundle: true,
    format: 'iife',
    outfile: join(cacheDir, 'harness.js'),
    absWorkingDir: dashboard,
    jsx: 'automatic',
    logLevel: 'silent',
  })
  const { chromium } = await import('@playwright/test')
  const browser = await chromium.launch()
  await browser.close()
})

async function withPage(fn: (page: Page) => Promise<void>): Promise<void> {
  const { chromium } = await import('@playwright/test')
  const browser = await chromium.launch()
  try {
    const page = await browser.newPage()
    // A step that cannot happen fails in seconds instead of hanging the
    // runner.
    page.setDefaultTimeout(15_000)
    await page.setContent('<!doctype html><html><body><div id="root"></div></body></html>')
    await page.addScriptTag({ path: join(cacheDir, 'harness.js') })
    await fn(page)
  } finally {
    await browser.close()
  }
}

// ── Driving helpers ────────────────────────────────────────────────────────

type Harness = Record<string, (...args: unknown[]) => unknown>

// One control of the harness (it hangs them on globalThis).
function control<R>(page: Page, name: string, ...args: unknown[]): Promise<R> {
  const run = page.evaluate(([n, a]) => (globalThis as unknown as Harness)[n](...a), [name, args] as const)
  return run as Promise<R>
}

const callsOf = (page: Page): Promise<string[]> => control(page, '__calls')
const abortedOf = (page: Page): Promise<string[]> => control(page, '__aborted')
const probe = (page: Page): Promise<Snapshot> => control(page, '__probeSnapshot')

const url = (org: string): string => `/api/probe?org_id=${org}`
const ORG_A = url('org-a')
const ORG_B = url('org-b')

// Start on `org` and wait until its data is on screen and nothing loads.
async function start(page: Page, org: string): Promise<void> {
  await control(page, '__start', org)
  await settled(page, org)
}

// Wait until `org`'s data is applied and no load is in flight.
async function settled(page: Page, org: string): Promise<void> {
  await page.waitForFunction(
    (o: string) => {
      const s = (globalThis as unknown as { __probeSnapshot: () => Snapshot }).__probeSnapshot()
      return s.data === o && !s.loading
    },
    org,
    { timeout: 15_000 },
  )
}

// Wait until a load is in flight.
function loadingStarted(page: Page): Promise<void> {
  return page.waitForFunction(
    () => (globalThis as unknown as { __probeSnapshot: () => Snapshot }).__probeSnapshot().loading,
    undefined,
    { timeout: 15_000 },
  )
}

// Let React flush and the microtasks of a just-released reply run.
const settle = (page: Page): Promise<void> => page.evaluate(
  () => new Promise<void>(resolve => {
    requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(resolve, 0)))
  }),
)

// ── Tests ──────────────────────────────────────────────────────────────────

test('a refresh captured under the previous org is ignored after a switch: it neither aborts the current load nor fetches', async () => {
  await withPage(async page => {
    await start(page, 'org-a')
    await control(page, '__capture')
    await control(page, '__hold', 'org-b')
    await control(page, '__switch', 'org-b')
    await loadingStarted(page)
    await control(page, '__refreshCaptured')
    await settle(page)
    assert.deepEqual(await callsOf(page), [ORG_A, ORG_B], 'the stale closure fetched nothing')
    assert.equal((await abortedOf(page)).includes(ORG_B), false, 'and aborted nothing: the current org\'s read is still live')
    assert.equal((await probe(page)).loading, true, 'the current org\'s load was not cancelled')
    await control(page, '__release', 'org-b')
    await settled(page, 'org-b')
    assert.equal((await probe(page)).data, 'org-b', 'the current org\'s load completed')
  })
})

test('a refresh captured before leaving an org stays ignored after returning to it: the epoch moved on', async () => {
  await withPage(async page => {
    await start(page, 'org-a')
    await control(page, '__capture')
    await control(page, '__switch', 'org-b')
    await settled(page, 'org-b')
    await control(page, '__switch', 'org-a')
    await settled(page, 'org-a')
    assert.equal((await probe(page)).data, 'org-a')
    await control(page, '__refreshCaptured')
    await settle(page)
    assert.deepEqual(await callsOf(page), [ORG_A, ORG_B, ORG_A], 'the pre-departure closure fetched nothing on return')
    assert.equal((await probe(page)).loading, false)
  })
})

test('a load requested after the hook unmounted is ignored', async () => {
  await withPage(async page => {
    await start(page, 'org-a')
    await control(page, '__capture')
    await control(page, '__unmount')
    await control(page, '__refreshCaptured')
    await settle(page)
    assert.deepEqual(await callsOf(page), [ORG_A], 'nothing was fetched for a hook that is gone')
  })
})

test('control: the current scope\'s own refresh does fetch — so "ignored" above is not vacuous', async () => {
  await withPage(async page => {
    await start(page, 'org-a')
    await control(page, '__hold', 'org-a')
    await control(page, '__refresh')
    await loadingStarted(page)
    assert.equal((await probe(page)).data, 'org-a', 'a refresh keeps the last good data on screen while in flight')
    await control(page, '__release', 'org-a')
    await settled(page, 'org-a')
    assert.deepEqual(await callsOf(page), [ORG_A, ORG_A], 'the live closure did fetch')
    assert.equal((await probe(page)).error, '')
  })
})
