import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { ApiError } from '../api/transport.ts'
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
