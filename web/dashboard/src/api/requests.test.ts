import assert from 'node:assert/strict'
import { afterEach, test } from 'node:test'
import { ApiError, resetCsrf } from './transport.ts'
import { getRequestAttempts, getRequestDetail, revealExchange } from './requests.ts'
import { requestBodyText } from '../pages/requestBodyText.ts'
import { detailRecordJSON, parseDetailJSON } from './requestDetailJSON.ts'

// The request-detail client over a recorded transport. Both reads — the
// inspector's and the scoped disclosure — answer only with a row in its
// documented shape; any other 200 body is an error state, never a row the
// page dereferences. A grant that cannot travel verbatim in one header value
// stops the disclosure before the scoped read.

interface StubResponse { status: number; ok: boolean; json: () => Promise<unknown>; text: () => Promise<string> }
type Call = { url: string; init: RequestInit }

const realFetch = globalThis.fetch
const calls: Call[] = []
const GRANT_URL = '/api/root/payload-grants'
const READ_URL = '/api/organizations/A/requests/r1'
const TOKEN = 'a3f1e2d3c4b5a6978'.repeat(4)
const MALFORMED = /payload grant is missing or malformed/
const NOT_A_ROW = /disclosed request row is missing or malformed/
const NOT_A_DETAIL = /request detail is missing or malformed/
const ATTEMPT = {
  ordinal: 1, hop: 1, pass: 1, candidate_id: 'primary', provider: 'demo', model_requested: 'demo/chat',
  outcome: 'executed', no_send: false, http_status: 503, termination: 'upstream_error', error_class: 'upstream',
  start_ms: 10, first_byte_ms: null, end_ms: 50,
}
const ATTEMPT_PAGE = {
  schema_version: 1, coverage: 'partial', invocation_id: '176c0cb0-10f9-4aaa-a8f5-b1e2dcf6cefd',
  attempts: [ATTEMPT], next_cursor: 'a8d0ef87-fe07-4c4f-ab0b-68fd173eec27',
}
// One row as the server answers it, with every field it always sends.
const ROW: Record<string, unknown> = {
  request_id: 'r1', org_id: 'A', model_requested: 'demo', model_used: 'demo', method: 'POST',
  status_code: 200, duration_ms: 5, tokens_in: 1, tokens_out: 2, created_at: '2026-12-02T10:00:00Z',
  counterfactual_cost_usd: 0, cost_in_usd: 0, home_region: 'us',
  tool_calls: [], tool_call_invocations: [], first_token_ms: null, attempt_count: null, retry_count: null,
}
// The same row carrying every sample and list the inspector renders.
const RECORDED: Record<string, unknown> = {
  ...ROW, error: 'boom', upstream_url: 'https://upstream.test', prompt_hash: 'sha256:abc',
  response: { v: 1 }, cache_hit_type: 'miss', classifier_class: 'easy', classifier_confidence: 0.9,
  classifier_source: 'router', tier_used: 'easy', ab_group: 'a', task_id: 't1', agent_id: 'a1',
  routing_decision: '{"source":"passthrough"}', first_token_ms: 80, attempt_count: null, retry_count: null,
  labels: { env: 'prod' }, tool_calls: [{ tool_name: 'bash' }],
  tool_call_invocations: [{ seq: 0, call_id: 'c1', tool_name: 'bash', arguments: '{"cmd":"ls"}' }],
  response_view: { status: 'partial', reason: 'capture_limit', model: 'demo', content: 'served answer',
    reasoning_content: 'thinking', tool_calls: [{ index: 0, id: 'c0', name: 'envelope-call', arguments: '{}' }],
    finish_reason: 'tool_calls', truncated: true },
}

function jsonResponse(status: number, body: unknown): StubResponse {
  const text = typeof body === 'string' ? body : JSON.stringify(body)
  return { status, ok: status >= 200 && status < 300, json: async () => JSON.parse(text), text: async () => text }
}

// The transport fetches the CSRF token, the grant issuance, then the scoped read.
function installFetch(grant: StubResponse, row: StubResponse = jsonResponse(200, ROW)): void {
  const answers: Record<string, StubResponse> = {
    '/auth/csrf': jsonResponse(200, { csrf_token: 'csrf' }),
    [GRANT_URL]: grant,
    [READ_URL]: row,
  }
  calls.length = 0
  globalThis.fetch = (async (url: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const call = { url: String(url), init: init ?? {} }
    calls.push(call)
    return (answers[call.url.split('?')[0]] ?? jsonResponse(404, {})) as unknown as Response
  }) as typeof fetch
}

const scopedRead = () => calls.find(call => call.url.startsWith(READ_URL))
const issuances = () => calls.filter(call => call.url.startsWith(GRANT_URL)).length

afterEach(() => {
  globalThis.fetch = realFetch
  resetCsrf()
})

function stubAttempts(body: unknown, status = 200) {
  calls.length = 0
  globalThis.fetch = async (url, init) => {
    calls.push({ url: String(url), init: init ?? {} })
    return Response.json(body, { status })
  }
}

test('attempts read preserves the exact bigint row key and forwards the cursor without a payload grant', async () => {
  stubAttempts(ATTEMPT_PAGE)
  const { signal } = new AbortController()
  const row = { orgId: 'A team', requestId: 'run?part=1', rowKey: '9007199254740993' }

  assert.deepEqual(await getRequestAttempts(row, { signal }), ATTEMPT_PAGE)
  assert.deepEqual(await getRequestAttempts(row, { signal, limit: 2, cursor: 'opaque+&token' }), ATTEMPT_PAGE)
  const base = '/api/organizations/A%20team/requests/run%3Fpart%3D1/attempts?row_key=9007199254740993'
  assert.deepEqual(calls.map(call => call.url), [base, `${base}&limit=2&cursor=opaque%2B%26token`])
  assert.deepEqual(calls.map(call => new Request(`http://dashboard.test${call.url}`, call.init).method), ['GET', 'GET'])
  for (const { init } of calls) {
    assert.equal(init.cache, 'no-store')
    assert.equal(init.credentials, 'include')
    assert.equal(new Headers(init.headers).has('X-Request-Payload-Grant'), false)
  }
})

test('attempts read preserves unknown, partial and explicitly complete empty pages', async () => {
  const row = { orgId: 'A', requestId: 'r', rowKey: '17' }
  for (const page of [
    { schema_version: 1, coverage: 'unknown' },
    { schema_version: 1, coverage: 'partial', invocation_id: ATTEMPT_PAGE.invocation_id },
    { schema_version: 1, coverage: 'complete', invocation_id: ATTEMPT_PAGE.invocation_id },
  ]) {
    stubAttempts(page)
    assert.deepEqual(await getRequestAttempts(row), page)
  }
})

test('a malformed attempt page cannot appear as measured zero or replay rows', async () => {
  const row = { orgId: 'A', requestId: 'r', rowKey: '17' }
  for (const body of [
    {}, { schema_version: 2, coverage: 'complete' }, { schema_version: 1, coverage: 'complete' },
    { ...ATTEMPT_PAGE, coverage: 'unknown' }, { ...ATTEMPT_PAGE, attempts: [] },
    { ...ATTEMPT_PAGE, attempts: [ATTEMPT, ATTEMPT] },
    { ...ATTEMPT_PAGE, attempts: [{ ...ATTEMPT, no_send: 'false' }] },
  ]) {
    stubAttempts(body)
    await assert.rejects(getRequestAttempts(row), /attempt page is missing or malformed/)
  }
})

test('a failed attempt read is not converted to unknown coverage', async () => {
  const row = { orgId: 'A', requestId: 'r', rowKey: '17' }
  for (const status of [403, 404, 503]) {
    stubAttempts({ error: 'read unavailable' }, status)
    await assert.rejects(getRequestAttempts(row), (error: unknown) => error instanceof ApiError && error.status === status)
  }
})

test('the caller signal aborts an in-flight attempt read without a retry', async () => {
  calls.length = 0
  globalThis.fetch = (url, init) => {
    calls.push({ url: String(url), init: init ?? {} })
    return new Promise((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true })
    })
  }
  const row = { orgId: 'A', requestId: 'r', rowKey: '17' }
  const controller = new AbortController()
  const read = getRequestAttempts(row, { signal: controller.signal })
  assert.equal(calls.length, 1)
  controller.abort()
  await assert.rejects(read, { name: 'AbortError' })
  assert.equal(calls.length, 1)
})

test('a usable grant is redeemed once, by header, from a read the browser must not store', async () => {
  installFetch(jsonResponse(201, { payload_grant: TOKEN }))

  assert.deepEqual(await revealExchange('A', 'r1', ['17', '99'], new AbortController().signal), ROW)

  assert.deepEqual(calls.map(call => call.url.split('?')[0]), ['/auth/csrf', GRANT_URL, READ_URL])
  assert.equal(calls[1]?.init.method, 'POST')
  assert.equal(scopedRead()?.url, `${READ_URL}?scope=payload.read_originals&row_key=17&row_key=99`)
  assert.equal(scopedRead()?.init.cache, 'no-store')
  assert.equal(new Headers(scopedRead()?.init.headers).get('X-Request-Payload-Grant'), TOKEN)
})

test('a grant that is missing, blank or unusable stops before the scoped read', async () => {
  const unusable: unknown[] = [
    {}, { payload_grant: null }, { payload_grant: 42 },
    { payload_grant: '' }, { payload_grant: '   ' },
    { payload_grant: ` ${TOKEN}` }, { payload_grant: `${TOKEN}\n` },
    { payload_grant: 'a3f1 e2d3' }, { payload_grant: `${TOKEN}\u0000` }, { payload_grant: `${TOKEN}\u00e9` },
    { payload_grant: 'x'.repeat(513) },
  ]
  for (const body of unusable) {
    installFetch(jsonResponse(201, body), jsonResponse(200, { ...ROW, upstream_request: 'never requested' }))

    await assert.rejects(revealExchange('A', 'r1', ['17'], new AbortController().signal), MALFORMED)

    assert.equal(issuances(), 1, 'one issuance, no retry')
    assert.equal(scopedRead(), undefined, 'no read may carry an unusable grant')
  }
})

test('a refused issuance is reported as itself and never followed by a read', async () => {
  installFetch(jsonResponse(409, { error: 'request payload grant target is ambiguous; bind one physical row' }))

  await assert.rejects(revealExchange('A', 'r1', ['17'], new AbortController().signal),
    (error: unknown) => error instanceof ApiError && error.status === 409)

  assert.equal(issuances(), 1)
  assert.equal(scopedRead(), undefined)
})

test('an issuance answer that is not JSON is reported as a parse failure, never followed by a read', async () => {
  installFetch(jsonResponse(201, '<html>not the grant</html>'))

  await assert.rejects(revealExchange('A', 'r1', ['17'], new AbortController().signal), SyntaxError)

  assert.equal(scopedRead(), undefined)
})

// A 200 body that is not a row in its documented shape: not an object, a
// required field missing or of another type, or an optional field of the
// type the inspector does not render it as.
const NOT_ROWS: unknown[] = [
  null, [], 42, true, '"text"', {},
  // The requested identity, but not the whole row the server always sends.
  { request_id: 'r1', org_id: 'A' },
  { ...ROW, created_at: null }, { ...ROW, created_at: 1733124000 }, { ...ROW, created_at: ['2026'] },
  { ...ROW, status_code: '200' }, { ...ROW, duration_ms: null }, { ...ROW, home_region: 7 },
  { ...ROW, model_used: undefined },
  { ...ROW, tool_calls: undefined }, { ...ROW, tool_calls: null },
  { ...ROW, tool_call_invocations: undefined }, { ...ROW, tool_call_invocations: null },
  { ...ROW, first_token_ms: undefined }, { ...ROW, attempt_count: undefined }, { ...ROW, retry_count: undefined },
]
const NOT_RECORDED: unknown[] = [
  { ...RECORDED, error: { message: 'boom' } }, { ...RECORDED, labels: ['env'] }, { ...RECORDED, labels: { env: 1 } },
  { ...RECORDED, tool_calls: 'none' }, { ...RECORDED, tool_calls: [null] }, { ...RECORDED, tool_calls: [{ tool_name: 1 }] },
  { ...RECORDED, tool_call_invocations: 7 }, { ...RECORDED, tool_call_invocations: [{}] },
  { ...RECORDED, tool_call_invocations: [{ seq: 1, tool_name: 'call', arguments: 7 }] },
  { ...RECORDED, tool_call_invocations: [{ seq: 1, tool_name: { name: 'call' }, arguments: null }] },
  { ...RECORDED, response_view: 'complete' }, { ...RECORDED, response_view: { status: 'unknown', content: 'x' } },
  { ...RECORDED, response_view: { status: 'complete', content: {} } },
  { ...RECORDED, response_view: { status: 'partial', content: 'x', truncated: 'yes' } },
  { ...RECORDED, response_view: { status: 'complete', content: 'x', reasoning_content: 7 } },
  { ...RECORDED, response_view: { status: 'complete', content: 'x', tool_calls: 'x' } },
  { ...RECORDED, response_view: { status: 'complete', content: 'x', tool_calls: [null] } },
  { ...RECORDED, response_view: { status: 'complete', content: 'x', tool_calls: [{ index: '0', name: 'call' }] } },
  { ...RECORDED, first_token_ms: '80' }, { ...RECORDED, attempt_count: false }, { ...RECORDED, classifier_confidence: 'high' },
]

test('a row in its documented shape passes through both reads unchanged', async () => {
  for (const row of [ROW, RECORDED]) {
    installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, row))

    const expected = row === RECORDED ? { ...row, response: '{"v":1}' } : row
    assert.deepEqual(await getRequestDetail('A', 'r1'), expected)
    assert.deepEqual(await revealExchange('A', 'r1', ['17'], new AbortController().signal), expected)
  }
})

// A stored sample is whatever JSON the row kept: a scalar is a fact the
// inspector shows as text, not an error — and not a field typed narrower
// than the server sends.
test('a stored sample of any JSON kind is part of the row', async () => {
  const row = { ...ROW, response: null, upstream_request: 42, upstream_response: false }
  installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, row))

  const expected = { ...row, upstream_request: '42', upstream_response: 'false' }
  assert.deepEqual(await getRequestDetail('A', 'r1'), expected)
  assert.deepEqual(await revealExchange('A', 'r1', ['17'], new AbortController().signal), expected)
})

test('a 200 body that is not a row is an error state for both reads, never a row', async () => {
  for (const body of [...NOT_ROWS, ...NOT_RECORDED]) {
    installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, body))

    await assert.rejects(getRequestDetail('A', 'r1'), NOT_A_DETAIL)
    await assert.rejects(revealExchange('A', 'r1', ['17'], new AbortController().signal), NOT_A_ROW)

    assert.equal(issuances(), 1, 'one issuance for the one disclosure, no retry')
  }
})

test('the inspector read of another request or organization is not that row either', async () => {
  for (const body of [{ ...ROW, request_id: 'r2' }, { ...ROW, org_id: 'B' }, { ...ROW, request_id: 1 }]) {
    installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, body))

    await assert.rejects(getRequestDetail('A', 'r1'), NOT_A_DETAIL)
  }
})

test('a scoped read whose 200 body is not the requested row is a failed disclosure, never an exchange', async () => {
  // Another request's or organization's row: the identity decides before
  // the shape does.
  for (const body of [{ ...ROW, request_id: 'r2' }, { ...ROW, org_id: 'B' }, { request_id: 1, org_id: 'A' }]) {
    installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, body))

    await assert.rejects(revealExchange('A', 'r1', ['17'], new AbortController().signal), NOT_A_ROW)

    assert.equal(issuances(), 1, 'one issuance, no retry')
  }

  // Positive control: the requested row with every field the exchange
  // renders is accepted as received.
  const disclosed = {
    ...RECORDED,
    upstream_request: { messages: [{ role: 'user', content: 'the question' }] },
    upstream_response: 'raw response',
  }
  installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, disclosed))

  assert.deepEqual(await revealExchange('A', 'r1', ['17'], new AbortController().signal), {
    ...disclosed, response: '{"v":1}', upstream_request: '{"messages":[{"role":"user","content":"the question"}]}',
  })
})

test('both detail paths display exact wire capture lexemes and respect duplicate keys', async () => {
  const wire = `${JSON.stringify(ROW).slice(0, -1)},"response":{"id":18446744073709551615,"signed":-9223372036854775808,"quoted":"18446744073709551615","array":[9007199254740993,-9007199254740993]},"upstream_request":"old","upstream_request":[18446744073709551615,{"escaped":"a,}\\"b"}],"upstream_response":18446744073709551615}`
  installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, wire))
  for (const row of [await getRequestDetail('A', 'r1'), await revealExchange('A', 'r1', ['17'], new AbortController().signal)]) {
    assert.equal(requestBodyText(row.response), '{"id":18446744073709551615,"signed":-9223372036854775808,"quoted":"18446744073709551615","array":[9007199254740993,-9007199254740993]}')
    assert.equal(requestBodyText(row.upstream_request), '[18446744073709551615,{"escaped":"a,}\\"b"}]')
    assert.equal(requestBodyText(row.upstream_response), '18446744073709551615')
    assert.equal(row.status_code, 200)
  }
})

test('last duplicate string or null capture wins without exposing earlier values', async () => {
  const wire = `${JSON.stringify(ROW).slice(0, -1)},"response":{"secret":18446744073709551615},"response":null,"upstream_request":[18446744073709551615],"upstream_request":"safe"}`
  installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, wire))
  for (const row of [await getRequestDetail('A', 'r1'), await revealExchange('A', 'r1', ['17'], new AbortController().signal)]) {
    assert.equal(requestBodyText(row.response), undefined)
    assert.equal(requestBodyText(row.upstream_request), 'safe')
    assert.ok(!JSON.stringify(row).includes('secret'))
  }
})

test('raw detail JSON retains capture kinds, exact lexemes, presence and last duplicate', () => {
  const cases = [
    ['"null"', 'null', '"null"'],
    ['null', undefined, 'null'],
    ['""', '', '""'],
    ['18446744073709551615', '18446744073709551615', '18446744073709551615'],
    ['"18446744073709551615"', '18446744073709551615', '"18446744073709551615"'],
    ['{ "id": 18446744073709551615 }', '{ "id": 18446744073709551615 }', '{ "id": 18446744073709551615 }'],
    ['[false,18446744073709551615]', '[false,18446744073709551615]', '[false,18446744073709551615]'],
    ['"line\\n\\u0061"', 'line\na', '"line\\n\\u0061"'],
  ] as const
  for (const [wire, display, expected] of cases) {
    const row = parseDetailJSON(`{"response":{"secret":1},"response":${wire},"other":"ok"}`) as Record<string, unknown>
    assert.equal(requestBodyText(row.response), display)
    const raw = detailRecordJSON(row)!
    assert.equal(raw, `{\n  "response": ${expected},\n  "other": "ok"\n}`)
    assert.ok(!raw.includes('secret'))
  }
  const absent = parseDetailJSON('{"other":1}') as Record<string, unknown>
  assert.equal(requestBodyText(absent.response), undefined)
  assert.equal(detailRecordJSON(absent), '{\n  "other": 1\n}')
  assert.equal(detailRecordJSON({ response: 4 }), '{\n  "response": 4\n}')
})

test('both reads retain distinct capture types in the raw inspector record', async () => {
  const wire = `${JSON.stringify(ROW).slice(0, -1)},"response":"null","upstream_request":{"n":18446744073709551615},"upstream_response":18446744073709551615}`
  installFetch(jsonResponse(201, { payload_grant: TOKEN }), jsonResponse(200, wire))
  for (const row of [await getRequestDetail('A', 'r1'), await revealExchange('A', 'r1', ['17'], new AbortController().signal)]) {
    const raw = detailRecordJSON(row)!
    assert.match(raw, /"response": "null"/)
    assert.match(raw, /"upstream_request": \{"n":18446744073709551615\}/)
    assert.match(raw, /"upstream_response": 18446744073709551615/)
    assert.equal(requestBodyText(row.response), 'null')
    assert.equal(requestBodyText(row.upstream_request), '{"n":18446744073709551615}')
  }
})
