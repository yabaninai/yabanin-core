// Real-Chromium interaction tests for the agent-keys panel: the REAL panel
// tree runs in a headless page against the stateful stub of agentKeysDelegationFlows.harness.tsx.

import { test, before } from 'node:test'
import assert from 'node:assert/strict'
import { mkdirSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

type Page = import('@playwright/test').Page
type Row = Record<string, unknown>
type Call = { url: string; method: string; body: string; headers: Record<string, string> }
type World = {
  me: Row | null
  session?: Row | null
  keys: Record<string, Row[]>
  delegations: Record<string, Row[] | null>
  budgets?: Record<string, number>
  failKeys?: string[]
}
// The stub's stored state and a settled wrapper result (harness types).
type Store = {
  keys: Record<string, Row[]>
  delegations: Record<string, Row[] | null>
  budgets: Record<string, number>
  issued: number
}
type Outcome = { ok: true } | { ok: false; status: number; error: string }

const here = dirname(fileURLToPath(import.meta.url))
const dashboard = join(here, '..', '..', '..')
const cacheDir = join(dashboard, 'node_modules', '.cache', 'agent-keys-delegation-test')

before(async () => {
  // Bundling, launching and closing are setup: a failure here fails every
  // test below instead of skipping it — a skip would report a required
  // gate green with no case run.
  mkdirSync(cacheDir, { recursive: true })
  const esbuild = await import('esbuild')
  await esbuild.build({
    entryPoints: [join(here, 'agentKeysDelegationFlows.harness.tsx')],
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

// ── Fixtures (server wire shapes; role row from adminstore.rolePermissions) ──

const DAY_MS = 86_400_000

// org_admin holds agent_keys.manage but NOT requests.read_payloads.
const ORG_ADMIN_PERMS = [
  'analytics.read', 'requests.read', 'lineage.read', 'lineage.verify', 'audit.read',
  'security.read', 'security.manage', 'keys.manage', 'agent_keys.manage', 'budgets.manage',
  'members.manage', 'routing.manage', 'policies.manage', 'org.update',
]
const READER_PERMS = ['analytics.read', 'requests.read', 'lineage.read']

function me(id: string, orgPermissions: string[] | null): Row {
  return {
    id, name: id, email: id + '@example.test', is_root: orgPermissions === null,
    organizations: orgPermissions === null
      ? []
      : [{ id: 'org-43', name: 'Acme', role: 'org_admin', permissions: orgPermissions }],
  }
}

const ROOT: Row = me('root-1', null)

const key = (id: string, name: string, extra: Row = {}): Row => ({
  id, org_id: 'org-43', name, active: true, created_at: '2026-11-01T00:00:00Z', ...extra,
})

const ROOT_KEY = key('ak-root', 'root-etl')
const SECOND_ROOT_KEY = key('root-b', 'root-b-etl')
const CHILD_KEY = key('ak-child', 'child-etl', {
  parent_id: 'ak-root', expires_at: '2027-01-01T00:00:00Z', daily_limit_cents: 2500,
})
const REVOKED_ROOT_KEY = key('ak-revoked', 'revoked-etl', {
  active: false, revoked_at: '2026-12-01T00:00:00Z',
})
// The other tenant: its rows must never mix with org-43's.
const OTHER_ROOT_KEY = { ...ROOT_KEY, id: 'ak-other-root', org_id: 'org-44', name: 'other-etl' }

// A live row carries no revoked_at; expires_at is relative to the real clock.
function delegation(id: string, grantorId: string, expiresInMillis: number, revoked = false): Row {
  return {
    id, org_id: 'org-43', grantor_type: 'admin', grantor_id: grantorId,
    subject_type: 'agent', subject_id: 'ak-root', permissions: ['analytics.read', 'audit.read'],
    expires_at: new Date(Date.now() + expiresInMillis).toISOString(),
    created_at: new Date(Date.now() - DAY_MS).toISOString(),
    ...(revoked ? { revoked_at: new Date(Date.now() - DAY_MS / 2).toISOString() } : {}),
  }
}

// org-43 holds `keysA`; org-44 always holds its own root key. The chain of
// org-43's root key holds `chainA`. `session` is the admin the org gate
// reads when it differs from the `viewer` /api/me reports.
function world(
  viewer: Row | null,
  keysA: Row[] = [ROOT_KEY, SECOND_ROOT_KEY, CHILD_KEY],
  chainA: Row[] | null = [],
  session?: Row | null,
): World {
  return {
    me: viewer,
    ...(session !== undefined ? { session } : {}),
    keys: { 'org-43': keysA, 'org-44': [OTHER_ROOT_KEY] },
    delegations: { 'org-43:ak-root': chainA },
  }
}

// Every agent-key route is gated on the org in the query (root alone passes
// without one), so every mutation below carries it — the key revoke included.
const LIST_A = '/api/agent-keys?org_id=org-43'
const LIST_B = '/api/agent-keys?org_id=org-44'
const CSRF_URL = '/auth/csrf'
const DELEGATE_URL = '/api/agent-keys/delegate?org_id=org-43'
const CREATE_URL = '/api/agent-keys'
const REVOKE_KEY_URL = '/api/agent-keys/ak-root/revoke?org_id=org-43'
// The stub mints its first child as ak-child-1 (harness mintChild).
const REVOKE_CHILD_URL = '/api/agent-keys/ak-child-1/revoke?org_id=org-43'
const BUDGET_URL = '/api/agent-keys/ak-root/budget'
const CHAIN_URL = '/api/agent-keys/ak-root/delegations?org_id=org-43'
const ISSUE_URL = '/api/agent-keys/ak-root/delegations?org_id=org-43'
const REVOKE_LIVE_7_URL = '/api/agent-keys/ak-root/delegations/dlg-live-7/revoke?org_id=org-43'

// ── Driving helpers ────────────────────────────────────────────────────────

type Harness = Record<string, (...args: unknown[]) => unknown>

// One control of the harness (it hangs them on globalThis).
function control<R>(page: Page, name: string, ...args: unknown[]): Promise<R> {
  const run = page.evaluate(([n, a]) => (globalThis as unknown as Harness)[n](...a), [name, args] as const)
  return run as Promise<R>
}

const switchOrg = (page: Page, org: string): Promise<void> => control(page, '__switchOrg', org)
const hold = (page: Page, route: string): Promise<void> => control(page, '__hold', route)
const release = (page: Page, route: string): Promise<void> => control(page, '__release', route)
const callsOf = (page: Page): Promise<Call[]> => control(page, '__calls')
const abortedUrls = (page: Page): Promise<string[]> => control(page, '__aborted')
const setCreateOpen = (page: Page, open: boolean): Promise<void> => control(page, '__setCreateOpen', open)
// The stub's stored state: the independent read of what a write really did.
const store = (page: Page): Promise<Store> => control(page, '__store')

async function start(page: Page, w: World): Promise<void> {
  await control(page, '__start', w)
  await page.locator('tbody tr').first().waitFor()
}

// Switch to org-44 and let its own loads be issued. Returns the call log's
// length once the new org's rows are on screen, so a test can assert that a
// later stale completion added nothing.
async function switchedToOrg44(page: Page): Promise<number> {
  await switchOrg(page, 'org-44')
  await row(page, 'other-etl').waitFor()
  await settle(page)
  return (await callsOf(page)).length
}

// Let React flush and the microtasks of a just-released reply run.
const settle = (page: Page): Promise<void> => page.evaluate(
  () => new Promise<void>(resolve => {
    requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(resolve, 0)))
  }),
)

// Wait until a held reply was finally sent, then let its completion run.
async function afterReply(page: Page, route: string): Promise<void> {
  await page.waitForFunction(
    (r: string) => (globalThis as unknown as { __finished: () => string[] }).__finished().includes(r),
    route,
    { timeout: 15_000 },
  )
  await settle(page)
}

// Wait until `count` requests reached the stub.
async function waitForCalls(page: Page, url: string, method: string, count: number): Promise<void> {
  await page.waitForFunction(
    ([u, m, n]) => (globalThis as unknown as { __calls: () => Call[] }).__calls()
      .filter(c => c.url === u && c.method === m).length >= n,
    [url, method, count] as const,
    { timeout: 15_000 },
  )
}

// Resolves once the confirm dialog either closed (the mutation succeeded)
// or shows its alert (the server refused it) — never on a timer.
function dialogSettled(page: Page): Promise<void> {
  return page.waitForFunction(
    () => document.querySelector('[role="dialog"]') === null
      || document.querySelector('[role="dialog"] [role="alert"]') !== null,
    undefined,
    { timeout: 15_000 },
  )
}

// A refusal the confirm dialog is showing; 0 after a success.
const refusalAlerts = (page: Page): Promise<number> => page.locator('[role="dialog"] [role="alert"]').count()

function mutations(calls: Call[], url: string): Call[] {
  return calls.filter(c => c.url === url && c.method === 'POST')
}

const csrfGets = (calls: Call[]): Call[] => calls.filter(c => c.url === CSRF_URL && c.method === 'GET')
// Every write that reached the stub on a route, whatever its verb.
const writesTo = (calls: Call[], url: string): Call[] => calls.filter(c => c.url === url && c.method !== 'GET')
// Every non-read that reached the stub, whatever its route or verb.
const writes = (calls: Call[]): Call[] => calls.filter(c => c.method !== 'GET')

function bodies(calls: Call[]): unknown[] {
  return calls.map(c => JSON.parse(c.body))
}

function row(page: Page, rowName: string) {
  return page.locator('tbody tr', { hasText: rowName })
}

// A key row's status cell: the glyph carries the state, the label names it.
const keyState = (page: Page, rowName: string): Promise<string> =>
  row(page, rowName).getByText(/^(● Active|○ Revoked)$/).innerText()

// The notice of a list a mutation changed while its reload failed.
const staleNotice = (page: Page) => page.locator('[role="status"]', { hasText: 'The change was saved' })

const retry = (page: Page): Promise<void> => staleNotice(page).getByRole('button', { name: 'Retry', exact: true }).click()

// The chain drawer: the only dialog carrying the "Delegations" list heading
// (the issue form shows the same eyebrow text, so text alone is ambiguous).
function chain(page: Page) {
  return page.locator('[role="dialog"]', { has: page.getByRole('heading', { name: 'Delegations', exact: true }) })
}

function issueForm(page: Page) {
  return page.locator('[role="dialog"]', { has: page.locator('legend') })
}

// The delegate form: the only dialog with the child-name field.
function delegateForm(page: Page) {
  return page.locator('[role="dialog"]', { has: page.getByLabel('Child key name', { exact: true }) })
}

// A high-risk confirmation (typed entity name): revoke key, remove limit,
// revoke delegation.
function confirmDialog(page: Page) {
  return page.locator('[role="dialog"]', { has: page.locator('#action-dialog-name') })
}

function dialogCount(page: Page): Promise<number> {
  return page.locator('[role="dialog"]').count()
}

// Every one-time secret on screen, whatever its flow.
function secrets(page: Page) {
  return page.locator('code', { hasText: /^yag_/ })
}

async function openRowAction(page: Page, rowName: string, action: string): Promise<void> {
  await row(page, rowName).locator('button[aria-haspopup="menu"]').click()
  await page.getByRole('menuitem', { name: action, exact: true }).click()
}

async function openChain(page: Page): Promise<void> {
  await openRowAction(page, 'root-etl', 'Delegations')
  await chain(page).waitFor()
}

async function menuItemDisabled(page: Page, rowName: string, action: string): Promise<boolean> {
  await row(page, rowName).locator('button[aria-haspopup="menu"]').click()
  const item = page.getByRole('menuitem', { name: action, exact: true })
  await item.waitFor()
  const disabled = await item.isDisabled()
  await page.keyboard.press('Escape')
  await item.waitFor({ state: 'detached' })
  return disabled
}

const childName = (page: Page) => page.getByLabel('Child key name', { exact: true })
const submitDelegate = (page: Page): Promise<void> => page.getByRole('button', { name: 'Delegate child key', exact: true }).click()

// The high-risk dialogs confirm on the typed entity name; `label` is the
// dialog's own confirm button.
async function confirmTyped(page: Page, entity: string, label = 'Revoke'): Promise<void> {
  await page.fill('#action-dialog-name', entity)
  await confirmDialog(page).getByRole('button', { name: label, exact: true }).click()
}

async function openDelegateForm(page: Page, rowName: string, name: string): Promise<void> {
  await openRowAction(page, rowName, 'Delegate child key')
  await childName(page).fill(name)
}

function chainRow(page: Page, delegationId: string) {
  return chain(page).locator('li', { hasText: delegationId })
}

async function rowState(page: Page, delegationId: string): Promise<string> {
  return chainRow(page, delegationId).getByText(/^(Active|Revoked|Expired)$/).innerText()
}

function revokeButton(page: Page, delegationId: string) {
  return chainRow(page, delegationId).getByRole('button', { name: 'Revoke', exact: true })
}

// ── Tests: the delegation flows ────────────────────────────────────────────

test('row actions preview the server delegate rule: only an active root key can delegate', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY, CHILD_KEY, REVOKED_ROOT_KEY]))
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Delegate child key'), false)
    assert.equal(await menuItemDisabled(page, 'child-etl', 'Delegate child key'), true, 'a child cannot delegate further')
    assert.equal(await menuItemDisabled(page, 'revoked-etl', 'Delegate child key'), true, 'a revoked parent is refused')
    assert.equal(await menuItemDisabled(page, 'child-etl', 'Delegations'), false, 'the chain of any key stays readable')
  })
  await withPage(async page => {
    // A stale /api/me: the role was raised after it was fetched, so the gate
    // (which reads the session) serves the list while the panel still
    // previews the reported role — every management action stays disabled.
    await start(page, world(me('reader-1', READER_PERMS), [ROOT_KEY], [], me('reader-1', ORG_ADMIN_PERMS)))
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Delegate child key'), true, 'no agent_keys.manage, no delegation')
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Delegations'), true)
  })
})

test('delegating a child key sends the exact wire body once and shows the secret above the table', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY]))
    // Negative control: abandoning the form sends nothing.
    await openRowAction(page, 'root-etl', 'Delegate child key')
    await page.keyboard.press('Escape')
    await page.locator('[role="dialog"]').waitFor({ state: 'detached' })
    assert.equal(mutations(await callsOf(page), DELEGATE_URL).length, 0)

    await openDelegateForm(page, 'root-etl', '  review-runner ')
    // 45 days is inside the child-key bound (90) but outside the 30-day
    // principal-delegation bound: the form must not borrow the smaller one.
    await page.getByLabel('Valid for', { exact: true }).fill('45')
    await page.getByLabel('Daily limit').fill('25.50')
    await page.getByLabel('MCP grants').fill('search, web')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), DELEGATE_URL)), [{
      parent_agent: 'ak-root', name: 'review-runner', ttl: 45 * 86400, budget_caps: 2550,
      mcp_grants: ['search', 'web'], org_id: 'org-43',
    }])
    assert.equal(await page.getByText('yag_child_secret_1').count(), 1, 'the secret is shown once')
    assert.equal(await dialogCount(page), 0, 'the drawer handed over to the banner')
    await row(page, 'review-runner').waitFor()
    assert.equal((await callsOf(page)).filter(c => c.url === LIST_A).length, 2, 'the list reloaded')
    const secretFirst = await page.evaluate(() => {
      const secret = [...document.querySelectorAll('code')].find(el => el.textContent === 'yag_child_secret_1')
      const table = document.querySelector('table')
      return !!secret && !!table && (secret.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0
    })
    assert.equal(secretFirst, true, 'the one-time secret renders before the table, not under it')
  })
})

test('a non-root org admin can delegate: the mutation names its org in the query, so the org gate admits it', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY]))
    await openDelegateForm(page, 'root-etl', 'ci-runner')
    await page.getByLabel('Valid for', { exact: true }).fill('7')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), DELEGATE_URL)), [{
      parent_agent: 'ak-root', name: 'ci-runner', ttl: 7 * 86400, mcp_grants: [], org_id: 'org-43',
    }])
    assert.equal(
      (await callsOf(page)).filter(c => c.url === '/api/agent-keys/delegate').length,
      0,
      'no query-less delegate reached the gate',
    )
  })
})

test('the chain drawer lists the key\'s delegations and offers Revoke only where the server allows it', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], [
      delegation('dlg-live-7', 'user-7', 7 * DAY_MS), delegation('dlg-live-8', 'user-8', 7 * DAY_MS),
      delegation('dlg-revoked', 'user-7', 7 * DAY_MS, true), delegation('dlg-expired', 'user-7', -DAY_MS),
    ]))
    await openChain(page)
    assert.equal((await callsOf(page)).filter(c => c.url === CHAIN_URL && c.method === 'GET').length, 1)
    // The rows render when the chain read lands — wait for one before counting.
    await chainRow(page, 'dlg-expired').waitFor()
    assert.equal(await chain(page).locator('li').count(), 4)
    assert.equal(await rowState(page, 'dlg-live-7'), 'Active')
    assert.equal(await rowState(page, 'dlg-live-8'), 'Active')
    assert.equal(await rowState(page, 'dlg-revoked'), 'Revoked')
    assert.equal(await rowState(page, 'dlg-expired'), 'Expired')
    assert.equal(await revokeButton(page, 'dlg-live-7').isDisabled(), false, 'the grantor may revoke')
    assert.equal(await revokeButton(page, 'dlg-live-8').isDisabled(), true, 'another admin is refused (grantor or root only)')
    assert.equal(await revokeButton(page, 'dlg-revoked').isDisabled(), true)
    assert.equal(await revokeButton(page, 'dlg-expired').isDisabled(), true)
  })
})

test('Escape in the issue form returns to the chain; only a second Escape closes the flow', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY]))
    await openChain(page)
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await issueForm(page).waitFor()
    assert.equal(await dialogCount(page), 1, 'the form replaces the drawer — never two stacked overlays')
    await page.keyboard.press('Escape')
    await chain(page).waitFor()
    assert.equal(await dialogCount(page), 1)
    assert.equal((await callsOf(page)).filter(c => c.method === 'POST').length, 0, 'canceling sends nothing')
    await page.keyboard.press('Escape')
    await chain(page).waitFor({ state: 'detached' })
    assert.equal(await dialogCount(page), 0, 'Escape on the chain closes the flow')
  })
})

test('the revoke dialog replaces the chain, cancels back to it on Escape, and revokes only on a typed confirmation', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], [delegation('dlg-live-7', 'user-7', 7 * DAY_MS)]))
    await openChain(page)
    await revokeButton(page, 'dlg-live-7').click()
    await confirmDialog(page).waitFor()
    assert.match(await confirmDialog(page).innerText(), /another matching grant may still authorize the subject/)
    assert.equal(await dialogCount(page), 1)
    assert.equal(await chain(page).count(), 0, 'the confirm dialog replaces the drawer')
    await page.keyboard.press('Escape')
    await chain(page).waitFor()
    assert.equal(await dialogCount(page), 1, 'Escape cancels the dialog only — the chain stays open')
    assert.equal(mutations(await callsOf(page), REVOKE_LIVE_7_URL).length, 0, 'canceling sends nothing')

    await revokeButton(page, 'dlg-live-7').click()
    await page.fill('#action-dialog-name', 'wrong-name')
    assert.equal(
      await confirmDialog(page).getByRole('button', { name: 'Revoke', exact: true }).isDisabled(),
      true,
      'a mistyped entity keeps the revoke blocked',
    )
    await page.fill('#action-dialog-name', 'root-etl')
    await confirmDialog(page).getByRole('button', { name: 'Revoke', exact: true }).click()
    await chain(page).waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), REVOKE_LIVE_7_URL)), [{}], 'the revoke carries no body')
    await chainRow(page, 'dlg-live-7').getByText('Revoked', { exact: true }).waitFor()
    assert.equal(await revokeButton(page, 'dlg-live-7').isDisabled(), true, 'a revoked delegation cannot be revoked again')
  })
})

test('the issue form offers only what the viewer holds and refuses an empty selection without a request', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY]))
    await openChain(page)
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await issueForm(page).waitFor()
    assert.equal(
      await page.getByRole('checkbox', { name: 'Request payloads (read)' }).isDisabled(),
      true,
      'org_admin does not hold payload reads — the server would refuse it',
    )
    assert.equal(await page.getByRole('checkbox', { name: 'Audit (read)' }).isDisabled(), false)
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await page.getByRole('alert').waitFor()
    assert.match(await page.getByRole('alert').innerText(), /Select at least one permission/)
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 0, 'an empty selection never reaches the server')

    await page.getByRole('checkbox', { name: 'Analytics (read)' }).check()
    await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
    // A wrapping <label> around a <select> folds the selected option into the
    // accessible name, so the subject selector is matched by substring.
    await page.getByLabel('Subject type').selectOption('ci')
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await chain(page).waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), ISSUE_URL)), [{
      org_id: 'org-43', permissions: ['analytics.read', 'audit.read'], ttl_seconds: 7 * 86400, subject_type: 'ci',
    }])
    await chainRow(page, 'dlg-new').waitFor()
  })
})

test('the platform root may delegate every permission and revoke any delegation', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY], [delegation('dlg-live-8', 'user-8', 7 * DAY_MS)]))
    await openChain(page)
    assert.equal(await revokeButton(page, 'dlg-live-8').isDisabled(), false, 'root revokes any delegation')
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await issueForm(page).waitFor()
    assert.equal(await page.getByRole('checkbox', { name: 'Request payloads (read)' }).isDisabled(), false)
  })
})

test('a revoked key cannot receive a new delegation (the server answers 409)', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [REVOKED_ROOT_KEY]))
    await openRowAction(page, 'revoked-etl', 'Delegations')
    await chain(page).waitFor()
    assert.equal(
      await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(),
      true,
    )
  })
})

test('a failed chain load reports the error and never reads as "no delegations"', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], null))
    await openRowAction(page, 'root-etl', 'Delegations')
    await chain(page).waitFor()
    await chain(page).getByText('internal server error').waitFor()
    assert.equal(await chain(page).getByText('No delegations for this key yet.').count(), 0)
  })
})

// ── Tests: TTL in seconds (the server's unit) ──────────────────────────────

const ttlAmount = (page: Page) => page.getByLabel('Valid for', { exact: true })
const ttlUnit = (page: Page) => page.getByRole('combobox', { name: 'Unit', exact: true })

test('a sub-day TTL reaches the wire as seconds: one hour is ttl 3600, thirty minutes 1800', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY, SECOND_ROOT_KEY]))
    // The units are the closed set, labelled from the bundle.
    await openDelegateForm(page, 'root-etl', 'hourly-runner')
    assert.deepEqual(await ttlUnit(page).locator('option').allTextContents(), ['minutes', 'hours', 'days'])
    assert.equal(await ttlUnit(page).inputValue(), 'days', 'the default unit is still days')
    await ttlAmount(page).fill('1')
    await ttlUnit(page).selectOption('hours')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), DELEGATE_URL)), [{
      parent_agent: 'ak-root', name: 'hourly-runner', ttl: 3600, mcp_grants: [], org_id: 'org-43',
    }], 'the server\'s own happy-path TTL (agentkeys_test.go: "ttl":3600) is reachable from the form')

    await openDelegateForm(page, 'root-b-etl', 'brief-runner')
    await ttlAmount(page).fill('30')
    await ttlUnit(page).selectOption('minutes')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_2').waitFor()
    const sent = bodies(mutations(await callsOf(page), DELEGATE_URL)) as Array<Record<string, unknown>>
    assert.equal(sent.length, 2, 'one request per issuance')
    assert.deepEqual(sent.map(body => body.ttl), [3600, 1800])

    // The issue form takes the same field: one hour of a read permission.
    await openChain(page)
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await issueForm(page).waitFor()
    await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
    await ttlAmount(page).fill('1')
    await ttlUnit(page).selectOption('hours')
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await chain(page).waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), ISSUE_URL)), [{
      org_id: 'org-43', permissions: ['audit.read'], ttl_seconds: 3600, subject_type: 'agent',
    }])
  })
})

test('a TTL beyond its bound is stopped at the field in every unit — nothing is written', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY]))
    await openDelegateForm(page, 'root-etl', 'too-long')
    // The server's bound is maxTTLSeconds = 90 * 24 * 3600 (agentkeys.go),
    // expressed in each unit's step.
    const bounds: Record<string, string> = { days: '90', hours: '2160', minutes: '129600' }
    for (const [unit, max] of Object.entries(bounds)) {
      await ttlUnit(page).selectOption(unit)
      assert.equal(await ttlAmount(page).getAttribute('max'), max, `the ${unit} field caps at the server bound`)
      await ttlAmount(page).fill(String(Number(max) + 1))
      await submitDelegate(page)
      await settle(page)
      assert.equal(
        await ttlAmount(page).evaluate(el => (el as HTMLInputElement).validity.rangeOverflow),
        true,
        `${Number(max) + 1} ${unit} is over the field's bound`,
      )
      assert.equal(mutations(await callsOf(page), DELEGATE_URL).length, 0, `${Number(max) + 1} ${unit} never reached the wire`)
      assert.equal(await dialogCount(page), 1, 'the drawer stays open')
    }
    // The control: the exact bound in the last unit is a valid request.
    await ttlAmount(page).fill(bounds.minutes)
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    const [sent] = bodies(mutations(await callsOf(page), DELEGATE_URL)) as Array<Record<string, unknown>>
    assert.equal(sent.ttl, 90 * 86400, '129600 minutes is exactly 90 days')
  })
})

// ── Tests: no write for an invalid budget ──────────────────────────────────

test('an overflowing or invalid budget is stopped at the field — an alert names it and nothing is written', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY]))
    await openDelegateForm(page, 'root-etl', 'overflow-child')
    const budget = page.getByLabel('Daily limit')
    // 1e307 and 1e15 are finite and positive: without the exact-integer rule
    // the first would overflow to Infinity (JSON null = no cap) and the
    // second would lose its exactness on the wire.
    for (const bad of ['1e307', '1e15', 'Infinity', 'NaN', '-5', '0', '0.005', '25.505', '1e2', 'abc']) {
      await budget.fill(bad)
      await submitDelegate(page)
      await settle(page)
      assert.equal(mutations(await callsOf(page), DELEGATE_URL).length, 0, `budget "${bad}" never reached the wire`)
      assert.match(await page.getByRole('alert').innerText(), /Budget must be a positive amount/, `budget "${bad}"`)
      assert.equal(await childName(page).inputValue(), 'overflow-child', 'a rejection keeps the fields intact')
    }
    // The control: the same form with a valid budget writes exactly the cents.
    await budget.fill('25.50')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    assert.deepEqual(bodies(mutations(await callsOf(page), DELEGATE_URL)), [{
      parent_agent: 'ak-root', name: 'overflow-child', ttl: 30 * 86400, budget_caps: 2550,
      mcp_grants: [], org_id: 'org-43',
    }])
  })
})

// ── Tests: org isolation ───────────────────────────────────────────────────
// The stub answers a held request even after its signal was aborted — worse
// than a real network — so a completion must be discarded by the client alone.

test('an org switch never shows the previous org\'s rows — not while the new list loads, not when it fails', async () => {
  await withPage(async page => {
    await start(page, world(ROOT))
    await hold(page, 'keys:org-44')
    await switchOrg(page, 'org-44')
    // The new org's read is on its way (and held): the previous org's rows
    // must already be gone — before anything of the new org has arrived.
    await waitForCalls(page, LIST_B, 'GET', 1)
    assert.equal(await page.getByText('root-etl', { exact: true }).count(), 0, 'the previous org\'s rows left at once')
    assert.equal(await page.locator('tbody tr').count(), 0, 'no row is on screen while the new org loads')
    assert.equal(await dialogCount(page), 0)
    await page.getByText('Fetching records for the applied scope…').waitFor()
    await release(page, 'keys:org-44')
    await row(page, 'other-etl').waitFor()
    assert.equal(await page.getByText('root-etl', { exact: true }).count(), 0)
    assert.equal(await page.locator('tbody tr').count(), 1, 'only the new org\'s rows')
  })
  await withPage(async page => {
    await start(page, { ...world(ROOT), failKeys: ['org-44'] })
    await switchOrg(page, 'org-44')
    await page.getByText('internal server error').waitFor()
    assert.equal(await page.locator('tbody tr').count(), 0, 'a failed load never falls back to the previous org\'s rows')
    assert.equal(await page.getByText('root-etl', { exact: true }).count(), 0)
  })
})

test('an org switch aborts the previous org\'s in-flight read at the wire, and its late answer still never lands', async () => {
  await withPage(async page => {
    await hold(page, 'keys:org-43')
    await control(page, '__start', world(ROOT))
    await page.getByText('Fetching records for the applied scope…').waitFor()
    await switchOrg(page, 'org-44')
    await row(page, 'other-etl').waitFor()
    assert.equal((await abortedUrls(page)).includes(LIST_A), true, 'the previous org\'s list read was aborted')
    await release(page, 'keys:org-43')
    await afterReply(page, 'keys:org-43')
    assert.equal(await row(page, 'root-etl').count(), 0, 'the late answer of the previous org never lands')
    assert.equal(await page.locator('tbody tr').count(), 1, 'the current org\'s rows are untouched')
  })
})

test('a delegate that was in flight when the org switched completes into nothing: no secret, no request, no dialog', async () => {
  await withPage(async page => {
    await start(page, world(ROOT))
    await hold(page, 'delegate')
    await openDelegateForm(page, 'root-etl', 'late-child')
    await submitDelegate(page)
    await waitForCalls(page, DELEGATE_URL, 'POST', 1)
    const before = await switchedToOrg44(page)
    assert.equal(await dialogCount(page), 0, 'the previous org\'s drawer is gone')
    await release(page, 'delegate')
    await afterReply(page, 'delegate')
    assert.equal((await callsOf(page)).length, before, 'the stale completion requested nothing — no refresh of either org')
    assert.equal(await secrets(page).count(), 0, 'the previous org\'s secret is never shown')
    assert.equal(await dialogCount(page), 0)
    assert.equal(await page.locator('tbody tr').count(), 1, 'the current org\'s rows are untouched')
  })
})

test('a revoke dialog of the previous org does not survive the switch; a revoke confirmed before it completes into nothing', async () => {
  await withPage(async page => {
    await start(page, world(ROOT))
    await openRowAction(page, 'root-etl', 'Revoke')
    await confirmDialog(page).waitFor()
    await switchOrg(page, 'org-44')
    await row(page, 'other-etl').waitFor()
    assert.equal(await dialogCount(page), 0, 'the previous org\'s confirm dialog is gone')
    assert.equal(mutations(await callsOf(page), REVOKE_KEY_URL).length, 0, 'nothing was revoked')
  })
  await withPage(async page => {
    await start(page, world(ROOT))
    await hold(page, 'revoke-key')
    await openRowAction(page, 'root-etl', 'Revoke')
    await page.fill('#action-dialog-name', 'root-etl')
    await confirmDialog(page).getByRole('button', { name: 'Revoke', exact: true }).click()
    await waitForCalls(page, REVOKE_KEY_URL, 'POST', 1)
    const before = await switchedToOrg44(page)
    assert.equal(await dialogCount(page), 0)
    await release(page, 'revoke-key')
    await afterReply(page, 'revoke-key')
    assert.equal((await callsOf(page)).length, before, 'the stale completion requested nothing')
    assert.equal(await dialogCount(page), 0)
  })
})

test('the chain view and its issue form do not survive an org switch; an issue in flight completes into nothing', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY], [delegation('dlg-live-7', 'root-1', 7 * DAY_MS)]))
    await openChain(page)
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await issueForm(page).waitFor()
    await switchOrg(page, 'org-44')
    await row(page, 'other-etl').waitFor()
    assert.equal(await dialogCount(page), 0, 'the previous org\'s chain and form are gone')
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 0)
  })
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY]))
    await openChain(page)
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await issueForm(page).waitFor()
    await hold(page, 'issue')
    await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await waitForCalls(page, ISSUE_URL, 'POST', 1)
    const before = await switchedToOrg44(page)
    assert.equal(await dialogCount(page), 0)
    await release(page, 'issue')
    await afterReply(page, 'issue')
    assert.equal((await callsOf(page)).length, before, 'the stale completion requested nothing')
    assert.equal(await dialogCount(page), 0)
  })
})

test('a one-time secret of the previous org never renders under the next org — delegated or created', async () => {
  await withPage(async page => {
    await start(page, world(ROOT))
    await openDelegateForm(page, 'root-etl', 'child-one')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    await switchOrg(page, 'org-44')
    await row(page, 'other-etl').waitFor()
    assert.equal(await secrets(page).count(), 0, 'the previous org\'s secret left the screen with its tree')
  })
  await withPage(async page => {
    await start(page, world(ROOT))
    await setCreateOpen(page, true)
    await page.getByLabel('Agent name', { exact: true }).fill('late-create')
    await hold(page, 'create')
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await waitForCalls(page, CREATE_URL, 'POST', 1)
    // Save closes the drawer at once (KeysPage's closeCreate); the create runs on.
    assert.equal(await dialogCount(page), 0, 'no create drawer was left open')
    const before = await switchedToOrg44(page)
    await release(page, 'create')
    await afterReply(page, 'create')
    assert.equal((await callsOf(page)).length, before, 'the stale completion requested nothing')
    assert.equal(await secrets(page).count(), 0, 'the created key\'s secret is never shown under the next org')
  })
})

test('an unsubmitted create drawer survives a switch empty: KeysPage keeps the open intent, the previous org\'s typed name does not', async () => {
  await withPage(async page => {
    await start(page, world(ROOT))
    await setCreateOpen(page, true)
    await page.getByLabel('Agent name', { exact: true }).fill('not-submitted')
    assert.equal(writes(await callsOf(page)).length, 0)
    await switchedToOrg44(page)
    assert.equal(await dialogCount(page), 1, 'KeysPage still owns the open create intent')
    assert.equal(
      await page.getByLabel('Agent name', { exact: true }).inputValue(),
      '',
      'the new org\'s drawer carries none of the typed state',
    )
  })
})

// ── Tests: the one-time secret is the panel's, not a flow's ────────────────

test('the issued secret is the panel\'s banner: a new flow opens under it, a new issuance replaces it, Dismiss only dismisses', async () => {
  await withPage(async page => {
    await start(page, world(ROOT))
    await openDelegateForm(page, 'root-etl', 'first-child')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_1').waitFor()
    assert.equal(await page.getByText('Delegated child key — copy it now').count(), 1)
    assert.equal(await dialogCount(page), 0, 'the drawer closed: the banner is not a drawer and holds nothing open')

    // A new flow opens under the undismissed secret and starts clean.
    await openRowAction(page, 'root-b-etl', 'Delegate child key')
    await delegateForm(page).waitFor()
    assert.equal(await childName(page).inputValue(), '', 'a fresh form, not the previous flow\'s state')
    assert.equal(await secrets(page).count(), 1, 'the uncopied secret is not dropped by the new flow')
    await childName(page).fill('second-child')
    await submitDelegate(page)
    await page.getByText('yag_child_secret_2').waitFor()
    assert.equal(await page.getByText('yag_child_secret_1').count(), 0, 'a new issuance replaces the previous secret')
    assert.equal(await secrets(page).count(), 1, 'exactly one secret is on screen')
    assert.equal(await dialogCount(page), 0)

    // Dismiss removes the banner and nothing else — not even a flow that is
    // open at that moment. (The drawer overlays the banner, so the click is
    // dispatched on the button itself.)
    await openRowAction(page, 'root-etl', 'Delegate child key')
    await delegateForm(page).waitFor()
    await childName(page).fill('kept-open')
    const before = (await callsOf(page)).length
    await page.getByRole('button', { name: 'Dismiss', exact: true }).dispatchEvent('click')
    await secrets(page).waitFor({ state: 'detached' })
    assert.equal((await callsOf(page)).length, before, 'dismissing requests nothing')
    assert.equal(await dialogCount(page), 1, 'dismissing closes no open flow')
    assert.equal(await childName(page).inputValue(), 'kept-open', 'the open form keeps its fields')
    await page.keyboard.press('Escape')
    await delegateForm(page).waitFor({ state: 'detached' })
    assert.equal(await secrets(page).count(), 0, 'a closed flow brings no secret back')

    // The banner never blocks the table: the chain still opens, and a
    // created key takes the same banner slot.
    await openChain(page)
    await page.keyboard.press('Escape')
    await chain(page).waitFor({ state: 'detached' })
    await setCreateOpen(page, true)
    await page.getByLabel('Agent name', { exact: true }).fill('created-later')
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await page.getByText('yag_created_secret_once').waitFor()
    assert.equal(await secrets(page).count(), 1)
    assert.equal(await page.getByText('New agent key — copy it now').count(), 1)
  })
})

// ── Mutation openings (shared by the CSRF and the stale-list cases) ──────

// Each opening drives one mutation of the panel up to its request and names
// the route that request takes.
type MutationDrive = (page: Page) => Promise<string>

async function openCreate(page: Page): Promise<void> {
  await setCreateOpen(page, true)
  await page.getByLabel('Agent name', { exact: true }).fill('never-created')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
}

const driveDelegate: MutationDrive = async page => {
  await openDelegateForm(page, 'root-etl', 'never-sent')
  await submitDelegate(page)
  return DELEGATE_URL
}

const driveRevokeKey: MutationDrive = async page => {
  await openRowAction(page, 'root-etl', 'Revoke')
  await confirmTyped(page, 'root-etl')
  return REVOKE_KEY_URL
}

const driveIssue: MutationDrive = async page => {
  await openChain(page)
  await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
  await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
  await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
  return ISSUE_URL
}

const driveCreate: MutationDrive = async page => {
  await openCreate(page)
  return CREATE_URL
}

const driveSetBudget: MutationDrive = async page => {
  await openRowAction(page, 'root-etl', 'Edit limit')
  await page.fill('#action-dialog-input', '5')
  await page.locator('[role="dialog"] button.btn-primary').click()
  return BUDGET_URL
}

const driveRemoveBudget: MutationDrive = async page => {
  await openRowAction(page, 'root-etl', 'Remove')
  await confirmTyped(page, 'root-etl', 'Remove')
  return BUDGET_URL
}

const driveRevokeDelegation: MutationDrive = async page => {
  await openChain(page)
  await revokeButton(page, 'dlg-live-7').click()
  await confirmTyped(page, 'root-etl')
  return REVOKE_LIVE_7_URL
}

interface MutationCase {
  name: string
  drive: MutationDrive
  /** A stored daily limit, so the row offers its removal. */
  budgets?: Record<string, number>
}

const DELEGATE_CASE: MutationCase = { name: 'delegate child key', drive: driveDelegate }
const REVOKE_KEY_CASE: MutationCase = { name: 'revoke key', drive: driveRevokeKey }
const MUTATIONS: MutationCase[] = [
  DELEGATE_CASE,
  { name: 'create key', drive: driveCreate },
  REVOKE_KEY_CASE,
  { name: 'set the daily limit', drive: driveSetBudget },
  { name: 'remove the daily limit', drive: driveRemoveBudget, budgets: { 'ak-root': 2500 } },
  { name: 'issue a delegation', drive: driveIssue },
  { name: 'revoke a delegation', drive: driveRevokeDelegation },
]

// ── Tests: no request leaves with the previous org ────────────────────────

// The transport loads a CSRF token before any write and replays a write the
// server rejected under a stale token. Both are dispatch points a caller
// that left with its org must never reach.

for (const { name, drive, budgets } of MUTATIONS) {
  test(`"${name}" waiting on a held CSRF exchange dispatches nothing once the org switched`, async () => {
    await withPage(async page => {
      const w = world(ROOT, [ROOT_KEY], [delegation('dlg-live-7', 'root-1', 7 * DAY_MS)])
      await start(page, budgets ? { ...w, budgets } : w)
      await hold(page, 'csrf')
      const route = await drive(page)
      await waitForCalls(page, CSRF_URL, 'GET', 1)
      const storedBefore = await store(page)
      await switchedToOrg44(page)
      await release(page, 'csrf')
      await afterReply(page, 'csrf')
      const calls = await callsOf(page)
      assert.equal(writesTo(calls, route).length, 0, 'the write was not dispatched for the previous org')
      assert.equal(writes(calls).length, 0, 'no write at all left the page')
      assert.equal(csrfGets(calls).length, 1, 'and no further token was loaded')
      assert.deepEqual(await store(page), storedBefore, 'nothing was written: the stored state is exactly as it was')
      assert.equal(await secrets(page).count(), 0)
      assert.equal(await dialogCount(page), 0, 'no dialog of the previous org survives')
    })
  })
}

for (const { name, drive } of [DELEGATE_CASE, REVOKE_KEY_CASE]) {
  test(`"${name}": a CSRF rejection landing after the org switch is not replayed — no token reload, no second write`, async () => {
    await withPage(async page => {
      await start(page, world(ROOT, [ROOT_KEY]))
      await control(page, '__staleCsrf')
      await hold(page, 'csrf-reject')
      const route = await drive(page)
      await waitForCalls(page, route, 'POST', 1)
      const storedBefore = await store(page)
      await switchedToOrg44(page)
      const callCount = (await callsOf(page)).length
      await release(page, 'csrf-reject')
      await afterReply(page, 'csrf-reject')
      const calls = await callsOf(page)
      assert.equal(calls.length, callCount, 'the departed caller\'s late rejection started nothing')
      assert.equal(csrfGets(calls).length, 1, 'no token was loaded after the abort')
      assert.deepEqual(await store(page), storedBefore, 'the rejected write stored nothing, and neither did a replay')
      assert.equal(await secrets(page).count(), 0)
      assert.equal(await dialogCount(page), 0)
    })
  })
}

test('control: in the active org the same CSRF rejection is replayed once, with the reloaded token', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY]))
    await control(page, '__staleCsrf')
    await hold(page, 'csrf-reject')
    await openDelegateForm(page, 'root-etl', 'replayed')
    await submitDelegate(page)
    await waitForCalls(page, DELEGATE_URL, 'POST', 1)
    await release(page, 'csrf-reject')
    await page.getByText('yag_child_secret_1').waitFor()
    const sent = mutations(await callsOf(page), DELEGATE_URL)
    assert.equal(sent.length, 2, 'the rejected write was replayed exactly once')
    assert.deepEqual(sent.map(c => c.headers['x-csrf-token']), ['tok-harness-1', 'tok-harness-2'], 'the replay carried the reloaded token')
    assert.deepEqual(bodies(sent.slice(1)), bodies(sent.slice(0, 1)), 'the replay is the same write')
    assert.equal(csrfGets(await callsOf(page)).length, 2)
    assert.equal((await store(page)).issued, 1, 'one child was minted, not two')
    await row(page, 'replayed').waitFor()
  })
})

// ── Tests: the org-scoped key revoke ──────────────────────────────────────

test('a limited org admin revokes the child key it delegated: the revoke names its org, keeps the reason, and the key reads back revoked', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY]))
    await openDelegateForm(page, 'root-etl', 'short-lived')
    await submitDelegate(page)
    await row(page, 'short-lived').waitFor()
    await openRowAction(page, 'short-lived', 'Revoke')
    await page.fill('#action-dialog-name', 'short-lived')
    await page.fill('#action-dialog-reason', 'offboarding')
    await confirmDialog(page).getByRole('button', { name: 'Revoke', exact: true }).click()
    await dialogSettled(page)
    assert.equal(await refusalAlerts(page), 0, 'the revoke was not refused: the gate saw its org')
    await row(page, 'short-lived').getByText(/^○ Revoked$/).waitFor()
    assert.equal(await keyState(page, 'short-lived'), '○ Revoked')

    const sent = mutations(await callsOf(page), REVOKE_CHILD_URL)
    assert.equal(sent.length, 1, 'the revoke fired once, with its org in the query')
    assert.deepEqual(bodies(sent), [{}], 'the revoke carries no body')
    assert.equal(sent[0].headers['x-audit-reason'], 'offboarding', 'the operator reason still travels')
    assert.equal(sent[0].headers['x-csrf-token'], 'tok-harness-1')
    assert.equal((await callsOf(page)).filter(c => c.url === '/api/agent-keys/ak-child-1/revoke').length, 0, 'no query-less revoke reached the gate')
    assert.equal(await menuItemDisabled(page, 'short-lived', 'Revoke'), true, 'a revoked key is not offered for revocation again')
    // The independent read: the stored row, not the rendered one.
    const child = (await store(page)).keys['org-43'].find(k => k.id === 'ak-child-1')
    assert.equal(child?.active, false, 'the stored key is inactive')
    assert.equal(typeof child?.revoked_at, 'string', 'and carries its revocation stamp')
  })
})

test('revoking against the wrong org changes nothing: 404 for a key outside the named org, 403 without a role there, 400 with no org', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY]))
    // user-7 holds agent_keys.manage on org-43 only; ak-other-root is org-44's.
    const refusals: Array<[string, number, string]> = [
      ['org-43', 404, 'not found'],
      ['org-44', 403, 'insufficient permission for this organization'],
      ['', 400, 'org target required'],
    ]
    for (const [orgId, status, error] of refusals) {
      const outcome = await control<Outcome>(page, '__revokeKey', 'ak-other-root', orgId)
      assert.deepEqual(outcome, { ok: false, status, error }, `org_id="${orgId}"`)
    }
    const other = (await store(page)).keys['org-44']
    assert.deepEqual(other.map(k => k.id), ['ak-other-root'], 'the other tenant\'s key is exactly as it was')
    assert.equal(other[0].active, true)
    assert.equal(Object.hasOwn(other[0], 'revoked_at'), false)
    assert.equal(writes(await callsOf(page)).length, 3, 'one request per refusal — none was replayed')
  })
})

// ── Tests: a parent key of another org is refused with no write ───────────

// The panel's own rows can never offer a foreign parent, so the real wrapper
// is driven from the page against the stateful stub, which applies the
// handler's order: resourceHidden (404, agentkeys.go) before the root-only
// "parent agent is not in this organization" (403, agentkeys_test.go
// TestCreateDelegatedAgentKey_ParentOtherOrg).
test('delegating under a parent key of another org is refused and mints nothing — 403 for root, 404 for an org admin', async () => {
  const expected: Array<[Row | null, number, string]> = [
    [ROOT, 403, 'parent agent is not in this organization'],
    [me('user-7', ORG_ADMIN_PERMS), 404, 'not found'],
  ]
  for (const [viewer, status, error] of expected) {
    await withPage(async page => {
      await start(page, world(viewer))
      const outcome = await control<Outcome>(page, '__delegate', 'ak-other-root', 'foreign-child')
      const after = await store(page)
      assert.equal(after.issued, 0, 'no child key was minted')
      assert.deepEqual(after.keys['org-43'].map(k => k.id), ['ak-root', 'root-b', 'ak-child'], 'the caller\'s own list is unchanged')
      assert.deepEqual(after.keys['org-44'].map(k => k.id), ['ak-other-root'], 'and so is the other org\'s')
      assert.deepEqual(outcome, { ok: false, status, error }, `is_root=${viewer === ROOT}: the refusal`)
      assert.equal(await secrets(page).count(), 0)
      assert.equal(writes(await callsOf(page)).length, 1, 'the refused write was not replayed')
    })
  }
})

// ── Tests: a mutation succeeded but its list reload failed ────────────────

// A failed refresh keeps the last verified rows (useScopedQuery refreshStale)
// instead of raising an error: the panel must say so and hold its actions.

test('a delegation revoke whose chain reload failed marks the chain outdated, pauses its actions, and recovers on Retry', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], [delegation('dlg-live-7', 'user-7', 7 * DAY_MS)]))
    await openChain(page)
    await chainRow(page, 'dlg-live-7').waitFor()
    await control(page, '__failChain')
    await revokeButton(page, 'dlg-live-7').click()
    await confirmTyped(page, 'root-etl')
    await staleNotice(page).waitFor()
    const stored = (await store(page)).delegations['org-43:ak-root']
    assert.equal(typeof stored?.find(d => d.id === 'dlg-live-7')?.revoked_at, 'string', 'the revoke itself landed')
    assert.equal(await rowState(page, 'dlg-live-7'), 'Active', 'the row shows its last verified state, under the notice')
    assert.equal(await revokeButton(page, 'dlg-live-7').isDisabled(), true, 'an unverified row is not actionable')
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), true)
    await retry(page)
    await staleNotice(page).waitFor({ state: 'detached' })
    assert.equal(await rowState(page, 'dlg-live-7'), 'Revoked')
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), false, 'the pause lifts with the reload')
  })
})

test('a delegation issue whose chain reload failed is announced, never reads as "no delegations", and recovers on Retry', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], []))
    await openChain(page)
    await chain(page).getByText('No delegations for this key yet.').waitFor()
    await control(page, '__failChain')
    await driveIssue(page)
    await staleNotice(page).waitFor()
    assert.equal((await store(page)).delegations['org-43:ak-root']?.length, 1, 'the grant exists in the store')
    assert.equal(await chain(page).getByText('No delegations for this key yet.').count(), 0, 'a grant that is not on screen never reads as an empty chain')
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), true, 'a second issue waits for the first to be verified')
    await retry(page)
    await chainRow(page, 'dlg-new').waitFor()
    assert.equal(await staleNotice(page).count(), 0)
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), false)
  })
})

test('a successful delegation issue stays paused until its held chain readback completes', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], []))
    await openChain(page)
    await hold(page, 'chain')
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await waitForCalls(page, '/api/agent-keys/ak-root/delegations?org_id=org-43', 'GET', 2)
    const issue = chain(page).getByRole('button', { name: 'Issue delegation', exact: true })
    assert.equal(await issue.isDisabled(), true, 'the old empty list is unverified during readback')
    assert.equal((await store(page)).delegations['org-43:ak-root']?.length, 1, 'the issue was persisted once')
    await release(page, 'chain')
    await afterReply(page, 'chain')
    await chainRow(page, 'dlg-new').waitFor()
    assert.equal(await issue.isDisabled(), false, 'a fresh list verifies the grant before another issue')
  })
})

test('reopening a chain whose first read fails leaves Issue disabled until Retry succeeds', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], []))
    await control(page, '__failChain', 2)
    await openChain(page)
    await chain(page).getByText('internal server error').waitFor()
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), true)
    await chain(page).getByRole('button', { name: 'Retry', exact: true }).click()
    await page.waitForFunction(
      () => (globalThis as unknown as { __finished: () => string[] }).__finished().filter(route => route === 'chain').length >= 2,
    )
    await settle(page)
    await chain(page).getByText('internal server error').waitFor()
    assert.equal(await staleNotice(page).count(), 0, 'a failed initial-list retry is not described as a saved mutation')
    assert.equal(await page.getByText('The change was saved').count(), 0)
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), true)
    assert.equal((await callsOf(page)).filter(call => call.url === CHAIN_URL && call.method === 'GET').length, 2, 'one Retry click sends exactly one read')
    await chain(page).getByRole('button', { name: 'Retry', exact: true }).click()
    await page.waitForFunction(
      () => (globalThis as unknown as { __finished: () => string[] }).__finished().filter(route => route === 'chain').length >= 3,
    )
    await chain(page).getByText('No delegations for this key yet.').waitFor()
    assert.equal((await callsOf(page)).filter(call => call.url === CHAIN_URL && call.method === 'GET').length, 3)
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), false)
  })
})

test('a saved issue stays unverified across a real close and reopen with a held failing chain read', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], []))
    await openChain(page)
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await chainRow(page, 'dlg-new').waitFor()
    assert.equal((await store(page)).delegations['org-43:ak-root']?.length, 1, 'the first issue was persisted')
    assert.equal(await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).isDisabled(), false, 'the successful readback verified the saved grant')
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 1)

    await chain(page).getByRole('button', { name: 'Close', exact: true }).click()
    await chain(page).waitFor({ state: 'detached' })
    await hold(page, 'chain')
    await control(page, '__failChain')
    await openChain(page)
    await waitForCalls(page, CHAIN_URL, 'GET', 3)
    const issue = chain(page).getByRole('button', { name: 'Issue delegation', exact: true })
    assert.equal(await issue.isDisabled(), true, 'the reopened chain has no verified snapshot while its GET is held')
    assert.equal((await store(page)).delegations['org-43:ak-root']?.length, 1, 'the held read did not undo the saved grant')

    await release(page, 'chain')
    await page.waitForFunction(
      () => (globalThis as unknown as { __finished: () => string[] }).__finished().filter(route => route === 'chain').length >= 3,
    )
    await chain(page).getByText('internal server error').waitFor()
    assert.equal(await issue.isDisabled(), true, 'the failed reopened read cannot authorize another issue')
    assert.equal(await chain(page).getByText('No delegations for this key yet.').count(), 0)
    assert.equal((await store(page)).delegations['org-43:ak-root']?.length, 1)
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 1, 'the single persisted issue is the only issue mutation')

    await chain(page).getByRole('button', { name: 'Retry', exact: true }).click()
    await page.waitForFunction(
      () => (globalThis as unknown as { __finished: () => string[] }).__finished().filter(route => route === 'chain').length >= 4,
    )
    await chainRow(page, 'dlg-new').waitFor()
    assert.equal(await issue.isDisabled(), false, 'only the verified retry lifts the issue guard')
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 1)
  })
})

test('a malformed 2xx post-write list keeps Issue disabled until a valid Retry verifies the saved grant', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], []))
    await openChain(page)
    await control(page, '__malformChain')
    await chain(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await page.getByRole('checkbox', { name: 'Audit (read)' }).check()
    await issueForm(page).getByRole('button', { name: 'Issue delegation', exact: true }).click()
    await staleNotice(page).waitFor()

    const issue = chain(page).getByRole('button', { name: 'Issue delegation', exact: true })
    assert.equal(await control<number>(page, '__malformedChainRemaining'), 0, 'the post-write read consumed the malformed 2xx response control')
    assert.equal((await store(page)).delegations['org-43:ak-root']?.length, 1, 'the write succeeded independently of its malformed readback')
    assert.equal(await issue.isDisabled(), true, 'a malformed 2xx body is not a verified empty list')
    assert.equal(await chain(page).getByText('No delegations for this key yet.').count(), 0)
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 1, 'malformed readback did not cause another issue write')

    await retry(page)
    await chainRow(page, 'dlg-new').waitFor()
    assert.equal(await staleNotice(page).count(), 0)
    assert.equal(await issue.isDisabled(), false, 'a valid readback verifies the grant')
    assert.equal(mutations(await callsOf(page), ISSUE_URL).length, 1, 'Retry performed a GET, never a second mutation')
  })
})

test('busy revoke confirmation survives Escape and Japanese audit reasons fail before dispatch with guidance', async () => {
  await withPage(async page => {
    await start(page, world(me('user-7', ORG_ADMIN_PERMS), [ROOT_KEY], [delegation('dlg-live-7', 'user-7', 7 * DAY_MS)]))
    await openChain(page)
    await revokeButton(page, 'dlg-live-7').click()
    await page.fill('#action-dialog-name', 'root-etl')
    await page.locator('#action-dialog-reason').fill('退職')
    await confirmDialog(page).getByRole('button', { name: 'Revoke', exact: true }).click()
    await confirmDialog(page).getByRole('alert').waitFor()
    assert.match(await confirmDialog(page).getByRole('alert').innerText(), /basic Latin letters/)
    assert.equal(writes(await callsOf(page)).length, 0, 'unsupported header text reaches no mutation')

    await page.locator('#action-dialog-reason').fill('offboarding')
    await hold(page, 'csrf')
    await page.fill('#action-dialog-name', 'root-etl')
    await confirmDialog(page).getByRole('button', { name: 'Revoke', exact: true }).click()
    await waitForCalls(page, CSRF_URL, 'GET', 1)
    await page.keyboard.press('Escape')
    assert.equal(await confirmDialog(page).count(), 1, 'busy confirmation remains visible after Escape')
    assert.equal(writes(await callsOf(page)).length, 0, 'no revoke is sent before CSRF completes')
    await release(page, 'csrf')
    await chainRow(page, 'dlg-live-7').getByText('Revoked', { exact: true }).waitFor()
    const revoke = writes(await callsOf(page)).find(call => call.url.includes('/delegations/dlg-live-7'))
    assert.equal(revoke?.headers['x-audit-reason'], 'offboarding')
    assert.equal((await store(page)).delegations['org-43:ak-root']?.[0].revoked_at != null, true)
  })
})

test('a key revoke whose list reload failed marks the list outdated, pauses its row actions, and recovers on Retry', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY, SECOND_ROOT_KEY]))
    await control(page, '__failList', 'org-43')
    await openRowAction(page, 'root-etl', 'Revoke')
    await confirmTyped(page, 'root-etl')
    await staleNotice(page).waitFor()
    assert.equal((await store(page)).keys['org-43'].find(k => k.id === 'ak-root')?.active, false, 'the revoke itself landed')
    assert.equal(await keyState(page, 'root-etl'), '● Active', 'the row shows its last verified state, under the notice')
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Revoke'), true)
    assert.equal(await menuItemDisabled(page, 'root-b-etl', 'Delegate child key'), true, 'no row action acts on an unverified list')
    await retry(page)
    await staleNotice(page).waitFor({ state: 'detached' })
    assert.equal(await keyState(page, 'root-etl'), '○ Revoked')
    assert.equal(await menuItemDisabled(page, 'root-b-etl', 'Delegate child key'), false, 'the pause lifts with the reload')
  })
})

test('a successful key revoke pauses every row mutation until its held list refresh lands', async () => {
  await withPage(async page => {
    const initial = world(ROOT, [ROOT_KEY, SECOND_ROOT_KEY])
    initial.budgets = { 'ak-root': 500 }
    await start(page, initial)
    await waitForCalls(page, BUDGET_URL, 'GET', 1)
    await settle(page)
    await hold(page, 'keys:org-43')
    await openRowAction(page, 'root-etl', 'Revoke')
    await confirmTyped(page, 'root-etl')
    await waitForCalls(page, LIST_A, 'GET', 2)
    assert.equal((await store(page)).keys['org-43'].find(k => k.id === 'ak-root')?.active, false, 'the revoke was accepted before the list reply')
    assert.equal(await keyState(page, 'root-etl'), '● Active', 'the held reply cannot update the last verified row')
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Edit limit'), true, 'budget mutation waits for key verification')
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Remove'), true, 'budget removal waits for key verification')
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Delegate child key'), true, 'delegation waits for key verification')
    assert.equal(await menuItemDisabled(page, 'root-etl', 'Revoke'), true, 'the stale active row cannot be revoked again')
    assert.equal(mutations(await callsOf(page), REVOKE_KEY_URL).length, 1, 'the held refresh has not caused another mutation')

    await release(page, 'keys:org-43')
    await row(page, 'root-etl').getByText(/^○ Revoked$/).waitFor()
    assert.equal(await keyState(page, 'root-etl'), '○ Revoked')
    assert.equal(await menuItemDisabled(page, 'root-b-etl', 'Delegate child key'), false, 'verification lifts the pause for another active row')
    assert.equal(mutations(await callsOf(page), REVOKE_KEY_URL).length, 1, 'the verified revoked row never restamps')
  })
})

test('a delegated child whose list reload failed is announced, not silently missing, and recovers on Retry', async () => {
  await withPage(async page => {
    await start(page, world(ROOT, [ROOT_KEY]))
    await control(page, '__failList', 'org-43')
    await openDelegateForm(page, 'root-etl', 'unlisted-child')
    await submitDelegate(page)
    await staleNotice(page).waitFor()
    assert.equal(await page.getByText('yag_child_secret_1').count(), 1, 'the secret was shown: the delegation itself succeeded')
    assert.equal((await store(page)).issued, 1)
    assert.equal(await row(page, 'unlisted-child').count(), 0, 'the new row is not on screen yet')
    await retry(page)
    await row(page, 'unlisted-child').waitFor()
    assert.equal(await staleNotice(page).count(), 0)
  })
})

test('a created key whose list reload failed is announced and never reads as "no agent keys" — the first row arrives on Retry', async () => {
  await withPage(async page => {
    // An org without keys: the empty text is true now and false after the create.
    await control(page, '__start', world(ROOT, []))
    await page.getByText('No agent keys for this organization yet.').waitFor()
    await control(page, '__failList', 'org-43')
    await setCreateOpen(page, true)
    await page.getByLabel('Agent name', { exact: true }).fill('first-key')
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await page.getByText('yag_created_secret_once').waitFor()
    await staleNotice(page).waitFor()
    assert.deepEqual((await store(page)).keys['org-43'].map(k => k.name), ['first-key'], 'the create itself landed')
    assert.equal(
      await page.getByText('No agent keys for this organization yet.').count(),
      0,
      'an unverified list never reads as an empty one',
    )
    assert.equal(await dialogCount(page), 0, 'the create drawer closed at Save')
    await retry(page)
    await row(page, 'first-key').waitFor()
    assert.equal(await staleNotice(page).count(), 0)
  })
})
