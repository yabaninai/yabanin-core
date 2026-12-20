import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import type { RequestAttempt, RequestAttemptPage } from '../api/requests.ts'
import { ApiError } from '../api/transport.ts'
import { attemptCoverageState, attemptWaterfall, appendAttemptPage, attemptRowKey } from '../lib/attemptWaterfall.ts'
import { answerStatusText } from './answerStatusText.ts'
import { exchangeFailure } from './requestExchangeDenial.ts'
import { requestBodyText } from './requestBodyText.ts'
import { detailFailure, selectedDrawerDetail } from './requestInspectorSelection.ts'
import { capturedModel, modelChanged } from './requestModelComparison.ts'
import { createDecisionPreviewLoader, type DecisionPreviewState } from './decisionPreviewLoader.ts'

// Pure inspector helpers; the mounted controls run in Chromium through the dashboard-browser gate (requestInspector.browser.test.ts).

const AMBIGUOUS = 'request payload grant target is ambiguous; bind one physical row'
const RETENTION_DISABLED = 'original payload retention is disabled'
const FAILED = { kind: 'failed' }

describe('request inspector helpers', () => {
  it('decision retries and disposal reject superseded successes and failures', async () => {
    const pending: Array<{ signal: AbortSignal; resolve: (rows: string[]) => void; reject: () => void }> = []
    const states: Array<DecisionPreviewState<string>> = []
    const loader = createDecisionPreviewLoader((signal: AbortSignal) => new Promise<string[]>((resolve, reject) => {
      pending.push({ signal, resolve, reject })
    }), state => states.push(state))
    loader.load()
    await Promise.resolve()
    loader.load()
    await Promise.resolve()
    pending[0].resolve(['stale'])
    await new Promise<void>(resolve => setImmediate(resolve))
    assert.deepEqual(states, [{ status: 'loading' }, { status: 'loading' }])
    assert.equal(pending[0].signal?.aborted, true, 'retry aborts the transport it replaces')
    assert.equal(pending[1].signal?.aborted, false)
    pending[1].reject()
    await new Promise<void>(resolve => setImmediate(resolve))
    assert.deepEqual(states.at(-1), { status: 'failed' })
    loader.load()
    await Promise.resolve()
    pending[2].resolve(['current'])
    await new Promise<void>(resolve => setImmediate(resolve))
    assert.deepEqual(states.at(-1), { status: 'ready', rows: ['current'] })
    loader.load()
    await Promise.resolve()
    loader.dispose()
    pending[3].reject()
    await new Promise<void>(resolve => setImmediate(resolve))
    assert.deepEqual(states.at(-1), { status: 'loading' })
    assert.equal(pending[3].signal?.aborted, true, 'leaving the scope aborts the preview')
  })
  it('exposes only the completed detail for the entire current selection', () => {
    const key = (org: string, id: string, rows: string[]) => JSON.stringify([org, id, rows])
    const selected = key('org-a', 'shared', ['12'])
    const detail = { row_key: '12', response: 'row-a-canary' }
    const result = { selection: selected, detail }
    assert.deepEqual(selectedDrawerDetail(selected, result), { detail, loading: false, failure: null })
    for (const other of [key('org-b', 'shared', ['12']), key('org-a', 'other', ['12']),
      key('org-a', 'shared', ['99']), key('org-a', 'shared', []),
      key('org-a', 'shared', ['']), key('org-a', 'shared', ['12', '99'])]) {
      assert.deepEqual(selectedDrawerDetail(other, result), { detail: null, loading: true, failure: null })
    }
    assert.deepEqual(selectedDrawerDetail(selected, null), { detail: null, loading: true, failure: null })
    assert.deepEqual(selectedDrawerDetail(selected, { selection: selected, detail: null, failure: 'failed' }),
      { detail: null, loading: false, failure: 'failed' })
  })
  it('only a confirmed 404 means missing; rejected selectors and malformed reads are failures', () => {
    assert.equal(detailFailure(new ApiError(404, 'not found')), 'not-found')
    assert.equal(detailFailure(new ApiError(400, 'invalid row_key')), 'failed')
    assert.equal(detailFailure(new ApiError(500, 'store failed')), 'failed')
    assert.equal(detailFailure(new Error('request detail is missing or malformed')), 'failed')
    assert.equal(detailFailure(new TypeError('Failed to fetch')), 'failed')
  })
  it('model warning requires known requested and captured upstream models and compares those values', () => {
    assert.equal(capturedModel('{"model":"route-model"}'), 'route-model')
    assert.equal(capturedModel('{"model":42}'), undefined)
    assert.equal(modelChanged('requested-model', '{"model":"route-model"}'), true)
    assert.equal(modelChanged('same-model', { model: 'same-model' }), false)
    assert.equal(modelChanged('', '{"model":"route-model"}'), false)
    assert.equal(modelChanged('requested-model', '{"model":42}'), false)
    assert.equal(modelChanged('requested-model', '{truncated'), false)
  })
  it('snapshot text distinguishes an absent body from a verbatim truncated capture', () => {
    assert.equal(requestBodyText(undefined), undefined)
    assert.equal(requestBodyText('null'), 'null')
    assert.equal(requestBodyText(''), '')
    assert.equal(requestBodyText('{"messages":[truncated]'), '{"messages":[truncated]')
    assert.equal(requestBodyText({ model: 'demo' }), '{\n  "model": "demo"\n}')
  })

  it('a stored scalar sample is shown as the JSON text it holds, never dropped as empty', () => {
    assert.equal(requestBodyText(0), '0')
    assert.equal(requestBodyText(false), 'false')
    assert.equal(requestBodyText(42), '42')
    assert.equal(requestBodyText(null), undefined)
    assert.equal(requestBodyText(['a', 1]), '[\n  "a",\n  1\n]')
  })

  it('failure classification names only the two server refusals, by status and message', () => {
    const refused = (status: number, code: string) => exchangeFailure(new ApiError(status, `API error ${status}: ${code}`, code))
    assert.deepEqual(refused(409, AMBIGUOUS), { kind: 'denied', denial: 'ambiguous' })
    assert.deepEqual(refused(403, RETENTION_DISABLED), { kind: 'denied', denial: 'retention' })
    assert.deepEqual(refused(403, 'request payload grant is invalid or unavailable'), FAILED)
    assert.deepEqual(refused(403, 'root self-grant is required'), FAILED)
    assert.deepEqual(refused(409, 'a different conflict'), FAILED)
    assert.deepEqual(refused(500, RETENTION_DISABLED), FAILED)
  })

  it('a failed disclosure retains no error text a response could have planted in it', () => {
    const canary = 'CANARY-9d41-sensitive-payload-text'
    const errors: unknown[] = [
      new SyntaxError(`Unexpected token 't', "{"request_id":"r1","upstream_request":"${canary}"} trailing" is not valid JSON`),
      new TypeError('Failed to fetch'),
      new ApiError(500, `API error 500: ${canary}`, canary, canary),
      new Error(canary),
      canary,
      undefined,
    ]
    for (const error of errors) {
      assert.deepEqual(exchangeFailure(error), FAILED)
    }
  })

  it('served answer status keeps partial, reason and truncation distinct', () => {
    const status = (view: Parameters<typeof answerStatusText>[1]) => answerStatusText(key => key, view)
    assert.equal(status({ status: 'complete', content: 'answer' }), 'explorer.detailAnswerComplete')
    assert.equal(status({ status: 'partial', content: 'answer' }), 'explorer.detailAnswerPartial')
    assert.equal(status({ status: 'partial', reason: 'capture_limit', content: 'answer' }), 'explorer.detailAnswerPartial · capture_limit')
    assert.equal(status({ status: 'partial', reason: 'capture_limit', truncated: true, content: 'answer' }),
      'explorer.detailAnswerPartial · capture_limit · explorer.detailAnswerTruncated')
    assert.equal(status({ status: 'complete', truncated: true, content: '' }), 'explorer.detailAnswerComplete · explorer.detailAnswerTruncated')
  })
})

const first: RequestAttempt = {
  ordinal: 1, hop: 1, pass: 1, candidate_id: 'target-a', provider: 'alpha', model_requested: 'demo-a',
  outcome: 'executed', no_send: false, http_status: 200, termination: 'hedge_lost', error_class: 'canceled',
  start_ms: 10, first_byte_ms: 30, end_ms: 90,
}
const second: RequestAttempt = {
  ordinal: 2, hop: 2, pass: 1, candidate_id: 'target-b', provider: 'beta', model_requested: 'demo-b',
  outcome: 'executed', no_send: false, http_status: 200, termination: 'completed', error_class: '',
  start_ms: 20, first_byte_ms: 40, end_ms: 70,
}
const third: RequestAttempt = {
  ordinal: 3, hop: 3, pass: 1, candidate_id: 'target-c', provider: 'alpha', model_requested: 'demo-c',
  outcome: 'not_executed', no_send: true, http_status: null, termination: 'policy_denied', error_class: 'policy',
  start_ms: 100, first_byte_ms: null, end_ms: 100,
}
const firstPage: RequestAttemptPage = {
  schema_version: 1, coverage: 'partial', invocation_id: '176c0cb0-10f9-4aaa-a8f5-b1e2dcf6cefd',
  attempts: [first], next_cursor: 'a8d0ef87-fe07-4c4f-ab0b-68fd173eec27',
}

describe('attempts waterfall', () => {
  it('preserves overlapping intervals, dispatch order, measured zero duration, and no-send', () => {
    const view = attemptWaterfall([first, second, third])
    assert.equal(view.endMs, 100)
    assert.deepEqual(view.rows.map(({ attempt, startMs, endMs, firstByteMs, durationMs }) => (
      [attempt.ordinal, startMs, endMs, firstByteMs, durationMs, attempt.no_send]
    )), [[1, 10, 90, 30, 80, false], [2, 20, 70, 40, 50, false], [3, 100, 100, null, 0, true]])
  })

  it('does not draw clock skew, an open end, or a duration without a start', () => {
    const view = attemptWaterfall([
      { ...first, end_ms: 9 }, { ...second, end_ms: null }, { ...third, start_ms: 0 },
    ])
    assert.equal(view.endMs, 0)
    assert.deepEqual(view.rows.map(({ startMs, endMs, firstByteMs, durationMs }) => (
      [startMs, endMs, firstByteMs, durationMs]
    )), [[null, null, null, null], [20, null, 40, null], [null, 100, null, null]])
  })

  it('ignores reversed first-byte clocks and unsafe integer offsets rather than drawing invented spans', () => {
    const view = attemptWaterfall([
      { ...first, first_byte_ms: 91 }, { ...second, end_ms: 9007199254740992 },
    ])
    assert.equal(view.endMs, 0)
    assert.deepEqual(view.rows.map(({ startMs, firstByteMs, endMs, span }) => [startMs, firstByteMs, endMs, span]), [
      [null, null, null, null], [20, 40, null, null],
    ])
  })

  it('does not turn unknown or partial coverage into measured zero', () => {
    const invocation_id = '176c0cb0-10f9-4aaa-a8f5-b1e2dcf6cefd'
    assert.equal(attemptCoverageState({ schema_version: 1, coverage: 'unknown' }), 'unknown')
    assert.equal(attemptCoverageState({ schema_version: 1, coverage: 'partial', invocation_id }), 'partial')
    assert.equal(attemptCoverageState(firstPage), 'partial')
    assert.equal(attemptCoverageState({ schema_version: 1, coverage: 'complete', invocation_id }), 'zero')
    assert.equal(attemptCoverageState({ ...firstPage, coverage: 'complete' }), 'recorded')
  })

  it('appends the next sealed page without inventing a missing ordinal', () => {
    const more: RequestAttemptPage = {
      schema_version: 1, coverage: 'partial', invocation_id: firstPage.invocation_id, attempts: [third],
    }
    const loaded = appendAttemptPage(firstPage, more)
    assert.deepEqual(loaded.attempts, [first, third])
    assert.equal(loaded.next_cursor, undefined)
    assert.equal(attemptCoverageState(loaded), 'partial')
    assert.deepEqual(firstPage.attempts, [first])
    assert.throws(() => appendAttemptPage(firstPage, firstPage), /invalid attempt continuation/)
    assert.throws(() => appendAttemptPage(firstPage, { ...more, coverage: 'complete' }), /invalid attempt continuation/)
    assert.throws(() => appendAttemptPage(firstPage, { ...more, invocation_id: 'different' }), /invalid attempt continuation/)
    assert.throws(() => appendAttemptPage(firstPage, { ...more, attempts: undefined }), /invalid attempt continuation/)
  })

  it('requires an exact physical row selector with no correlation fallback', () => {
    assert.equal(attemptRowKey(['9007199254740993']), '9007199254740993')
    for (const keys of [[], [''], ['0'], ['-1'], ['17', '18']]) {
      assert.equal(attemptRowKey(keys), undefined)
    }
  })
})
