// Executed under the node strip-types harness with a stubbed fetch: the
// request bodies and the thrown errors are the real transport's.

import { test, afterEach } from 'node:test'
import assert from 'node:assert/strict'

import { setRoutingRuleEnabled } from './rules.ts'
import { ApiError, resetCsrf } from './transport.ts'

interface Call { url: string; init: RequestInit }
type Handler = (call: Call) => { status: number; body: unknown }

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
    } as unknown as Response
  }) as typeof fetch
}

function csrfAware(handler: Handler): Handler {
  return call => (call.url === '/auth/csrf'
    ? { status: 200, body: { csrf_token: 'tok-rules' } }
    : handler(call))
}

function enableCalls(): Call[] {
  return calls.filter(c => c.url.includes('/enable'))
}

function body(call: Call): Record<string, unknown> {
  return JSON.parse(String(call.init.body ?? '{}')) as Record<string, unknown>
}

afterEach(() => {
  globalThis.fetch = realFetch
  resetCsrf()
})

test('setRoutingRuleEnabled without an expectation sends the unconditional body', async () => {
  installFetch(csrfAware(() => ({ status: 200, body: { status: 'ok' } })))
  await setRoutingRuleEnabled('r 1', false)
  const sent = enableCalls()
  assert.equal(sent.length, 1, 'exactly one enable request')
  assert.equal(sent[0].url, '/api/rules/r%201/enable', 'the id is URL-encoded')
  assert.equal(sent[0].init.method, 'PUT')
  assert.deepEqual(body(sent[0]), { enabled: false }, 'no expected_enabled member at all')
})

test('setRoutingRuleEnabled carries the caller-seen state as expected_enabled, false included', async () => {
  installFetch(csrfAware(() => ({ status: 200, body: { status: 'ok' } })))
  await setRoutingRuleEnabled('r1', false, { expectedEnabled: true })
  await setRoutingRuleEnabled('r1', false, { expectedEnabled: false })
  const sent = enableCalls()
  assert.deepEqual(body(sent[0]), { enabled: false, expected_enabled: true })
  assert.deepEqual(body(sent[1]), { enabled: false, expected_enabled: false }, 'false is an assertion, not "absent"')
})

test('setRoutingRuleEnabled still forwards the audit header alongside the expectation', async () => {
  installFetch(csrfAware(() => ({ status: 200, body: { status: 'ok' } })))
  await setRoutingRuleEnabled('r1', true, { expectedEnabled: false, headers: { 'X-Audit-Reason': 'why' } })
  const sent = enableCalls()
  assert.equal(new Headers(sent[0].init.headers).get('X-Audit-Reason'), 'why')
  assert.deepEqual(body(sent[0]), { enabled: true, expected_enabled: false })
})

test('a server 409 on an asserted toggle rejects once, carrying the conflict on the error', async () => {
  installFetch(csrfAware(() => ({
    status: 409,
    body: { error: 'conflict', current: { id: 'r1', enabled: true } },
  })))
  let thrown: unknown
  await assert.rejects(
    () => setRoutingRuleEnabled('r1', false, { expectedEnabled: false }),
    (err: unknown) => { thrown = err; return err instanceof ApiError && err.status === 409 },
    'a stale expectation must reject — never a silent success',
  )
  // The conflict envelope rides the real transport error: a caller that
  // needs the rule's current state reads it from there.
  assert.equal((thrown as ApiError).code, 'conflict')
  assert.deepEqual(JSON.parse((thrown as ApiError).body ?? 'null'), { error: 'conflict', current: { id: 'r1', enabled: true } })
  assert.equal(enableCalls().length, 1, 'no retry, no second write after a conflict')
})

test('a non-409 failure rejects with its own status', async () => {
  installFetch(csrfAware(() => ({ status: 500, body: { error: 'boom' } })))
  let thrown: unknown
  await assert.rejects(
    () => setRoutingRuleEnabled('r1', false, { expectedEnabled: false }),
    (err: unknown) => { thrown = err; return err instanceof ApiError },
  )
  assert.equal((thrown as ApiError).status, 500)
  assert.equal(enableCalls().length, 1)
})

test('a 501 on an asserted toggle rejects once — never downgraded to the unconditional write', async () => {
  // A store without the compare-and-set capability answers 501 to any
  // expected_enabled. Replaying without the assertion would apply a blind
  // write the caller never asked for.
  installFetch(csrfAware(() => ({ status: 501, body: { error: 'internal server error' } })))
  let thrown: unknown
  await assert.rejects(
    () => setRoutingRuleEnabled('r1', false, { expectedEnabled: true }),
    (err: unknown) => { thrown = err; return err instanceof ApiError && err.status === 501 },
    'an unsupported precondition must reject — never a fallback to the plain toggle',
  )
  const sent = enableCalls()
  assert.equal(sent.length, 1, 'exactly one request: no replay and no unconditional retry')
  assert.deepEqual(body(sent[0]), { enabled: false, expected_enabled: true }, 'the one request kept its precondition')
  assert.equal((thrown as ApiError).status, 501)
})

test('a 501 on the plain toggle rejects the same way', async () => {
  installFetch(csrfAware(() => ({ status: 501, body: { error: 'internal server error' } })))
  await assert.rejects(
    () => setRoutingRuleEnabled('r1', false),
    (err: unknown) => err instanceof ApiError && err.status === 501,
  )
  assert.equal(enableCalls().length, 1)
})
