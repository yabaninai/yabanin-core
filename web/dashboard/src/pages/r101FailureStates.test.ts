import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createRequire } from 'node:module'
import assert from 'node:assert/strict'
import { describe, it, type TestContext } from 'node:test'
import { createReactHost } from '../../test-fixtures/reactHost.ts'

// A failed read must be distinguishable from a successful empty result.

const here = dirname(fileURLToPath(import.meta.url))
const pageSrc = (name: string): string => readFileSync(join(here, name), 'utf8')

describe('R101 failure wiring of the newly smoked screens', () => {
  it('FeedbackPage: the caught message renders in an error notice; aborts stay silent; empty needs a settled load', () => {
    const src = pageSrc('FeedbackPage.tsx')
    assert.match(src, /if \(!\(e instanceof DOMException && e\.name === 'AbortError'\)\)\s*\{\s*setError\(/,
      'a superseded load must not render as an error')
    // fix: the error notice REPLACES the card area (error → retry
    // action). Before, the error rendered above the card whose empty branch
    // also claimed «No feedback recorded yet» — a failure reading as a
    // successful empty result.
    assert.match(src, /\{error \? \(\s*<StateNotice\s+state="error"\s+message=\{error\}\s+action=\{\{ label: t\('common\.retry'\), onClick: \(\) => void load\(page, orgId, rating\) \}\}\s*\/>\s*\) : \(/,
      'the failure is one error notice (server text + retry), never error + fake empty')
    assert.match(src, /const empty = !loading && entries\.length === 0/,
      'empty is only claimed once the load settled (the card itself is gated on !error)')
  })

  it('PolicyDecisionsPage: a failed load clears the rows, shows loadFailed + retry, and gates it on loaded', () => {
    const src = pageSrc('PolicyDecisionsPage.tsx')
    // failure never set failed, so a 403/500 rendered the EMPTY notice
    // (empty data without diagnostics). Pinned on the corrected === shape.
    assert.match(src, /\.catch\(\(\) => \{ if \(gen\.current === g\) \{ setFailed\(true\); setRows\(\[\]\); setTotal\(0\) \} \}\)/,
      'failure of the current load drops the rows (no stale table, no false empty)')
    assert.match(src, /state="error"\s+message=\{t\('policyDecisions\.loadFailed'\)\}\s+action=\{\{ label: t\('common\.retry'\), onClick: \(\) => reload\(page\) \}\}/,
      'the error notice uses the documented loadFailed copy and offers the retry action')
    assert.match(src, /\.then\(res => \{\s*if \(gen\.current !== g\) return\s*setRows\(res\.rows\)/,
      'stale successes are still discarded (the newest load owns the screen)')
  })

  it('PromptsPage: the list failure renders an error notice; label-chip failures degrade to empty chips', () => {
    const src = pageSrc('prompts/PromptsPage.tsx')
    // error branch, which preempts the empty row — the standalone notice
    // above the card left the table claiming «No prompts … yet» under the
    // error (a failure reading as a successful empty library).
    assert.match(src, /error=\{list\.error\}/,
      'the DataTable error branch owns the failure (priority over the empty row)')
    assert.ok(!src.includes('{list.error && <StateNotice state="error" message={list.error} />}'),
      'no duplicate standalone notice that let the table fake an empty library')
    assert.match(src, /\.catch\(\(\) => \[p\.id, \[\] as PromptLabelName\[\]\] as const\)/,
      'best-effort label chips fail to empty (documented; the detail view is authoritative)')
  })

  it('GuardrailsPage: the card gate is delegated to the pinned model (fail-closed while /api/me loads)', () => {
    const src = pageSrc('GuardrailsPage.tsx')
    assert.ok(src.includes('guardrailsCardOpenable'),
      'the gate ordering lives in guardrailsModel.test.ts — the page must not re-derive it')
    assert.ok(src.includes('guardrails-locked-'),
      'locked cards stay visible while the rights answer is pending')
  })
})

const require = createRequire(import.meta.url)
const orgA = '/api/organizations/org-a/mcp/user-credentials'
const orgB = '/api/organizations/org-b/mcp/user-credentials'
const rowA = {
  id: 'cred-a', org_id: 'org-a', server_id: 'server-a', server_name: 'bridge', agent_key_id: 'agent-a',
  kind: 'headers', secret_last4: '8rX2', has_secret: true, status: 'active', version: 1,
  created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
}
const rowB = { ...rowA, id: 'cred-b', org_id: 'org-b', server_id: 'server-b', agent_key_id: 'agent-b' }

type CredentialFetch = (url: string, init?: RequestInit) => Response | Promise<Response>

function installCredentialFetch(t: TestContext, isRoot: boolean, credentials: CredentialFetch) {
  const calls: string[] = []
  t.mock.method(globalThis, 'fetch', async (url: string, init?: RequestInit) => {
    if (url === '/api/me') return Response.json({ is_root: isRoot })
    if (url.startsWith('/api/organizations?')) return Response.json({ data: [] })
    if (url.endsWith('/mcp/servers')) return Response.json([])
    if (url === '/auth/csrf') return Response.json({ csrf_token: 'fixture-csrf' })
    calls.push(`${init?.method ?? 'GET'} ${url}`)
    return credentials(url, init)
  })
  return calls
}

async function loadCredentialsPage() {
  const { build } = require('esbuild') as typeof import('esbuild')
  const { outputFiles } = await build({
    stdin: { contents: `export { McpCredentialsPage } from './McpCredentialsPage.tsx'`, resolveDir: here },
    bundle: true, packages: 'external', platform: 'node', format: 'cjs', jsx: 'automatic', write: false,
  })
  const module = { exports: {} as { McpCredentialsPage: typeof import('./McpCredentialsPage').McpCredentialsPage } }
  new Function('module', 'exports', 'require', outputFiles[0].text)(module, module.exports, require)
  return module.exports.McpCredentialsPage
}

async function mountMC4(t: TestContext, isRoot: boolean, credentials: CredentialFetch) {
  const { container, window, globals } = createReactHost('#mcp-credentials?org=org-a')
  const restore = Object.keys(globals).map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
  Object.assign(globalThis, globals)
  const { act, createElement } = require('react') as typeof import('react')
  const { createRoot } = require('react-dom/client') as typeof import('react-dom/client')
  const { Simulate } = require('react-dom/test-utils') as typeof import('react-dom/test-utils')
  const root = createRoot(container as unknown as HTMLElement)
  t.after(async () => {
    await act(() => root.unmount())
    for (const [key, descriptor] of restore) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  })
  const calls = installCredentialFetch(t, isRoot, credentials)
  const { I18nextProvider } = require('react-i18next') as typeof import('react-i18next')
  const { createInstance } = require('i18next') as typeof import('i18next')
  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: { en: { translation: require('../i18n/en.json') } }, interpolation: { escapeValue: false } })
  const Page = await loadCredentialsPage()
  await act(() => root.render(createElement(I18nextProvider, { i18n }, createElement(Page))))
  const button = (label: string) => {
    const control = container.select(e => e.tagName === 'BUTTON' && e.textContent === label)
    assert.ok(control, `missing button: ${label}`)
    return control
  }
  return {
    text: () => container.textContent,
    calls,
    isDisabled: (label: string) => button(label).hasAttribute('disabled'),
    click: (label: string) => act(() => Simulate.click(button(label) as unknown as HTMLElement)),
    type: (value: string) => act(() => {
      const input = container.select(e => e.attrs.id === 'action-dialog-name')
      assert.ok(input)
      Simulate.change(input as unknown as HTMLElement, { target: { value } } as unknown as Parameters<typeof Simulate.change>[1])
    }),
    switchOrg: (org: string) => act(() => {
      window.location.hash = `#mcp-credentials?org=${org}`
      window.dispatchEvent(new Event('hashchange'))
    }),
    settle: () => act(async () => {}),
  }
}

it('McpCredentialsPage: root lists masked rows and must type the pair before revoke', async t => {
  let deleted = false
  const page = await mountMC4(t, true, (url, init) => {
    if (url === orgA) return Response.json(deleted ? [] : [rowA])
    assert.equal(url, `${orgA}/bridge/agent-a`)
    assert.equal(init?.method, 'DELETE')
    assert.equal(init?.credentials, 'include')
    assert.equal(new Headers(init?.headers).get('X-CSRF-Token'), 'fixture-csrf')
    assert.deepEqual(JSON.parse(String(init?.body)), { confirmation: 'bridge/agent-a' })
    deleted = true
    return new Response(null, { status: 204 })
  })
  assert.match(page.text(), /agent-a/)
  assert.match(page.text(), /8rX2/)
  await page.click('Revoke')
  const confirm = 'Revoke credential bridge/agent-a'
  assert.ok(page.isDisabled(confirm))
  await page.type('bridge/agent-b')
  assert.ok(page.isDisabled(confirm))
  assert.deepEqual(page.calls, [`GET ${orgA}`])
  await page.type('bridge/agent-a')
  assert.equal(page.isDisabled(confirm), false)
  await page.click(confirm)
  assert.doesNotMatch(page.text(), /agent-a/)
  assert.match(page.text(), /No agent credentials stored yet/)
  assert.deepEqual(page.calls, [`GET ${orgA}`, `DELETE ${orgA}/bridge/agent-a`, `GET ${orgA}`])
})

it('McpCredentialsPage: denied role never loads operator rows', async t => {
  const page = await mountMC4(t, false, () => { throw new Error('unexpected credential request') })
  assert.match(page.text(), /ask a root operator/)
  assert.deepEqual(page.calls, [])
})

it('McpCredentialsPage: retries an honest error and renders a successful empty list', async t => {
  let online = false
  const page = await mountMC4(t, true, () => online
    ? Response.json([])
    : Response.json({ error: 'fixture store unavailable' }, { status: 503 }))
  assert.match(page.text(), /fixture store unavailable/)
  assert.doesNotMatch(page.text(), /No agent credentials stored yet/)
  online = true
  await page.click('Retry')
  assert.match(page.text(), /No agent credentials stored yet/)
  assert.doesNotMatch(page.text(), /fixture store unavailable/)
})

it('McpCredentialsPage: a late old-organization reply cannot replace current rows', async t => {
  const a = Promise.withResolvers<Response>()
  const page = await mountMC4(t, true, url => {
    if (url === orgA) return a.promise
    assert.equal(url, orgB)
    return Response.json([rowB])
  })
  assert.deepEqual(page.calls, [`GET ${orgA}`])
  await page.switchOrg('org-b')
  assert.match(page.text(), /agent-b/)
  a.resolve(Response.json([rowA]))
  await page.settle()
  assert.match(page.text(), /agent-b/)
  assert.doesNotMatch(page.text(), /agent-a/)
  assert.deepEqual(page.calls, [`GET ${orgA}`, `GET ${orgB}`])
})

it('McpCredentialsPage: switching organizations discards the old revoke dialog', async t => {
  const page = await mountMC4(t, true, url => Response.json(url === orgA ? [rowA] : [rowB]))
  await page.click('Revoke')
  await page.type('bridge/agent-a')
  assert.equal(page.isDisabled('Revoke credential bridge/agent-a'), false)
  await page.switchOrg('org-b')
  assert.match(page.text(), /agent-b/)
  assert.doesNotMatch(page.text(), /agent-a/)
  assert.deepEqual(page.calls, [`GET ${orgA}`, `GET ${orgB}`])
})
