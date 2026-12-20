// URL + query contract (org_id/period encoding), the shared-scope preset →
// health period mapping, and the chain assembly helper. Runs under
// `node --test` with a stubbed fetch (same pattern as orgSettings.test.ts).
// Every routing view is also held to its JSON envelope (as the Go handlers
// encode them) and to the org it was requested for: a 2xx body of another
// shape, a malformed value or another org's echo rejects, naming the first
// field that does not match. The stub answers what the handlers answer, so
// the status a caller gets — the permission split included — is pinned too.

import { test, afterEach } from 'node:test'
import assert from 'node:assert/strict'

import { getRoutingMap, getProviderHealth, healthPeriodParam, chainSteps, getRoutingActual, getRoutingSnapshot, getRoutingFlow } from './routing.ts'
import { EnvelopeError } from './envelope.ts'
import { previewRoutingRule } from './rules.ts'
import { ApiError, resetCsrf } from './transport.ts'

interface Call { url: string; init: RequestInit }
type Answer = { status: number; body: unknown }
type Handler = (call: Call) => Answer

const realFetch = globalThis.fetch
const calls: Call[] = []

function installFetch(handler: Handler): void {
  calls.length = 0
  globalThis.fetch = (async (url: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const call = { url: String(url), init: init ?? {} }
    calls.push(call)
    const res = handler(call)
    return {
      ok: res.status >= 200 && res.status < 300,
      status: res.status,
      statusText: '',
      headers: new Headers({ 'Content-Type': 'application/json' }),
      json: async () => res.body,
      text: async () => JSON.stringify(res.body),
    } as Response
  }) as typeof fetch
}

afterEach(() => {
  globalThis.fetch = realFetch
  resetCsrf()
})

test('preview sends selected org through the scope header after a switch', async () => {
  installFetch(({ url }) => ({ status: 200, body: url === '/auth/csrf' ? { csrf_token: 'token' } : {} }))
  const body = { match_expr: 'model_requested == foo', target_model: 'bar', priority: 1, samples: [] }
  await previewRoutingRule('org-a', body)
  await previewRoutingRule('org-b', body)
  const posts = calls.filter(call => call.url === '/api/rules/preview')
  assert.equal(posts.length, 2)
  assert.deepEqual(posts.map(call => new Headers(call.init.headers).get('X-Yabanin-Org-Id')), ['org-a', 'org-b'])
  assert.equal(new Headers(posts[1]!.init.headers).get('X-CSRF-Token'), 'token')
  assert.equal(JSON.parse(String(posts[1]!.init.body)).org_id, undefined)
})

// ===== Server-realizable envelopes (the shapes the handlers encode) =====

const FROM = '2026-11-23T00:00:00Z'
const TO = '2026-11-30T00:00:00Z'

const FLOW_SCOPE = {
  org_id: '11111111-1111-4111-8111-111111111111',
  from: '2026-11-23T01:00:00.1234561+01:00', to: TO,
  route: '/v1/chat & stream', agent_id: '22222222-2222-4222-8222-222222222222',
  model_requested: 'a+b', model_used: 'm/1',
}
const FLOW_PAGE = {
  ...FLOW_SCOPE, from: '2026-11-23T00:00:00.123457Z', limit: 25, offset: 25, next_offset: null,
  rows: [{
    route: '/v1/chat & stream', agent_id: '22222222-2222-4222-8222-222222222222',
    model_requested: 'a+b', model_used: 'm/1', provider: null, attribution: 'late',
    terminal_rows: 3, attributed_rows: 0, unattributed_rows: 3,
  }],
  coverage: {
    terminal_rows: 53, attributed_rows: 40, unattributed_rows: 13, attribution_share: 40 / 53,
    client_calls_exact: false, provider_identity: 'not_recorded',
  },
}

test('routing flow sends the selected organization, exact bounds, filters and cursor in one bounded read', async () => {
  installFetch(() => ({ status: 200, body: FLOW_PAGE }))
  const result = await getRoutingFlow(FLOW_SCOPE, 25)
  assert.deepEqual(calls.map(call => call.url), [
    '/api/routing/flow?org_id=11111111-1111-4111-8111-111111111111&from=2026-11-23T01%3A00%3A00.1234561%2B01%3A00&to=2026-11-30T00%3A00%3A00Z&limit=25&offset=25&route=%2Fv1%2Fchat+%26+stream&agent_id=22222222-2222-4222-8222-222222222222&model_requested=a%2Bb&model_used=m%2F1',
  ])
  assert.deepEqual(result, FLOW_PAGE)
})

test('routing flow rejects wrong scope, missing provider, oversized pages and non-advancing cursors', async () => {
  for (const [body, path] of [
    [{ ...FLOW_PAGE, org_id: 'another-org' }, 'org_id'],
    [{ ...FLOW_PAGE, from: '2026-11-23T00:00:00.123456Z' }, 'routing/flow.from'],
    [{ ...FLOW_PAGE, route: '/wrong' }, 'routing/flow.route'],
    [{ ...FLOW_PAGE, offset: 0 }, 'routing/flow.offset'],
    [{ ...FLOW_PAGE, rows: [{ ...FLOW_PAGE.rows[0], provider: undefined }] }, 'routing/flow.rows[0].provider'],
    [{ ...FLOW_PAGE, rows: Array(26).fill(FLOW_PAGE.rows[0]) }, 'routing/flow.rows'],
    [{ ...FLOW_PAGE, next_offset: 25 }, 'routing/flow.next_offset'],
  ] as const) {
    installFetch(() => ({ status: 200, body }))
    await assert.rejects(getRoutingFlow(FLOW_SCOPE, 25), { name: 'EnvelopeError', path })
  }
})

test('routing flow leaves absent filters off the wire and accepts empty coverage with a null share', async () => {
  const scope = { org_id: FLOW_SCOPE.org_id, from: FROM, to: TO }
  const body = {
    ...scope, limit: 25, offset: 0, next_offset: null, rows: [],
    coverage: { terminal_rows: 0, attributed_rows: 0, unattributed_rows: 0, attribution_share: null,
      client_calls_exact: false, provider_identity: 'not_recorded' },
  }
  installFetch(() => ({ status: 200, body }))
  assert.deepEqual(await getRoutingFlow(scope, 0), body)
  assert.deepEqual(Object.fromEntries(new URL(calls[0]!.url, 'http://localhost').searchParams), { ...scope, limit: '25', offset: '0' })
})

// The map as GetRoutingMap encodes it. Active overrides are its enabled
// rules in priority order, so the snapshot below projects exactly these.
const MAP = {
  org_id: 'org 1',
  models: [{
    model_name: 'm2', display_name: 'M2', tier: 'standard', provider: 'p', enabled: true,
    fallback_model: 'm1', failover_models: ['m3'], tier_pool: [],
  }],
  aliases: [],
  rules: [
    { id: 'r-high', match_expr: "session starts 'agent-'", target_model: 'm-b', priority: 10, enabled: true },
    { id: 'r-low', match_expr: 'token < 100', target_model: 'm2', priority: 5, enabled: true },
    { id: 'r-off', match_expr: 'tier == "premium"', target_model: 'm-x', priority: 100, enabled: false },
  ],
  warnings: [{ code: 'rule_target_missing', scope: 'rule', source: 'r-low', target: 'ghost', message: 'no row' }],
}

// Recorded paths as groupActualRouting folds them: 3× m-a→m-a2, 2× m-b→m-b2,
// 1× m-a→m-a1 and one row without a requested model — 6 of 8 attributed, the
// edge shares dividing by 6 (1/2, 1/3, 1/6) and the coverage share by 8.
const ACTUAL = {
  org_id: 'org 1',
  period: '7d',
  from: FROM,
  to: TO,
  edges: [
    { from: 'm-a', to: 'm-a2', requests: 3, share: 0.5 },
    { from: 'm-b', to: 'm-b2', requests: 2, share: 1 / 3 },
    { from: 'm-a', to: 'm-a1', requests: 1, share: 1 / 6 },
  ],
  coverage: { total_requests: 8, attributed_requests: 6, unattributed_requests: 2, share: 0.75 },
}

const SNAPSHOT = {
  org_id: 'org 1',
  captured_at: '2026-11-30T12:00:00Z',
  map: MAP,
  active_overrides: [
    { id: 'r-high', match_expr: "session starts 'agent-'", target_model: 'm-b', priority: 10 },
    { id: 'r-low', match_expr: 'token < 100', target_model: 'm2', priority: 5 },
  ],
}

// last_error_at is a Go time.Time (RFC3339 with a fraction), unlike the
// handler's own whole-second bounds.
const HEALTH = {
  org_id: 'org 1',
  period: '7d',
  from: FROM,
  to: TO,
  providers: [{
    provider: 'p', requests: 10, errors: 1, error_rate: 0.1,
    models: [{
      model: 'm1', requests: 10, errors: 1, error_rate: 0.1, p50_ms: 120.5, p95_ms: 900.25,
      last_error: 'upstream timeout', last_error_at: '2026-11-29T08:00:00.123456Z',
    }],
  }],
}

// ===== URL + query contract =====

test('getRoutingMap requests /api/routing/map with the encoded org_id', async () => {
  installFetch(() => ({ status: 200, body: MAP }))
  const map = await getRoutingMap('org 1')
  assert.equal(calls.length, 1)
  assert.equal(calls[0]!.url, '/api/routing/map?org_id=org%201')
  assert.equal(calls[0]!.init.method, undefined, 'routing map is a read — no method override')
  assert.deepEqual(map.rules.map(r => r.id), ['r-high', 'r-low', 'r-off'])
})

test('getProviderHealth requests /api/providers/health with encoded org_id and period', async () => {
  installFetch(() => ({ status: 200, body: HEALTH }))
  const rep = await getProviderHealth('org 1', '7d')
  assert.equal(calls.length, 1)
  assert.equal(calls[0]!.url, '/api/providers/health?org_id=org%201&period=7d')
  assert.equal(rep.providers[0]?.models[0]?.p95_ms, 900.25)
})

test('getRoutingActual requests /api/routing/actual with the encoded org_id and period', async () => {
  installFetch(() => ({ status: 200, body: ACTUAL }))
  const report = await getRoutingActual('org 1', '7d')
  assert.equal(calls.length, 1)
  assert.equal(calls[0]!.url, '/api/routing/actual?org_id=org%201&period=7d')
  assert.equal(calls[0]!.init.method, undefined, 'routing actual is a read — no method override')
  assert.deepEqual(report.edges[2], { from: 'm-a', to: 'm-a1', requests: 1, share: 1 / 6 })
  assert.deepEqual(report.coverage, { total_requests: 8, attributed_requests: 6, unattributed_requests: 2, share: 0.75 })
})

test('getRoutingSnapshot requests /api/routing/snapshot with the encoded org_id', async () => {
  installFetch(() => ({ status: 200, body: SNAPSHOT }))
  const snap = await getRoutingSnapshot('org 1')
  assert.equal(calls.length, 1)
  assert.equal(calls[0]!.url, '/api/routing/snapshot?org_id=org%201')
  assert.equal(calls[0]!.init.method, undefined, 'routing snapshot is a read — no method override')
  assert.equal(snap.captured_at, '2026-11-30T12:00:00Z')
  assert.deepEqual(snap.map.models.map(m => m.model_name), ['m2'], 'the snapshot embeds the routing map payload')
  assert.deepEqual(snap.active_overrides.map(o => o.id), ['r-high', 'r-low'])
})

// ===== Status contract: the stub answers what the handlers answer =====

type View = 'map' | 'health' | 'actual' | 'snapshot'
const VIEWS: readonly View[] = ['map', 'health', 'actual', 'snapshot']

const ROOT: Record<View, string> = {
  map: 'routing/map', health: 'providers/health', actual: 'routing/actual', snapshot: 'routing/snapshot',
}

/** The four reads as the page issues them, all for `org 1`. */
const READS: Record<View, () => Promise<unknown>> = {
  map: () => getRoutingMap('org 1'),
  health: () => getProviderHealth('org 1', '7d'),
  actual: () => getRoutingActual('org 1', '7d'),
  snapshot: () => getRoutingSnapshot('org 1'),
}

// What each view answers per caller, as requireOrgRead and the role
// permission sets decide it: no session is the session middleware's 401
// ({"error":"unauthorized"}); root passes; a member needs the view's
// permission; a foreign org or a membership without it gets the blind 404.
// A reader holds analytics.read only, a partner nothing. These handlers
// never answer 403.
//   caller       map  health  actual  snapshot
const ANSWERS: Array<[caller: string, map: number, health: number, actual: number, snapshot: number]> = [
  ['anon', 401, 401, 401, 401],
  ['root', 200, 200, 200, 200],
  ['operator', 200, 200, 200, 200],
  ['reader', 404, 200, 200, 404],
  ['partner', 404, 404, 404, 404],
  ['non-member', 404, 404, 404, 404],
]

interface Caller { session: boolean; root: boolean; member: boolean; permissions: string[] }

const SIGNED_IN: Caller = { session: true, root: false, member: false, permissions: [] }
const CALLERS: Record<string, Caller> = {
  anon: { ...SIGNED_IN, session: false },
  root: { ...SIGNED_IN, root: true },
  operator: { ...SIGNED_IN, member: true, permissions: ['analytics.read', 'routing.manage'] },
  reader: { ...SIGNED_IN, member: true, permissions: ['analytics.read'] },
  partner: { ...SIGNED_IN, member: true, permissions: [] },
  'non-member': { ...SIGNED_IN, permissions: ['analytics.read', 'routing.manage'] },
}

// routing_map.go and routing_snapshot.go gate on routing.manage;
// routing_actual.go and provider_health.go on analytics.read.
const VIEW_PERMISSION: Record<View, string> = {
  map: 'routing.manage', health: 'analytics.read', actual: 'analytics.read', snapshot: 'routing.manage',
}

const OK_BODY: Record<View, unknown> = { map: MAP, health: HEALTH, actual: ACTUAL, snapshot: SNAPSHOT }

/** The handlers' own decision for a caller; the 401 body is the session middleware's JSON. */
function handlerAnswer(view: View, caller: Caller): Answer {
  if (!caller.session) return { status: 401, body: { error: 'unauthorized' } }
  const allowed = caller.root || (caller.member && caller.permissions.includes(VIEW_PERMISSION[view]))
  if (!allowed) return { status: 404, body: { error: 'not found' } }
  return { status: 200, body: OK_BODY[view] }
}

function statusOf(error: unknown): number {
  return error instanceof ApiError ? error.status : Number.NaN
}

/** One read against a stub; resolves to 200, or to the status the read reported. */
async function reported(read: () => Promise<unknown>, answer: () => Answer): Promise<number> {
  installFetch(answer)
  return read().then(() => 200, statusOf)
}

test('each read surfaces the handler answer for the caller — a reader gets recorded paths but not the snapshot', async () => {
  for (const [caller, ...expected] of ANSWERS) {
    for (const [index, view] of VIEWS.entries()) {
      const status = await reported(READS[view], () => handlerAnswer(view, CALLERS[caller]!))
      assert.equal(status, expected[index], `${caller} GET ${view}`)
    }
  }
})

test('an answered status reaches the caller exactly — 401, a defensive 403, the blind 404, 500', async () => {
  for (const view of VIEWS) {
    for (const status of [401, 403, 404, 500]) {
      const got = await reported(READS[view], () => ({ status, body: { error: 'x' } }))
      assert.equal(got, status, `${view} answered ${status}`)
    }
  }
})

// ===== Response envelopes: fail-closed =====

/** A deep copy of `base` with the value at a dotted path replaced (`undefined` removes the field). */
function withPath(base: Record<string, unknown>, path: string, value: unknown): unknown {
  const copy: Record<string, unknown> = structuredClone(base)
  const parts = path.split('.')
  let node: Record<string, unknown> = copy
  for (const key of parts.slice(0, -1)) node = node[key] as Record<string, unknown>
  const last = parts[parts.length - 1]!
  if (value === undefined) delete node[last]
  else node[last] = value
  return copy
}

const isEnvelopeErrorAt = (path: string) => (err: unknown): boolean =>
  err instanceof EnvelopeError && err.path === path

test('a matching envelope is returned as typed data, an unlisted future field included', async () => {
  installFetch(() => ({ status: 200, body: ACTUAL }))
  assert.deepEqual(await getRoutingActual('org 1', '7d'), ACTUAL)
  installFetch(() => ({ status: 200, body: SNAPSHOT }))
  assert.deepEqual(await getRoutingSnapshot('org 1'), SNAPSHOT)
  const future = { ...ACTUAL, future_field: { any: 'shape' } }
  installFetch(() => ({ status: 200, body: future }))
  assert.deepEqual(await getRoutingActual('org 1', '7d'), future)
})

test('wire windows reject reversed bounds including sub-millisecond reversals', async () => {
  for (const [body, read, path] of [
    [ACTUAL, () => getRoutingActual('org 1', '7d'), 'routing/actual.to'],
    [HEALTH, () => getProviderHealth('org 1', '7d'), 'providers/health.to'],
  ] as const) {
    for (const [from, to] of [[TO, FROM], ['2026-11-30T00:00:00.000000002Z', '2026-11-30T00:00:00.000000001Z']]) {
      globalThis.fetch = (async () => new Response(JSON.stringify({ ...body, from, to }))) as typeof fetch
      await assert.rejects(read(), isEnvelopeErrorAt(path))
    }
    globalThis.fetch = (async () => new Response(JSON.stringify({ ...body, from: TO, to: TO }))) as typeof fetch
    assert.equal((await read()).to, TO)
  }
})

test('health error time rejects malformed wire dates while accepting valid offset instants', async () => {
  const field = 'providers.0.models.0.last_error_at'
  for (const at of ['12/31/2026', '2026-02-30T01:00:00+03:00', '2026-11-29T08:00:00+24:00', '2026-11-29T08:00:00+03:60']) {
    globalThis.fetch = (async () => new Response(JSON.stringify(withPath(HEALTH, field, at)))) as typeof fetch
    await assert.rejects(getProviderHealth('org 1', '7d'), isEnvelopeErrorAt('providers/health.providers[0].models[0].last_error_at'))
  }
  for (const at of ['2026-11-29T08:00:00.123456789+03:00', '2026-11-29T08:00:00Z']) {
    globalThis.fetch = (async () => new Response(JSON.stringify(withPath(HEALTH, field, at)))) as typeof fetch
    assert.equal((await getProviderHealth('org 1', '7d')).providers[0]?.models[0]?.last_error_at, at)
  }
})

test('known optional fields pass through in every form the server sends — omitted, null, a string', async () => {
  for (const value of [undefined, null, 'm1', '']) {
    installFetch(() => ({ status: 200, body: withPath(MAP, 'models.0.fallback_model', value) }))
    assert.equal((await getRoutingMap('org 1')).models[0]?.fallback_model, value)
  }
  for (const value of [undefined, 'ghost']) {
    installFetch(() => ({ status: 200, body: withPath(MAP, 'warnings.0.target', value) }))
    assert.equal((await getRoutingMap('org 1')).warnings[0]?.target, value)
  }
  // Health: Go omitempty on a string and a pointer — absent, or present.
  for (const field of ['last_error', 'last_error_at']) {
    installFetch(() => ({ status: 200, body: withPath(HEALTH, `providers.0.models.0.${field}`, undefined) }))
    assert.equal((await getProviderHealth('org 1', '7d')).providers[0]?.models[0]?.[field], undefined)
  }
})

test('a read answered for another org than the one requested rejects — every read', async () => {
  const foreign: Array<[View, unknown]> = [
    ['map', { ...MAP, org_id: 'org 2' }],
    ['health', { ...HEALTH, org_id: 'org 2' }],
    ['actual', { ...ACTUAL, org_id: 'org 2' }],
    ['snapshot', { ...SNAPSHOT, org_id: 'org 2' }],
  ]
  for (const [view, body] of foreign) {
    installFetch(() => ({ status: 200, body }))
    await assert.rejects(READS[view](), isEnvelopeErrorAt('org_id'), `${view} echoed another org`)
  }
})

test("a snapshot whose outer org is right but whose embedded map is another org's rejects", async () => {
  installFetch(() => ({ status: 200, body: { ...SNAPSHOT, map: { ...MAP, org_id: 'org 2' } } }))
  await assert.rejects(getRoutingSnapshot('org 1'), isEnvelopeErrorAt('map.org_id'))
})

test('the health read binds its org echo — absent, not a string or another org is a broken envelope', async () => {
  const cases: Array<[unknown, string]> = [
    [withPath(HEALTH, 'org_id', undefined), `${ROOT.health}.org_id`],
    [{ ...HEALTH, org_id: 7 }, `${ROOT.health}.org_id`],
    [{ ...HEALTH, org_id: 'org 2' }, 'org_id'],
  ]
  for (const [body, expected] of cases) {
    installFetch(() => ({ status: 200, body }))
    await assert.rejects(getProviderHealth('org 1', '7d'), isEnvelopeErrorAt(expected))
  }
})

test('the health envelope rejects each malformed row, naming it — a correct org echo does not vouch for the rows', async () => {
  const row = `providers/health.providers[0]`
  const model = (field: string) => `${row}.models[0].${field}`
  const cases: Array<[string, unknown, string]> = [
    ['providers', null, 'providers/health.providers'],
    ['providers', {}, 'providers/health.providers'],
    ['providers', 'none', 'providers/health.providers'],
    ['providers', [null], `${row}`],
    ['providers', [{}], `${row}.provider`],
    ['providers.0.provider', undefined, `${row}.provider`],
    ['providers.0.requests', '10', `${row}.requests`],
    ['providers.0.requests', 1.5, `${row}.requests`],
    ['providers.0.requests', -1, `${row}.requests`],
    ['providers.0.requests', JSON.parse('1e400'), `${row}.requests`],
    ['providers.0.errors', null, `${row}.errors`],
    ['providers.0.error_rate', 1.5, `${row}.error_rate`],
    ['providers.0.error_rate', '10%', `${row}.error_rate`],
    ['providers.0.models', null, `${row}.models`],
    ['providers.0.models', [{}], model('model')],
    ['providers.0.models.0.requests', 'ten', model('requests')],
    ['providers.0.models.0.error_rate', 2, model('error_rate')],
    // JSON `1e400` decodes to Infinity on the wire; a percentile is a float, so it is not a count.
    ['providers.0.models.0.p50_ms', '120.5', model('p50_ms')],
    ['providers.0.models.0.p50_ms', JSON.parse('1e400'), model('p50_ms')],
    ['providers.0.models.0.p50_ms', undefined, model('p50_ms')],
    ['providers.0.models.0.p95_ms', JSON.parse('-1e400'), model('p95_ms')],
    ['providers.0.models.0.p95_ms', null, model('p95_ms')],
    ['providers.0.models.0.p95_ms', '900', model('p95_ms')],
    // Both error fields are Go omitempty (a string, a pointer): absent or a string, never null.
    ['providers.0.models.0.last_error', null, model('last_error')],
    ['providers.0.models.0.last_error', 7, model('last_error')],
    ['providers.0.models.0.last_error_at', null, model('last_error_at')],
    ['providers.0.models.0.last_error_at', 20261129080000, model('last_error_at')],
    ['period', undefined, 'providers/health.period'],
    // The bounds are the handler's whole-second UTC form, as for /routing/actual.
    ['from', '2026-11-23T00:00:00', 'providers/health.from'],
    ['to', 'yesterday', 'providers/health.to'],
  ]
  for (const [path, value, expected] of cases) {
    installFetch(() => ({ status: 200, body: withPath(HEALTH, path, value) }))
    await assert.rejects(getProviderHealth('org 1', '7d'), isEnvelopeErrorAt(expected), path)
  }
})

test('the health envelope accepts every form the handler encodes — an empty window, whole-number percentiles, the Go time with a fraction and a zone', async () => {
  installFetch(() => ({ status: 200, body: HEALTH }))
  assert.deepEqual(await getProviderHealth('org 1', '7d'), HEALTH)
  // groupProviderHealth: a model the registry does not know is grouped under "unknown"; a blank
  // model_used stays a blank model; interpolated integer durations land on whole numbers too; a
  // row without an error omits both error fields.
  const quiet = {
    ...HEALTH,
    providers: [
      { provider: 'unknown', requests: 1, errors: 0, error_rate: 0, models: [{ model: '', requests: 1, errors: 0, error_rate: 0, p50_ms: 0, p95_ms: 0 }] },
      { provider: 'p', requests: 2, errors: 0, error_rate: 0, models: [{ model: 'm1', requests: 2, errors: 0, error_rate: 0, p50_ms: 150, p95_ms: 150 }] },
    ],
  }
  installFetch(() => ({ status: 200, body: quiet }))
  assert.deepEqual(await getProviderHealth('org 1', '7d'), quiet)
  installFetch(() => ({ status: 200, body: { ...HEALTH, providers: [] } }))
  assert.deepEqual((await getProviderHealth('org 1', '7d')).providers, [], 'an empty window is an honest empty array')
  // last_error_at is the scanned time.Time as Go marshals it: a fraction, and a zone the handler
  // does not normalize — neither fits the UTC `timestamp` kind.
  for (const at of ['2026-11-29T08:00:00.123456+03:00', '2026-11-29T08:00:00.123456789Z']) {
    installFetch(() => ({ status: 200, body: withPath(HEALTH, 'providers.0.models.0.last_error_at', at) }))
    assert.equal((await getProviderHealth('org 1', '7d')).providers[0]?.models[0]?.last_error_at, at)
  }
  const future = withPath(HEALTH, 'providers.0.models.0.future_field', { any: 'shape' })
  installFetch(() => ({ status: 200, body: future }))
  assert.deepEqual(await getProviderHealth('org 1', '7d'), future, 'an unlisted future field passes through')
})

test('a 2xx body that is not an object rejects at its root instead of reaching the screen', async () => {
  for (const body of [null, [], 'ok', 7, undefined]) {
    for (const view of VIEWS) {
      installFetch(() => ({ status: 200, body }))
      await assert.rejects(READS[view](), isEnvelopeErrorAt(ROOT[view]), `${view}: ${String(body)}`)
    }
  }
})

test('an empty object is a broken envelope, never an honest empty result', async () => {
  for (const view of VIEWS) {
    installFetch(() => ({ status: 200, body: {} }))
    await assert.rejects(READS[view](), isEnvelopeErrorAt(`${ROOT[view]}.org_id`), view)
  }
})

test('the recorded-paths envelope rejects each malformed value, naming it', async () => {
  const cases: Array<[string, unknown, string]> = [
    ['edges.0.requests', 'eight', 'routing/actual.edges[0].requests'],
    ['edges.0.requests', 1.5, 'routing/actual.edges[0].requests'],
    ['edges.0.requests', -1, 'routing/actual.edges[0].requests'],
    // JSON `1e400` decodes to Infinity on the wire.
    ['edges.0.requests', JSON.parse('1e400'), 'routing/actual.edges[0].requests'],
    ['edges.0.share', '80%', 'routing/actual.edges[0].share'],
    ['edges.0.share', 1.5, 'routing/actual.edges[0].share'],
    ['edges.0.share', -0.1, 'routing/actual.edges[0].share'],
    ['edges.0.share', JSON.parse('1e400'), 'routing/actual.edges[0].share'],
    ['edges.0.to', undefined, 'routing/actual.edges[0].to'],
    ['edges', null, 'routing/actual.edges'],
    ['coverage.total_requests', '10', 'routing/actual.coverage.total_requests'],
    ['coverage.unattributed_requests', JSON.parse('1e400'), 'routing/actual.coverage.unattributed_requests'],
    ['coverage', undefined, 'routing/actual.coverage'],
    ['from', 'yesterday', 'routing/actual.from'],
    ['from', '1', 'routing/actual.from'],
    ['from', '2026-11-23', 'routing/actual.from'],
    // An impossible date: Date parsing would roll it over to March instead of failing.
    ['from', '2026-02-30T00:00:00Z', 'routing/actual.from'],
    ['to', 1761955200000, 'routing/actual.to'],
    ['to', '2026-11-23T00:00:00', 'routing/actual.to'],
    ['period', undefined, 'routing/actual.period'],
  ]
  for (const [path, value, expected] of cases) {
    installFetch(() => ({ status: 200, body: withPath(ACTUAL, path, value) }))
    await assert.rejects(getRoutingActual('org 1', '7d'), isEnvelopeErrorAt(expected))
  }
})

test('the snapshot envelope rejects each malformed value, naming it', async () => {
  const cases: Array<[string, unknown, string]> = [
    ['active_overrides', {}, 'routing/snapshot.active_overrides'],
    ['active_overrides', null, 'routing/snapshot.active_overrides'],
    ['active_overrides.0.priority', '5', 'routing/snapshot.active_overrides[0].priority'],
    ['active_overrides.0.priority', 1.5, 'routing/snapshot.active_overrides[0].priority'],
    ['captured_at', 20261130, 'routing/snapshot.captured_at'],
    ['captured_at', 'last Tuesday', 'routing/snapshot.captured_at'],
    ['captured_at', '1', 'routing/snapshot.captured_at'],
    ['map', undefined, 'routing/snapshot.map'],
    ['map.models', null, 'routing/snapshot.map.models'],
    ['map.models.0.enabled', 'yes', 'routing/snapshot.map.models[0].enabled'],
    ['map.models.0.fallback_model', 5, 'routing/snapshot.map.models[0].fallback_model'],
    ['map.models.0.fallback_model', {}, 'routing/snapshot.map.models[0].fallback_model'],
    ['map.models.0.failover_models', 'none', 'routing/snapshot.map.models[0].failover_models'],
    ['map.rules.0.priority', 'high', 'routing/snapshot.map.rules[0].priority'],
    ['map.rules.0.priority', 2.5, 'routing/snapshot.map.rules[0].priority'],
    ['map.warnings.0.message', undefined, 'routing/snapshot.map.warnings[0].message'],
    ['map.warnings.0.target', 7, 'routing/snapshot.map.warnings[0].target'],
  ]
  for (const [path, value, expected] of cases) {
    installFetch(() => ({ status: 200, body: withPath(SNAPSHOT, path, value) }))
    await assert.rejects(getRoutingSnapshot('org 1'), isEnvelopeErrorAt(expected))
  }
})

test('the routing map rejects drifted fields too — the page map and the snapshot map share one envelope', async () => {
  const cases: Array<[string, unknown, string]> = [
    ['org_id', undefined, 'routing/map.org_id'],
    ['models.0.failover_models', null, 'routing/map.models[0].failover_models'],
    ['models.0.fallback_model', 5, 'routing/map.models[0].fallback_model'],
    ['rules.0.enabled', 1, 'routing/map.rules[0].enabled'],
    ['warnings.0.target', false, 'routing/map.warnings[0].target'],
  ]
  for (const [path, value, expected] of cases) {
    installFetch(() => ({ status: 200, body: withPath(MAP, path, value) }))
    await assert.rejects(getRoutingMap('org 1'), isEnvelopeErrorAt(expected))
  }
})

test('an envelope failure is not an HTTP error — the copy branch stays the plain failure, never a session or access claim', async () => {
  const notHttp = (err: unknown): boolean => err instanceof EnvelopeError && !(err instanceof ApiError)
  installFetch(() => ({ status: 200, body: withPath(ACTUAL, 'edges', null) }))
  await assert.rejects(getRoutingActual('org 1', '7d'), notHttp)
  installFetch(() => ({ status: 200, body: { ...SNAPSHOT, map: { ...MAP, org_id: 'org 2' } } }))
  await assert.rejects(getRoutingSnapshot('org 1'), notHttp)
  installFetch(() => ({ status: 200, body: { ...MAP, org_id: 'org 2' } }))
  await assert.rejects(getRoutingMap('org 1'), notHttp)
  installFetch(() => ({ status: 200, body: withPath(HEALTH, 'providers', [{}]) }))
  await assert.rejects(getProviderHealth('org 1', '7d'), notHttp)
})

test('healthPeriodParam passes direct presets through', () => {
  assert.equal(healthPeriodParam('24h', '', ''), '24h')
  assert.equal(healthPeriodParam('7d', '', ''), '7d')
  assert.equal(healthPeriodParam('30d', '', ''), '30d')
})

test('healthPeriodParam expresses 90d as an exact hour duration', () => {
  assert.equal(healthPeriodParam('90d', '', ''), '2160h')
})

test('healthPeriodParam maps a custom window to its whole-span hours', () => {
  assert.equal(healthPeriodParam('custom', '2026-10-01T00:00:00Z', '2026-10-04T12:00:00Z'), '84h')
})

test('healthPeriodParam floors a sub-hour window at 1h', () => {
  assert.equal(healthPeriodParam('custom', '2026-10-01T00:00:00Z', '2026-10-01T00:10:00Z'), '1h')
})

test('healthPeriodParam falls back to the API default on unusable bounds', () => {
  assert.equal(healthPeriodParam('custom', '', ''), '24h')
  assert.equal(healthPeriodParam('custom', 'not-a-date', '2026-10-01T00:00:00Z'), '24h')
  assert.equal(healthPeriodParam('custom', '2026-10-02T00:00:00Z', '2026-10-01T00:00:00Z'), '24h')
})

test('chainSteps is self → fallback → failovers, dropping blanks, keeping repeats', () => {
  assert.deepEqual(
    chainSteps({ model_name: 'a', fallback_model: 'b', failover_models: ['c', ''] }),
    ['a', 'b', 'c'],
  )
  assert.deepEqual(
    chainSteps({ model_name: 'a', fallback_model: 'a', failover_models: ['a'] }),
    ['a', 'a', 'a'],
    'a configured cycle stays visible — the map warns, it does not rewrite',
  )
  assert.deepEqual(
    chainSteps({ model_name: 'a', fallback_model: null, failover_models: [] }),
    ['a'],
  )
})
