// Real AgentKeysPanel against a stateful fetch stub that answers the server's
// wire shapes per org; agentKeysDelegationFlows.test.ts bundles and injects it.

import { createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { AgentKeysPanel } from './AgentKeysPanel.tsx'
import { delegateAgentKey, revokeAgentKey } from '../../api/agentKeys.ts'
import { ApiError } from '../../api/transport.ts'
import '../../i18n/index.ts'

type Row = Record<string, unknown>

interface Call {
  url: string
  method: string
  body: string
  /** Request headers, spelled as the Headers API spells them (lowercase). */
  headers: Record<string, string>
}

interface WireCall extends Call {
  signal: AbortSignal | null | undefined
}

interface World {
  /** What GET /api/me reports to the panel. */
  me: Row | null
  /** The signed-in admin the org gate reads; defaults to `me`. Set apart only for a stale /api/me. */
  session?: Row | null
  /** Agent keys by org. */
  keys: Record<string, Row[]>
  /** Delegation rows by "<org>:<key id>"; null = the list answers 500. */
  delegations: Record<string, Row[] | null>
  /** Daily limits (cents) by key id; a key without one answers 404 on its budget read. */
  budgets?: Record<string, number>
  /** Orgs whose next key list read answers 500. */
  failKeys?: string[]
}

/** The stub's stored state, read back independently of the rendered tree. */
interface Store {
  keys: Record<string, Row[]>
  delegations: Record<string, Row[] | null>
  budgets: Record<string, number>
  /** Child keys minted so far: a refusal must leave it untouched. */
  issued: number
}

/** A settled result of a real client wrapper; a refusal keeps its status and the server's error text. */
type Outcome = { ok: true } | { ok: false; status: number; error: string }

interface Stub {
  me: Row | null
  /** The signed-in admin the gate reads (is_root, organizations). */
  session: Row | null
  keys: Record<string, Row[]>
  delegations: Record<string, Row[] | null>
  budgets: Record<string, number>
  /** Failures still owed to a key list read, by org: each answers 500 once. */
  failKeys: Record<string, number>
  /** Failures still owed to a chain read. */
  failChain: Record<string, number>
  /** Malformed successful chain responses still owed to reads. */
  malformedChain: number
  /** Writes the session answered as a stale CSRF token; the next token is "tok-harness-<n + 1>". */
  rejections: number
  /** The session's token was replaced: the next write is answered as a stale one. */
  csrfStale: boolean
  calls: WireCall[]
  /** Route → the promise its reply waits on. */
  gates: Record<string, Promise<void> | undefined>
  releases: Record<string, (() => void) | undefined>
  /** Routes whose held reply was finally sent. */
  finished: string[]
  issued: number
}

interface Ctx {
  url: URL
  method: string
  rawBody: string
  /** Path segments: ["api", "agent-keys", …]. */
  segments: string[]
  /** The segments after the resource: [id, sub, delegation id, tail]. */
  rest: string[]
  /** The ?org_id= query ('' when absent). */
  org: string
}

const g = globalThis as unknown as Record<string, unknown>
const s: Stub = {
  me: null, session: null, keys: {}, delegations: {}, budgets: {}, failKeys: {}, failChain: {}, rejections: 0, csrfStale: false,
  calls: [], gates: {}, releases: {}, finished: [], issued: 0, malformedChain: 0,
}

const reply = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

const noRoute = (path: string): Response => reply(404, { error: 'harness: no route ' + path })

// A held reply waits here; its request was recorded before, and its signal
// is ignored on purpose (a real fetch would reject).
async function waitFor(route: string): Promise<void> {
  await s.gates[route]
}

function finish(route: string): void {
  s.finished.push(route)
}

function contextOf(url: RequestInfo | URL, init?: RequestInit): Ctx {
  const parsed = new URL(String(url), 'http://harness')
  const segments = parsed.pathname.split('/').filter(Boolean)
  return {
    url: parsed,
    method: init?.method ?? 'GET',
    rawBody: typeof init?.body === 'string' ? init.body : '',
    segments,
    rest: segments.slice(2),
    org: parsed.searchParams.get('org_id') ?? '',
  }
}

// Session routes outside the org-gated agent-key group.
function shellRoute(path: string): Response | null {
  if (path === '/api/me') return s.me ? reply(200, s.me) : reply(500, { error: 'internal server error' })
  return null
}

// GET /auth/csrf (held on the "csrf" gate) answers the token the session
// currently accepts.
const sessionToken = (): string => `tok-harness-${s.rejections + 1}`

async function csrfToken(ctx: Ctx): Promise<Response | null> {
  if (ctx.url.pathname !== '/auth/csrf') return null
  await waitFor('csrf')
  finish('csrf')
  return reply(200, { csrf_token: sessionToken() })
}

// CSRFValidation (pkg/adminauth/auth.go): a write under a replaced token is
// answered 403 with the body "forbidden" — here after the "csrf-reject"
// gate — and a token load afterwards yields the next token of the session.
async function csrfRejection(ctx: Ctx): Promise<Response | null> {
  if (ctx.method === 'GET' || !s.csrfStale) return null
  s.csrfStale = false
  s.rejections += 1
  await waitFor('csrf-reject')
  finish('csrf-reject')
  return new Response('forbidden', { status: 403 })
}

const isRoot = (): boolean => s.session?.is_root === true

// The caller's permissions on an org, as the session's memberships hold them.
function permissionsOn(org: string): string[] {
  const memberships = s.session?.organizations as Row[] | undefined
  const permissions = memberships?.find(m => m.id === org)?.permissions
  return Array.isArray(permissions) ? permissions as string[] : []
}

// RequireOrgPermission + targetOrgID (roles_authz.go), transcribed: root
// passes; an org admin names its org in ?org_id= (else the X-Yabanin-Org-Id
// header), never in the body, and must hold agent_keys.manage there. The
// scope it resolves is the one every handler below works in.
function orgGate(ctx: Ctx, headers: Headers): { scope: string; refused?: Response } {
  if (isRoot()) return { scope: ctx.org || headers.get('X-Yabanin-Org-Id') || '' }
  const scope = ctx.org !== '' ? ctx.org : headers.get('X-Yabanin-Org-Id')
  if (scope === null) return { scope: '', refused: reply(400, { error: 'org target required' }) }
  if (!permissionsOn(scope).includes('agent_keys.manage')) {
    return { scope, refused: reply(403, { error: 'insufficient permission for this organization' }) }
  }
  return { scope }
}

async function dispatch(ctx: Ctx, headers: Headers): Promise<Response> {
  const shell = shellRoute(ctx.url.pathname)
  if (shell !== null) return shell
  const [area, resource] = ctx.segments
  if (area !== 'api') return noRoute(ctx.url.pathname)
  if (resource === 'agent-profiles') return reply(200, { data: [] })
  if (resource !== 'agent-keys') return noRoute(ctx.url.pathname)
  const gate = orgGate(ctx, headers)
  return gate.refused ?? agentKeys(ctx, gate.scope)
}

async function agentKeys(ctx: Ctx, scope: string): Promise<Response> {
  const [id, sub, , tail] = ctx.rest
  if (id === undefined) return ctx.method === 'GET' ? listKeys(ctx) : createKey(ctx)
  if (id === 'delegate') return delegate(ctx, scope)
  if (sub === 'budget') return budget(ctx)
  if (sub === 'revoke') return revokeKey(ctx, scope)
  if (sub === 'delegations') return tail === 'revoke' ? revokeDelegation(ctx) : delegations(ctx)
  return noRoute(ctx.url.pathname)
}

const listRoute = (org: string): string => `keys:${org}`
const chainKey = (ctx: Ctx): string => `${ctx.org}:${ctx.rest[0]}`

// A failure armed for a route answers 500 once and spends itself.
function takeFailure(owed: Record<string, number>, key: string): boolean {
  if ((owed[key] ?? 0) <= 0) return false
  owed[key] -= 1
  return true
}

async function listKeys(ctx: Ctx): Promise<Response> {
  await waitFor(listRoute(ctx.org))
  finish(listRoute(ctx.org))
  if (takeFailure(s.failKeys, ctx.org)) return reply(500, { error: 'internal server error' })
  return reply(200, { data: s.keys[ctx.org] ?? [] })
}

async function createKey(ctx: Ctx): Promise<Response> {
  await waitFor('create')
  finish('create')
  const req = JSON.parse(ctx.rawBody) as Row
  const org = String(req.org_id)
  const row: Row = {
    id: 'ak-created', org_id: req.org_id, name: req.name, active: true, created_at: new Date().toISOString(),
  }
  s.keys[org] = [...(s.keys[org] ?? []), row]
  return reply(201, { key: 'yag_created_secret_once', key_id: row.id, name: row.name, org_id: row.org_id, active: true })
}

// The key behind a path id, whichever org holds it: GetAgentKeyByID is not
// org-scoped; visibility is the caller's to check.
function storedKey(id: string): Row | undefined {
  return Object.values(s.keys).flat().find(row => row.id === id)
}

// /api/agent-keys/{id}/budget: the daily limit lives per key. A key without
// one is 404 on read and on DELETE; PUT answers the stored row.
async function budget(ctx: Ctx): Promise<Response> {
  const id = ctx.rest[0]
  const missing = s.budgets[id] === undefined
  const row = (): Row => ({ agent_id: id, daily_limit_cents: s.budgets[id], updated_at: new Date().toISOString() })
  if (ctx.method === 'GET') return missing ? reply(404, { error: 'agent budget not found' }) : reply(200, row())
  await waitFor('budget')
  finish('budget')
  if (ctx.method === 'DELETE' && missing) return reply(404, { error: 'agent budget not found' })
  if (ctx.method === 'DELETE') {
    delete s.budgets[id]
    return reply(200, { status: 'deleted' })
  }
  s.budgets[id] = Number((JSON.parse(ctx.rawBody) as Row).daily_limit_cents)
  return reply(200, row())
}

// resourceHidden (authz.go): an org admin sees a row only inside the request
// scope; root reaches every org.
const hiddenFrom = (scope: string, row: Row): boolean => !isRoot() && row.org_id !== scope

// POST /api/agent-keys/{id}/revoke (RevokeAgentKey): a missing key and one
// outside the caller's scope are the same 404; a visible key is revoked in place.
async function revokeKey(ctx: Ctx, scope: string): Promise<Response> {
  await waitFor('revoke-key')
  finish('revoke-key')
  const key = storedKey(ctx.rest[0])
  if (key === undefined) return reply(404, { error: 'agent key not found' })
  if (hiddenFrom(scope, key)) return reply(404, { error: 'not found' })
  key.active = false
  key.revoked_at = new Date().toISOString()
  return reply(200, { status: 'revoked' })
}

// POST /api/agent-keys/delegate (CreateDelegatedAgentKey), in the handler's
// order: the parent must exist, be an active root, and belong to the org the
// request named — a foreign parent is 404 for an org admin that cannot see
// it and 403 for root (TestCreateDelegatedAgentKey_ParentOtherOrg).
async function delegate(ctx: Ctx, scope: string): Promise<Response> {
  await waitFor('delegate')
  finish('delegate')
  const req = JSON.parse(ctx.rawBody) as Row
  const refusal = delegateRefusal(scope, String(req.parent_agent))
  return refusal ?? mintChild(req, scope)
}

function delegateRefusal(scope: string, parentId: string): Response | null {
  const parent = storedKey(parentId)
  if (parent === undefined) return reply(404, { error: 'parent agent not found' })
  if (parent.active === false) return reply(409, { error: 'parent agent is revoked' })
  if (parent.parent_id != null) return reply(409, { error: 'parent agent is itself a child and cannot delegate' })
  if (hiddenFrom(scope, parent)) return reply(404, { error: 'not found' })
  if (parent.org_id !== scope) return reply(403, { error: 'parent agent is not in this organization' })
  return null
}

// The plaintext key is minted once per issuance, so a test can tell one
// child's secret from another's.
function mintChild(req: Row, org: string): Response {
  const now = Date.now()
  s.issued += 1
  const key = `yag_child_secret_${s.issued}`
  const child: Row = {
    id: `ak-child-${s.issued}`, org_id: org, name: req.name, active: true,
    created_at: new Date(now).toISOString(), parent_id: req.parent_agent,
    expires_at: new Date(now + Number(req.ttl) * 1000).toISOString(),
    daily_limit_cents: req.budget_caps ?? null,
  }
  s.keys[org] = [child, ...(s.keys[org] ?? [])]
  return reply(201, {
    key, key_id: child.id, name: child.name, org_id: child.org_id,
    parent_agent: child.parent_id, active: true, expires_at: child.expires_at,
    daily_limit_cents: child.daily_limit_cents, mcp_grants: [],
  })
}

async function delegations(ctx: Ctx): Promise<Response> {
  if (ctx.method !== 'GET') return issue(ctx)
  await waitFor('chain')
  finish('chain')
  if (takeFailure(s.failChain, 'chain')) return reply(500, { error: 'internal server error' })
  if (s.malformedChain > 0) {
    s.malformedChain -= 1
    return reply(200, { data: { id: 'not-a-list' } })
  }
  const rows = s.delegations[chainKey(ctx)]
  // A chain the world did not describe fails like a server error would.
  return rows == null ? reply(500, { error: 'internal server error' }) : reply(200, { data: rows })
}

async function issue(ctx: Ctx): Promise<Response> {
  await waitFor('issue')
  finish('issue')
  const req = JSON.parse(ctx.rawBody) as Row
  const created: Row = {
    id: 'dlg-new', org_id: req.org_id, grantor_type: s.session?.is_root ? 'root' : 'admin', grantor_id: s.session?.id,
    subject_type: req.subject_type ?? 'agent', subject_id: ctx.rest[0], permissions: req.permissions,
    expires_at: new Date(Date.now() + Number(req.ttl_seconds) * 1000).toISOString(),
    created_at: new Date().toISOString(),
  }
  const key = chainKey(ctx)
  s.delegations[key] = [created, ...(s.delegations[key] ?? [])]
  return reply(201, created)
}

async function revokeDelegation(ctx: Ctx): Promise<Response> {
  await waitFor('revoke-delegation')
  finish('revoke-delegation')
  const key = chainKey(ctx)
  let found = false
  s.delegations[key] = (s.delegations[key] ?? []).map(d => {
    if (d.id !== ctx.rest[2] || d.revoked_at) return d
    found = true
    return { ...d, revoked_at: new Date().toISOString() }
  })
  return found ? reply(200, { status: 'revoked' }) : reply(404, { error: 'delegation not found' })
}

globalThis.fetch = async (url: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
  const ctx = contextOf(url, init)
  const headers = new Headers(init?.headers)
  s.calls.push({
    url: ctx.url.pathname + ctx.url.search, method: ctx.method, body: ctx.rawBody,
    headers: Object.fromEntries(headers), signal: init?.signal,
  })
  const token = await csrfToken(ctx)
  if (token !== null) return token
  const rejected = await csrfRejection(ctx)
  if (rejected !== null) return rejected
  return dispatch(ctx, headers)
}

// ── Mount and controls (the test reaches them through globalThis) ─────────

let org = ''
let createOpen = false
let root: Root | null = null

// KeysPage's closeCreate: the drawer's own close (Save, Cancel, Escape) ends
// the create intent while the request it started keeps running.
function closeCreate(): void {
  createOpen = false
  render()
}

function render(): void {
  root?.render(createElement(AgentKeysPanel, { org, createOpen, onCreateClosed: closeCreate }))
}

g.__start = (world: World): void => {
  s.me = world.me
  s.session = world.session === undefined ? world.me : world.session
  s.keys = world.keys
  s.delegations = world.delegations
  s.budgets = { ...world.budgets }
  s.failKeys = Object.fromEntries((world.failKeys ?? []).map(o => [o, 1]))
  s.failChain = {}
  s.malformedChain = 0
  s.rejections = 0
  s.csrfStale = false
  org = 'org-43'
  root = createRoot(document.getElementById('root') as HTMLElement)
  render()
}

// The same instance KeysPage keeps across a scope change: only the org prop
// changes, exactly as the shell's org switcher drives it.
g.__switchOrg = (next: string): void => {
  org = next
  render()
}

g.__setCreateOpen = (open: boolean): void => {
  createOpen = open
  render()
}

g.__hold = (route: string): void => {
  s.gates[route] = new Promise<void>(resolve => { s.releases[route] = resolve })
}

g.__release = (route: string): void => {
  const release = s.releases[route]
  delete s.releases[route]
  delete s.gates[route]
  release?.()
}

g.__failList = (target: string, times = 1): void => {
  s.failKeys[target] = (s.failKeys[target] ?? 0) + times
}

g.__failChain = (times = 1): void => {
  s.failChain.chain = (s.failChain.chain ?? 0) + times
}

g.__malformChain = (times = 1): void => {
  s.malformedChain += times
}

g.__malformedChainRemaining = (): number => s.malformedChain

g.__staleCsrf = (): void => {
  s.csrfStale = true
}

// The real client wrappers, for requests the panel's own rows can never
// produce (a parent key or a key of another org).
async function outcomeOf(call: () => Promise<unknown>): Promise<Outcome> {
  try {
    await call()
    return { ok: true }
  } catch (err) {
    if (err instanceof ApiError) return { ok: false, status: err.status, error: err.code ?? err.message }
    return { ok: false, status: 0, error: String(err) }
  }
}

g.__delegate = (parentAgent: string, name: string): Promise<Outcome> =>
  outcomeOf(() => delegateAgentKey(org, { parentAgent, name, ttlSeconds: 3600 }))

g.__revokeKey = (id: string, orgId: string): Promise<Outcome> => outcomeOf(() => revokeAgentKey(id, orgId))

g.__store = (): Store => ({
  keys: structuredClone(s.keys), delegations: structuredClone(s.delegations), budgets: structuredClone(s.budgets), issued: s.issued,
})

const currentCalls = (): Call[] => s.calls.map(({ url, method, body, headers }) => ({ url, method, body, headers }))

g.__calls = (): Call[] => currentCalls()

g.__aborted = (): string[] => s.calls.filter(c => c.signal?.aborted === true).map(c => c.url)

g.__finished = (): string[] => [...s.finished]
