// Agent-key delegation client wire contract: URLs, methods, bodies and
// envelopes transcribed from the server sources, never read from the wrapper.

import { test, afterEach } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  delegateAgentKey, issueAgentKeyDelegation, listAgentKeyDelegations,
  listAgentKeys, revokeAgentKey, revokeAgentKeyDelegation,
  MAX_DELEGATE_TTL_SECONDS, MAX_DELEGATION_TTL_SECONDS,
  type AgentKey, type DelegatedAgentKeyResponse, type PrincipalDelegation,
} from './agentKeys.ts'
import { postJSON } from './http.ts'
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
    ? { status: 200, body: { csrf_token: 'tok-ak43' } }
    : handler(call))
}

function bodyOf(call: Call | undefined): Record<string, unknown> {
  assert.ok(call, 'the request was sent')
  return JSON.parse(String(call.init.body)) as Record<string, unknown>
}

function headerOf(call: Call, name: string): string | null {
  return (call.init.headers as Headers | undefined)?.get(name) ?? null
}

function urlOf(call: Call | undefined): URL {
  assert.ok(call, 'the request was sent')
  return new URL(call.url, 'http://server')
}

// The transport leaves the verb of a read implicit on the wire.
function methodOf(call: Call): string {
  return call.init.method ?? 'GET'
}

// RequireOrgPermission (roles_authz.go) for a NON-root caller, transcribed:
// the target org is the ?org_id= query, else the X-Yabanin-Org-Id header —
// the body is never consulted — and no org is a 400 before any handler runs.
function nonRootGate(handler: Handler): Handler {
  return call => {
    const url = urlOf(call)
    const org = url.searchParams.get('org_id') || headerOf(call, 'X-Yabanin-Org-Id')
    if (url.pathname.startsWith('/api/agent-keys') && !org) {
      return { status: 400, body: { error: 'org target required' } }
    }
    return handler(call)
  }
}

// Predicate for assert.rejects: the transport surfaced a server rejection
// verbatim (status, the server's error text as code and inside the message).
function isApiError(status: number, serverText: string): (err: unknown) => boolean {
  return (err: unknown) => {
    assert.ok(err instanceof ApiError, `expected ApiError, got ${String(err)}`)
    assert.equal(err.status, status)
    assert.equal(err.code, serverText)
    assert.ok(err.message.includes(serverText), 'the surfaced message carries the server text')
    return true
  }
}

// The server's 201 document for a delegated child key.
const DELEGATED_KEY: DelegatedAgentKeyResponse = {
  key: 'yag-child-secret-shown-once',
  key_id: 'ak-child-1',
  name: 'child-etl',
  org_id: 'org-43',
  parent_agent: 'ak-parent',
  active: true,
  expires_at: '2026-12-30T00:00:00Z',
  daily_limit_cents: 2500,
  mcp_grants: ['search', 'web'],
}

// A live delegation row exactly as the server serializes it: revoked_at is
// absent (omitempty on a nil stamp); expires_at/created_at are always present.
const LIVE_DELEGATION: PrincipalDelegation = {
  id: 'dlg-1',
  org_id: 'org-43',
  grantor_type: 'admin',
  grantor_id: 'user-7',
  subject_type: 'agent',
  subject_id: 'ak-9',
  permissions: ['analytics.read', 'audit.read'],
  expires_at: '2026-12-14T00:00:00Z',
  created_at: '2026-11-30T00:00:00Z',
}

const REVOKED_DELEGATION: PrincipalDelegation = {
  ...LIVE_DELEGATION,
  id: 'dlg-0',
  revoked_at: '2026-12-01T00:00:00Z',
}

const ROOT_KEY: AgentKey = {
  id: 'ak-1', org_id: 'org-43', name: 'root-etl', active: true, created_at: '2026-11-01T00:00:00Z',
}

// Every delegation mutation names its org in the query: that is what the
// org-permission gate reads (root alone passes without one).
const DELEGATE_URL = '/api/agent-keys/delegate?org_id=org-43'
const LIST_URL = '/api/agent-keys/ak-9/delegations?org_id=org-43'
const ISSUE_URL = '/api/agent-keys/ak-9/delegations?org_id=org-43'
const REVOKE_URL = '/api/agent-keys/ak-9/delegations/dlg-1/revoke?org_id=org-43'
// The key revoke carries the same org scope.
const REVOKE_KEY_URL = '/api/agent-keys/ak-child-1/revoke?org_id=org-43'
// The chain list GET shares ISSUE_URL, so a call is identified by verb too.
const posts = (url: string): Call[] => calls.filter(c => c.url === url && c.init.method === 'POST')
const delegateCalls = (): number => posts(DELEGATE_URL).length
const issueCalls = (): number => posts(ISSUE_URL).length
const revokeCalls = (): number => posts(REVOKE_URL).length

afterEach(() => {
  globalThis.fetch = realFetch
  resetCsrf()
})

// ── POST /api/agent-keys/delegate ──────────────────────────────────────────

test('delegateAgentKey POSTs the delegate body with the CSRF token and returns the 201 document', async () => {
  installFetch(csrfAware(call => {
    assert.equal(call.url, DELEGATE_URL)
    assert.equal(call.init.method, 'POST')
    assert.equal(headerOf(call, 'X-CSRF-Token'), 'tok-ak43')
    assert.deepEqual(bodyOf(call), {
      parent_agent: 'ak-parent',
      name: 'child-etl',
      ttl: 30 * 86400,
      budget_caps: 2500,
      mcp_grants: ['search', 'web'],
      org_id: 'org-43',
    })
    return { status: 201, body: DELEGATED_KEY }
  }))
  const resp = await delegateAgentKey('org-43', {
    parentAgent: 'ak-parent',
    name: 'child-etl',
    ttlSeconds: 30 * 86400,
    budgetCents: 2500,
    mcpGrants: ['search', 'web'],
  })
  assert.deepEqual(resp, DELEGATED_KEY)
})

test('delegateAgentKey omits budget_caps entirely when no budget is requested', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: { ...DELEGATED_KEY, daily_limit_cents: null } })))
  await delegateAgentKey('org-43', {
    parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400,
  })
  const body = bodyOf(posts(DELEGATE_URL)[0])
  assert.equal(Object.hasOwn(body, 'budget_caps'), false, 'an unset cap must not be sent as 0 or null')
  assert.deepEqual(body.mcp_grants, [], 'an unselected grant list is sent as []')
})

test('delegateAgentKey surfaces the server 400 that names the rejected field', async () => {
  // The wrapper bounds numbers, not names: a missing name is the server's to refuse.
  installFetch(csrfAware(() => ({ status: 400, body: { error: 'name is required' } })))
  await assert.rejects(
    delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: '', ttlSeconds: 86400 }),
    isApiError(400, 'name is required'),
  )
})

test('delegateAgentKey surfaces the cross-org parent 403 and the headroom 409, each without a resend', async () => {
  installFetch(csrfAware(() => ({ status: 403, body: { error: 'parent agent is not in this organization' } })))
  await assert.rejects(
    delegateAgentKey('org-43', { parentAgent: 'ak-foreign', name: 'child-etl', ttlSeconds: 86400 }),
    isApiError(403, 'parent agent is not in this organization'),
  )
  assert.equal(delegateCalls(), 1)
  installFetch(csrfAware(() => ({ status: 409, body: { error: "delegated daily limit exceeds the parent's remaining headroom" } })))
  await assert.rejects(
    delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400, budgetCents: 1 }),
    isApiError(409, "delegated daily limit exceeds the parent's remaining headroom"),
  )
  assert.equal(delegateCalls(), 1, 'a rejected mutation fires once')
})

test('a delegate 500 is surfaced once — the outcome is unknown, so nothing is resent', async () => {
  installFetch(csrfAware(() => ({ status: 500, body: { error: 'internal server error' } })))
  await assert.rejects(
    delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400 }),
    isApiError(500, 'internal server error'),
  )
  assert.equal(delegateCalls(), 1)
})

test('the child secret never rides a URL and the delegate mutation fires exactly once', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  await delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400 })
  assert.equal(delegateCalls(), 1)
  assert.equal(calls.some(c => c.url.includes(DELEGATED_KEY.key)), false)
})

test('a sub-day TTL and the largest exact cap are sent as they are', async () => {
  installFetch(csrfAware(call => {
    assert.deepEqual(bodyOf(call), {
      parent_agent: 'ak-parent', name: 'child-etl', ttl: 3600,
      budget_caps: Number.MAX_SAFE_INTEGER, mcp_grants: [], org_id: 'org-43',
    })
    return { status: 201, body: DELEGATED_KEY }
  }))
  await delegateAgentKey('org-43', {
    parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 3600, budgetCents: Number.MAX_SAFE_INTEGER,
  })
})

// ── Wire numbers are validated before a request exists ────────────────────
//
// The server decodes budget_caps as *int64 and reads nil as "no cap", while
// JSON carries Infinity and NaN as null: an unvalidated cap can turn into a
// cap-less child. The wrapper refuses every number that is not an exact
// positive integer before the first fetch — not even the CSRF token loads.

// Every value but the last is a `number`; null is the runtime shape an
// untyped caller can still produce for "unset".
const UNSAFE_NUMBERS: unknown[] = [Infinity, -Infinity, NaN, 0, -1, 1.5, Number.MAX_SAFE_INTEGER + 1, 1e21, 1e307, null]

test('a cap that is not an exact positive integer is refused before any request', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  for (const budgetCents of UNSAFE_NUMBERS) {
    await assert.rejects(
      delegateAgentKey('org-43', {
        parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 3600, budgetCents: budgetCents as number,
      }),
      { message: 'budget_caps must be a positive integer' },
      `budget_caps ${String(budgetCents)} must be refused`,
    )
  }
  assert.equal(calls.length, 0, 'nothing reached the wire — not even the CSRF token')
})

test('a TTL that is not an exact positive integer is refused before any request, on both routes', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  for (const ttlSeconds of UNSAFE_NUMBERS) {
    await assert.rejects(
      delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: ttlSeconds as number }),
      { message: 'ttl must be a positive integer' },
      `ttl ${String(ttlSeconds)} must be refused`,
    )
    await assert.rejects(
      issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: ttlSeconds as number }),
      { message: 'ttl_seconds must be a positive integer' },
      `ttl_seconds ${String(ttlSeconds)} must be refused`,
    )
  }
  assert.equal(calls.length, 0, 'nothing reached the wire — not even the CSRF token')
})

// ── TTL route maxima, enforced before a request exists ────────────────────
//
// 2,592,000 s (30 days) on the delegation route, 7,776,000 s (90 days) on
// the delegate route: adminstore.MaxPrincipalDelegationTTL and the delegate
// handler's maxTTLSeconds, both pinned to the Go sources by
// agentDelegationModel.test.ts.

const TOO_LONG = [Number.MAX_SAFE_INTEGER, 1e15]

test('issueAgentKeyDelegation sends the exact 30-day maximum and refuses one second more before any request', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: LIVE_DELEGATION })))
  await issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: 2592000 })
  assert.equal(bodyOf(posts(ISSUE_URL)[0]).ttl_seconds, 2592000, 'the bound itself is a valid request')
  const sent = calls.length
  for (const ttlSeconds of [2592001, ...TOO_LONG]) {
    await assert.rejects(
      issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds }),
      { message: 'ttl_seconds must be a positive integer of at most 2592000 seconds' },
      `ttl_seconds ${ttlSeconds}`,
    )
  }
  assert.equal(calls.length, sent, 'each refused value made 0 fetch calls — not even the CSRF load')
})

test('delegateAgentKey sends the exact 90-day maximum — past the smaller 30-day bound — and refuses one second more before any request', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  await delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 2592001 })
  await delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 7776000 })
  assert.deepEqual(posts(DELEGATE_URL).map(c => bodyOf(c).ttl), [2592001, 7776000])
  const sent = calls.length
  for (const ttlSeconds of [7776001, ...TOO_LONG]) {
    await assert.rejects(
      delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds }),
      { message: 'ttl must be a positive integer of at most 7776000 seconds' },
      `ttl ${ttlSeconds}`,
    )
  }
  assert.equal(calls.length, sent, 'each refused value made 0 fetch calls — not even the CSRF load')
})

test('the two route maxima are the server\'s, in seconds', () => {
  assert.equal(MAX_DELEGATION_TTL_SECONDS, 2592000)
  assert.equal(MAX_DELEGATE_TTL_SECONDS, 7776000)
})

test('hazard reproduction: a safe integer can wrap past the server\'s duration comparison — the wrapper never lets one leave', async () => {
  // delegations.go multiplies the seconds into a signed duration BEFORE it
  // compares; that is why the bound lives here too, not only on the server.
  assert.match(
    goFunc(serverSource('services/admin/handlers/delegations.go'), 'func (h *AdminHandlers) IssuePrincipalDelegation()'),
    /ttl := time\.Duration\(req\.TTLSeconds\) \* time\.Second\s+if ttl > adminstore\.MaxPrincipalDelegationTTL \{/,
  )
  // 2^64 / 1e9, rounded up: times 1e9 it is 2^64 + 290,448,384 — a positive
  // duration inside the 30-day bound, as a signed 64-bit product.
  const wrapping = 18446744074
  assert.equal(BigInt.asIntN(64, BigInt(wrapping) * 10n ** 9n), 290448384n)
  // Sent raw, the number is an ordinary JSON integer the server would accept.
  installFetch(csrfAware(() => ({ status: 201, body: LIVE_DELEGATION })))
  await postJSON(ISSUE_URL.slice('/api'.length), { org_id: 'org-43', permissions: ['audit.read'], ttl_seconds: wrapping }, 'POST')
  assert.equal(bodyOf(posts(ISSUE_URL)[0]).ttl_seconds, wrapping)
  installFetch(csrfAware(() => ({ status: 201, body: LIVE_DELEGATION })))
  await assert.rejects(
    issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: wrapping }),
    { message: 'ttl_seconds must be a positive integer of at most 2592000 seconds' },
  )
  assert.equal(calls.length, 0, 'the wrapper refused it before any request')
})

test('hazard reproduction: sent raw, an overflowing cap reaches the wire as null, the cap-less shape the server accepts', async () => {
  // The same transport without the wrapper's guard: what 1e307 becomes.
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  await postJSON(
    '/agent-keys/delegate?org_id=org-43',
    { parent_agent: 'ak-parent', name: 'child-etl', ttl: 3600, budget_caps: Math.round(Number('1e307') * 100), org_id: 'org-43' },
    'POST',
  )
  const body = bodyOf(posts(DELEGATE_URL)[0])
  assert.equal(Object.hasOwn(body, 'budget_caps'), true, 'the key is present — not absent by omission')
  assert.equal(body.budget_caps, null, 'JSON carries Infinity as null')
  // …and the server reads exactly that as a delegation without a cap: the
  // field is a pointer, the positivity rule applies only when it is set,
  // and the cap-less delegation takes the legacy single-insert path.
  const handler = goFunc(serverSource('services/admin/handlers/agentkeys.go'), 'func (h *AdminHandlers) CreateDelegatedAgentKey()')
  assert.match(handler, /BudgetCents\s+\*int64\s+`json:"budget_caps"`/)
  assert.match(handler, /if req\.BudgetCents != nil && \*req\.BudgetCents <= 0 \{/)
  assert.match(handler, /if req\.BudgetCents != nil \{\s+ds := h\.delegationBudget\(\)/)
})

// ── GET /api/agent-keys ────────────────────────────────────────────────────

test('listAgentKeys unwraps the {"data": [...]} envelope and reads anything else as empty', async () => {
  installFetch(call => {
    assert.equal(call.url, '/api/agent-keys?org_id=org-43')
    return { status: 200, body: { data: [ROOT_KEY] } }
  })
  assert.deepEqual(await listAgentKeys('org-43'), [ROOT_KEY])
  // An org without keys answers "data": null (a nil Go slice serializes as null).
  installFetch(() => ({ status: 200, body: { data: null } }))
  assert.deepEqual(await listAgentKeys('org-43'), [])
  installFetch(() => ({ status: 200, body: [ROOT_KEY] }))
  assert.deepEqual(await listAgentKeys('org-43'), [ROOT_KEY], 'a bare array is accepted')
  installFetch(() => ({ status: 200, body: { data: { id: 'not-a-row' } } }))
  assert.deepEqual(await listAgentKeys('org-43'), [], 'a junk body is an honest empty, never fake rows')
})

test('listAgentKeys keeps the caller signal connected to the wire while the read is in flight', async () => {
  const controller = new AbortController()
  let wireSignal: AbortSignal | null | undefined
  let respond!: () => void
  const response = new Promise<void>(resolve => { respond = resolve })
  globalThis.fetch = (async (_url: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    wireSignal = init?.signal
    await response
    return {
      ok: true, status: 200, statusText: '', json: async () => ({ data: [] }), text: async () => '{}',
    } as unknown as Response
  }) as typeof fetch

  const pending = listAgentKeys('org-43', { signal: controller.signal })
  assert.ok(wireSignal instanceof AbortSignal, 'the read carries a wire signal')
  assert.equal(wireSignal.aborted, false)
  controller.abort()
  assert.equal(wireSignal.aborted, true, 'a caller abort (scope switch) reaches the in-flight read')
  respond()
  await pending
})

// ── POST /api/agent-keys/{id}/revoke?org_id= ───────────────────────────────

test('revokeAgentKey POSTs the org-scoped revoke route: an empty JSON body, the CSRF token, the operator reason', async () => {
  installFetch(csrfAware(call => {
    assert.equal(call.url, REVOKE_KEY_URL)
    assert.equal(call.init.method, 'POST')
    assert.deepEqual(bodyOf(call), {}, 'the revoke handler reads no body')
    assert.equal(headerOf(call, 'X-CSRF-Token'), 'tok-ak43')
    assert.equal(headerOf(call, 'X-Audit-Reason'), 'offboarding')
    return { status: 200, body: { status: 'revoked' } }
  }))
  await revokeAgentKey('ak-child-1', 'org-43', { headers: { 'X-Audit-Reason': 'offboarding' } })
  assert.equal(posts(REVOKE_KEY_URL).length, 1, 'the revoke fires exactly once')
})

test('a non-root caller clears the org gate on the key revoke because the org rides the query', async () => {
  installFetch(csrfAware(nonRootGate(() => ({ status: 200, body: { status: 'revoked' } }))))
  await revokeAgentKey('ak-child-1', 'org-43')
  assert.equal(posts(REVOKE_KEY_URL).length, 1)
})

test('negative control: the historical query-less revoke is refused by the gate — 400 "org target required", no resend', async () => {
  installFetch(csrfAware(nonRootGate(() => ({ status: 200, body: { status: 'revoked' } }))))
  // The shape the gate must refuse: the key id alone, no org anywhere.
  await assert.rejects(postJSON('/agent-keys/ak-child-1/revoke', {}, 'POST'), isApiError(400, 'org target required'))
  assert.equal(posts('/api/agent-keys/ak-child-1/revoke').length, 1, 'a 400 is a real refusal, not a CSRF replay')
})

test('revokeAgentKey encodes the key id and the org so neither can escape its segment or query', async () => {
  installFetch(csrfAware(call => {
    assert.equal(call.url, '/api/agent-keys/ak%2F1/revoke?org_id=org%2043')
    return { status: 200, body: { status: 'revoked' } }
  }))
  await revokeAgentKey('ak/1', 'org 43')
})

// ── GET /api/agent-keys/{id}/delegations ───────────────────────────────────

test('listAgentKeyDelegations GETs the chain route with org_id and unwraps the envelope', async () => {
  installFetch(call => {
    assert.equal(call.url, '/api/agent-keys/ak-9/delegations?org_id=org-43')
    assert.equal(call.init.method, undefined, 'the list read is a plain GET')
    return { status: 200, body: { data: [REVOKED_DELEGATION, LIVE_DELEGATION] } }
  })
  const rows = await listAgentKeyDelegations('ak-9', 'org-43')
  assert.deepEqual(rows, [REVOKED_DELEGATION, LIVE_DELEGATION])
  assert.equal(Object.hasOwn(rows[1], 'revoked_at'), false, 'a live row carries no revoked_at key')

  installFetch(() => ({ status: 200, body: { data: [] } }))
  assert.deepEqual(await listAgentKeyDelegations('ak-9', 'org-43'), [])
  for (const body of [
    null,
    { items: [] },
    { data: null },
    { data: { id: 'not-a-row' } },
    { data: [null] },
    { data: [{ ...LIVE_DELEGATION, permissions: 'not-an-array' }] },
  ]) {
    installFetch(() => ({ status: 200, body }))
    await assert.rejects(
      listAgentKeyDelegations('ak-9', 'org-43'),
      /Invalid agent-key delegation list response/,
      `malformed 2xx body is an error: ${JSON.stringify(body)}`,
    )
  }
})

test('listAgentKeyDelegations surfaces the 404 of a key the caller cannot see', async () => {
  installFetch(() => ({ status: 404, body: { error: 'agent key not found' } }))
  await assert.rejects(listAgentKeyDelegations('ak-foreign', 'org-43'), isApiError(404, 'agent key not found'))
})

// ── POST /api/agent-keys/{id}/delegations ──────────────────────────────────

test('issueAgentKeyDelegation POSTs the issue body; an unselected subject type stays absent for the server default', async () => {
  installFetch(csrfAware(call => {
    assert.equal(call.url, ISSUE_URL)
    assert.equal(call.init.method, 'POST')
    assert.deepEqual(bodyOf(call), {
      org_id: 'org-43',
      permissions: ['analytics.read', 'audit.read'],
      ttl_seconds: 14 * 86400,
    })
    return { status: 201, body: LIVE_DELEGATION }
  }))
  const issued = await issueAgentKeyDelegation('ak-9', 'org-43', {
    permissions: ['analytics.read', 'audit.read'],
    ttlSeconds: 14 * 86400,
  })
  assert.deepEqual(issued, LIVE_DELEGATION)
})

test('issueAgentKeyDelegation passes subject_type through when the caller selects CI', async () => {
  installFetch(csrfAware(call => {
    assert.deepEqual(bodyOf(call), {
      org_id: 'org-43', permissions: ['lineage.read'], ttl_seconds: 86400, subject_type: 'ci',
    })
    return { status: 201, body: { ...LIVE_DELEGATION, subject_type: 'ci' } }
  }))
  const issued = await issueAgentKeyDelegation('ak-9', 'org-43', {
    permissions: ['lineage.read'], ttlSeconds: 86400, subjectType: 'ci',
  })
  assert.equal(issued.subject_type, 'ci')
})

test('issueAgentKeyDelegation surfaces the not-held-permission 403 and the revoked-key 409, without a resend', async () => {
  installFetch(csrfAware(() => ({ status: 403, body: { error: 'cannot delegate a permission you do not hold: audit.read' } })))
  await assert.rejects(
    issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: 86400 }),
    isApiError(403, 'cannot delegate a permission you do not hold: audit.read'),
  )
  installFetch(csrfAware(() => ({ status: 409, body: { error: 'agent key is revoked' } })))
  await assert.rejects(
    issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: 86400 }),
    isApiError(409, 'agent key is revoked'),
  )
  assert.equal(issueCalls(), 1)
})

// ── Org scope on the wire (the RequireOrgPermission gate) ──────────────────

test('the org id is percent-encoded in the query exactly once and decodes back to the body org_id', async () => {
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  const org = 'org 43&x=1'
  await delegateAgentKey(org, { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400 })
  await issueAgentKeyDelegation('ak/9', org, { permissions: ['audit.read'], ttlSeconds: 86400 })
  const delegate = calls.find(c => c.url === '/api/agent-keys/delegate?org_id=org%2043%26x%3D1')
  const issue = calls.find(c => c.url === '/api/agent-keys/ak%2F9/delegations?org_id=org%2043%26x%3D1')
  for (const call of [delegate, issue]) {
    // The handler 403s a non-root caller whose body org differs from the
    // gate's, so the decoded query must equal the body value byte for byte.
    assert.equal(urlOf(call).searchParams.get('org_id'), org)
    assert.equal(bodyOf(call).org_id, org)
  }
})

test('a non-root caller clears the org gate on delegate and issue because the org rides the query', async () => {
  installFetch(csrfAware(nonRootGate(() => ({ status: 201, body: DELEGATED_KEY }))))
  const child = await delegateAgentKey('org-43', {
    parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400,
  })
  assert.equal(child.key_id, DELEGATED_KEY.key_id)
  installFetch(csrfAware(nonRootGate(() => ({ status: 201, body: LIVE_DELEGATION }))))
  const issued = await issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: 86400 })
  assert.equal(issued.id, LIVE_DELEGATION.id)
})

test('negative control: the org in the body alone never clears the gate — 400 "org target required", no resend', async () => {
  installFetch(csrfAware(nonRootGate(() => ({ status: 201, body: LIVE_DELEGATION }))))
  // The shape the gate must refuse: a query-less URL with the org only in the
  // body, sent through the same transport.
  await assert.rejects(
    postJSON(
      '/agent-keys/ak-9/delegations',
      { org_id: 'org-43', permissions: ['audit.read'], ttl_seconds: 86400 },
      'POST',
    ),
    isApiError(400, 'org target required'),
  )
  assert.equal(posts('/api/agent-keys/ak-9/delegations').length, 1, 'a 400 is a real rejection, not a CSRF replay')
})

test('an empty org is sent as an empty scope and refused by the gate — it is never defaulted to another org', async () => {
  installFetch(csrfAware(nonRootGate(() => ({ status: 201, body: LIVE_DELEGATION }))))
  await assert.rejects(
    issueAgentKeyDelegation('ak-9', '', { permissions: ['audit.read'], ttlSeconds: 86400 }),
    isApiError(400, 'org target required'),
  )
  const sent = posts('/api/agent-keys/ak-9/delegations?org_id=')[0]
  assert.equal(bodyOf(sent).org_id, '')
})

// ── POST /api/agent-keys/{id}/delegations/{delegationID}/revoke ────────────

test('revokeAgentKeyDelegation POSTs the revoke route: org scope in the query, an empty JSON body, the CSRF token', async () => {
  installFetch(csrfAware(call => {
    assert.equal(call.url, REVOKE_URL)
    assert.equal(call.init.method, 'POST')
    assert.deepEqual(bodyOf(call), {})
    assert.equal(headerOf(call, 'X-CSRF-Token'), 'tok-ak43')
    return { status: 200, body: { status: 'revoked' } }
  }))
  await revokeAgentKeyDelegation('ak-9', 'dlg-1', 'org-43')
  assert.equal(revokeCalls(), 1, 'the revoke mutation fires exactly once')
})

test('revokeAgentKeyDelegation forwards the operator reason as X-Audit-Reason', async () => {
  installFetch(csrfAware(call => {
    assert.equal(headerOf(call, 'X-Audit-Reason'), 'offboarding reviewer')
    return { status: 200, body: { status: 'revoked' } }
  }))
  await revokeAgentKeyDelegation('ak-9', 'dlg-1', 'org-43', {
    headers: { 'X-Audit-Reason': 'offboarding reviewer' },
  })
})

test('revokeAgentKeyDelegation surfaces the grantor-or-root 403 and the unknown-delegation 404, never as a replay', async () => {
  installFetch(csrfAware(() => ({ status: 403, body: { error: 'only the grantor or the platform root can revoke a delegation' } })))
  await assert.rejects(
    revokeAgentKeyDelegation('ak-9', 'dlg-1', 'org-43'),
    isApiError(403, 'only the grantor or the platform root can revoke a delegation'),
  )
  assert.equal(revokeCalls(), 1, 'a 403 with a JSON body is a real rejection, not a stale CSRF token')

  installFetch(csrfAware(() => ({ status: 404, body: { error: 'delegation not found' } })))
  await assert.rejects(revokeAgentKeyDelegation('ak-9', 'dlg-1', 'org-43'), isApiError(404, 'delegation not found'))
  assert.equal(revokeCalls(), 1)
})

test('key, delegation and org ids are encoded so they cannot escape their path segment or query', async () => {
  installFetch(csrfAware(call => {
    assert.equal(call.url, '/api/agent-keys/ak%2F9/delegations/dlg%3Fx%3D1/revoke?org_id=org%2043')
    return { status: 200, body: { status: 'revoked' } }
  }))
  await revokeAgentKeyDelegation('ak/9', 'dlg?x=1', 'org 43')
})

// ── Server-source pins ─────────────────────────────────────────────────────
//
// The behavioral tests above transcribe the wire by hand; these re-read the
// server so a renamed route, a moved org gate or a renamed body field cannot
// leave that transcription quietly stale.

const here = dirname(fileURLToPath(import.meta.url))
const serverSource = (rel: string): string => readFileSync(join(here, '../../../../', rel), 'utf8')

// handler name → {method, path} from the agent-keys router registrations.
function agentKeyRoutes(): Map<string, { method: string; path: string }> {
  const routes = new Map<string, { method: string; path: string }>()
  const pattern = /agentKeys\.(Get|Post|Put|Delete)\("([^"]+)",\s*h\.(\w+)\(\)\)/g
  for (const m of serverSource('services/admin/handlers/router_keys.go').matchAll(pattern)) {
    routes.set(m[3], { method: m[1].toUpperCase(), path: m[2] })
  }
  return routes
}

function goStructJsonTags(block: string | undefined, what: string): string[] {
  assert.ok(block, `the server still declares ${what}`)
  return [...block.matchAll(/json:"([a-z_]+)(?:,omitempty)?"/g)].map(m => m[1])
}

// The source of one top-level Go function: its signature through the first
// column-0 closing brace (gofmt indents every nested block).
function goFunc(src: string, signature: string): string {
  const start = src.indexOf(signature)
  assert.ok(start >= 0, `the server still declares ${signature}`)
  return src.slice(start, src.indexOf('\n}\n', start) + 3)
}

test('every route the delegation client calls is registered under that exact method and path', () => {
  const routes = agentKeyRoutes()
  const expected: Array<[string, string, string]> = [
    ['CreateDelegatedAgentKey', 'POST', '/api/agent-keys/delegate'],
    ['ListAgentKeys', 'GET', '/api/agent-keys'],
    ['IssuePrincipalDelegation', 'POST', '/api/agent-keys/{id}/delegations'],
    ['ListPrincipalDelegations', 'GET', '/api/agent-keys/{id}/delegations'],
    ['RevokePrincipalDelegation', 'POST', '/api/agent-keys/{id}/delegations/{delegationID}/revoke'],
  ]
  for (const [handler, method, path] of expected) {
    assert.deepEqual(routes.get(handler), { method, path }, `${handler} moved on the server`)
  }
})

test('the URLs the client builds are the registered routes with the path params substituted and the org in the query', async () => {
  const routes = agentKeyRoutes()
  // One document satisfies every reader below: a list reads "data", the
  // mutations return their body unchecked.
  installFetch(csrfAware(() => ({ status: 200, body: { data: [], status: 'revoked' } })))
  await listAgentKeyDelegations('ak-9', 'org-43')
  await issueAgentKeyDelegation('ak-9', 'org-43', { permissions: ['audit.read'], ttlSeconds: 86400 })
  await delegateAgentKey('org-43', { parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400 })
  await revokeAgentKeyDelegation('ak-9', 'dlg-1', 'org-43')
  await revokeAgentKey('ak-child-1', 'org-43')
  const read = (url: string): Call | undefined => calls.find(c => c.url === url && c.init.method === undefined)
  const sent: Array<[Call | undefined, string, string, string]> = [
    [read(LIST_URL), 'ListPrincipalDelegations', 'ak-9', ''],
    [posts(ISSUE_URL)[0], 'IssuePrincipalDelegation', 'ak-9', ''],
    [posts(DELEGATE_URL)[0], 'CreateDelegatedAgentKey', '', ''],
    [posts(REVOKE_URL)[0], 'RevokePrincipalDelegation', 'ak-9', 'dlg-1'],
    [posts(REVOKE_KEY_URL)[0], 'RevokeAgentKey', 'ak-child-1', ''],
  ]
  for (const [call, handler, id, delegationID] of sent) {
    const url = urlOf(call)
    const route = routes.get(handler)
    assert.ok(route, `${handler} is still registered`)
    assert.equal(methodOf(call), route.method, `${handler} is reached with its registered verb`)
    assert.equal(url.pathname, route.path.replace('{id}', id).replace('{delegationID}', delegationID), `${handler} moved on the server`)
    assert.equal(url.searchParams.get('org_id'), 'org-43', `${handler} is reached with the org in the query`)
    assert.equal(url.searchParams.size, 1, 'org_id is the only query parameter')
  }
})

test('the agent-keys routes are gated by RequireOrgPermission, which takes the org from the query and never the body', () => {
  assert.match(
    serverSource('services/admin/handlers/router_keys.go'),
    /agentKeys := protected\.With\(h\.RequireOrgPermission\(adminstore\.PermAgentKeysManage\)\)/,
    'the delegation routes left the org-permission gate',
  )
  const authz = serverSource('services/admin/handlers/roles_authz.go')
  const resolve = goFunc(authz, 'func targetOrgID(')
  assert.match(resolve, /r\.URL\.Query\(\)\.Get\("org_id"\)/)
  assert.doesNotMatch(resolve, /r\.Body/, 'the org is never resolved from the request body')
  const gate = goFunc(authz, 'func (h *AdminHandlers) RequireOrgPermission(')
  assert.match(gate, /if isRoot\(r\) \{\s*next\.ServeHTTP\(w, r\)\s*return/, 'root passes before any org is resolved')
  assert.match(gate, /orgID == "" \{\s*writeJSON\(w, http\.StatusBadRequest, apiError\{Error: "org target required"\}\)/)
})

test('requireOrgScope is why delegate and issue carry the org twice: root reads it from the body, a non-root body org must equal the gate scope', () => {
  const scope = goFunc(serverSource('services/admin/handlers/authz.go'), 'func (h *AdminHandlers) requireOrgScope(')
  assert.match(scope, /if isRoot\(r\) \{\s*if providedOrg == "" \{\s*writeJSON\(w, http\.StatusBadRequest, apiError\{Error: "org_id is required"\}\)/)
  assert.match(scope, /providedOrg != "" && providedOrg != scope \{\s*writeJSON\(w, http\.StatusForbidden/)
  const handlers: Array<[string, string]> = [
    ['services/admin/handlers/agentkeys.go', 'func (h *AdminHandlers) CreateDelegatedAgentKey()'],
    ['services/admin/handlers/delegations.go', 'func (h *AdminHandlers) IssuePrincipalDelegation()'],
  ]
  for (const [file, handler] of handlers) {
    assert.match(
      goFunc(serverSource(file), handler),
      /orgID := h\.requireOrgScope\(w, r, req\.OrgID, adminstore\.PermAgentKeysManage\)/,
      `${handler} no longer scopes the mutation by the body org`,
    )
  }
})

test('the key revoke is registered under the org gate and reaches only a key inside the caller\'s scope', () => {
  assert.deepEqual(agentKeyRoutes().get('RevokeAgentKey'), { method: 'POST', path: '/api/agent-keys/{id}/revoke' })
  const keys = serverSource('services/admin/handlers/agentkeys.go')
  assert.match(
    goFunc(keys, 'func (h *AdminHandlers) RevokeAgentKey()'),
    /key, ok := h\.agentKeyVisible\(w, r, id\)/,
    'the revoke loads its key through the visibility check',
  )
  assert.match(goFunc(keys, 'func (h *AdminHandlers) agentKeyVisible('), /if h\.resourceHidden\(w, r, key\.OrgID\) \{/)
  const hidden = goFunc(serverSource('services/admin/handlers/authz.go'), 'func (h *AdminHandlers) resourceHidden(')
  assert.match(hidden, /if !sessionNonRoot\(r\) \{\s+return false/, 'root reaches every org')
  assert.match(
    hidden,
    /resourceOrg != scope \{\s+writeJSON\(w, http\.StatusNotFound, apiError\{Error: "not found"\}\)/,
    'a key outside the request scope is the same 404 as a missing one',
  )
})

test('a parent key of another org is hidden (404) for an org admin before the root-only "not in this organization" 403', () => {
  const delegate = goFunc(serverSource('services/admin/handlers/agentkeys.go'), 'func (h *AdminHandlers) CreateDelegatedAgentKey()')
  assert.match(
    delegate,
    /if h\.resourceHidden\(w, r, parent\.OrgID\) \{\s+return\s+\}\s+if parent\.OrgID != orgID \{/,
    'resourceHidden precedes the org comparison: an org admin never learns the foreign parent exists',
  )
  assert.match(
    delegate,
    /h\.respondError\(w, r, fmt\.Errorf\("parent agent is not in this organization"\), http\.StatusForbidden\)/,
  )
  // The server's own cross-org case is a ROOT caller, which passes
  // resourceHidden and meets the 403; the org-admin 404 follows from the
  // handler order pinned above.
  const own = goFunc(serverSource('services/admin/handlers/agentkeys_test.go'), 'func TestCreateDelegatedAgentKey_ParentOtherOrg(')
  assert.match(own, /req := rootRequest\(/, 'the caller is root')
  assert.match(own, /http\.StatusForbidden, w\.Code\)/, 'and is answered 403')
})

test('the delegate body keys and the 201 document keys are the server\'s own', async () => {
  const src = serverSource('services/admin/handlers/agentkeys.go')
  const fn = src.slice(src.indexOf('func (h *AdminHandlers) CreateDelegatedAgentKey()'))
  installFetch(csrfAware(() => ({ status: 201, body: DELEGATED_KEY })))
  await delegateAgentKey('org-43', {
    parentAgent: 'ak-parent', name: 'child-etl', ttlSeconds: 86400, budgetCents: 2500, mcpGrants: ['search'],
  })
  const requestTags = goStructJsonTags(fn.match(/var req struct \{([^}]*)\}/)?.[1], 'the delegate request struct')
  assert.deepEqual(
    Object.keys(bodyOf(posts(DELEGATE_URL)[0])).sort(),
    requestTags.sort(),
  )
  const document = fn.match(/writeJSON\(w, http\.StatusCreated, map\[string\]any\{([^}]*)\}\)/)?.[1]
  assert.ok(document, 'the delegate handler still answers 201 with a document')
  assert.deepEqual(
    Object.keys(DELEGATED_KEY).sort(),
    [...document.matchAll(/"([a-z_]+)":/g)].map(m => m[1]).sort(),
  )
})

test('the issue body keys and the delegation row keys are the server\'s own', async () => {
  const src = serverSource('services/admin/handlers/delegations.go')
  installFetch(csrfAware(() => ({ status: 201, body: LIVE_DELEGATION })))
  await issueAgentKeyDelegation('ak-9', 'org-43', {
    permissions: ['audit.read'], ttlSeconds: 86400, subjectType: 'ci',
  })
  const issueTags = goStructJsonTags(src.match(/type delegationIssueRequest struct \{([^}]*)\}/)?.[1], 'delegationIssueRequest')
  assert.deepEqual(
    Object.keys(bodyOf(posts(ISSUE_URL)[0])).sort(),
    issueTags.sort(),
  )

  const row = serverSource('pkg/adminstore/delegations.go')
  const rowTags = goStructJsonTags(row.match(/type PrincipalDelegation struct \{([^}]*)\}/)?.[1], 'PrincipalDelegation')
  assert.deepEqual(Object.keys(REVOKED_DELEGATION).sort(), rowTags.sort())
})

test('a live delegation row omits revoked_at (omitempty) while its timestamps are always present', () => {
  const row = serverSource('pkg/adminstore/delegations.go').match(/type PrincipalDelegation struct \{([^}]*)\}/)?.[1]
  assert.ok(row, 'the server still declares PrincipalDelegation')
  assert.match(row, /RevokedAt\s+\*time\.Time\s+`json:"revoked_at,omitempty"`/)
  assert.match(row, /ExpiresAt\s+time\.Time\s+`json:"expires_at"`/)
  assert.match(row, /CreatedAt\s+time\.Time\s+`json:"created_at"`/)
})

test('agent key rows omit the delegation fields for a root key (server omitempty)', () => {
  const row = serverSource('pkg/adminstore/agentkeys.go').match(/type AgentKey struct \{([^}]*)\}/)?.[1]
  assert.ok(row, 'the server still declares AgentKey')
  assert.match(row, /ParentID\s+\*string\s+`json:"parent_id,omitempty"`/)
  assert.match(row, /ExpiresAt\s+\*time\.Time\s+`json:"expires_at,omitempty"`/)
  assert.match(row, /DailyLimitCents\s+\*int64\s+`json:"daily_limit_cents,omitempty"`/)
  assert.deepEqual(Object.keys(ROOT_KEY).sort(), ['active', 'created_at', 'id', 'name', 'org_id'])
})
