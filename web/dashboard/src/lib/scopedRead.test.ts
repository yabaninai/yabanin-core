import { test, describe } from 'node:test'
import assert from 'node:assert/strict'
import { idleRead, readView, reduceRead, type ReadAction, type ScopedRead } from './scopedRead.ts'

// A scoped read's data belongs to exactly one scope key. These execute the
// state machine the routing-map screen renders through: switching the scope
// never exposes the previous scope's data (not before the reload starts,
// not while it is in flight, not after it fails), and only the newest load
// of the current key may write.

interface Map { org: string; models: string[] }

const ORG_A = 'org-a'
const ORG_B = 'org-b'
const mapA: Map = { org: 'a', models: ['alpha-model'] }
const mapB: Map = { org: 'b', models: ['beta-model'] }

const start = (key: string, load: number): ReadAction<Map> => ({ type: 'start', key, load })
const succeed = (key: string, load: number, data: Map): ReadAction<Map> => ({ type: 'succeed', key, load, data })
const fail = (key: string, load: number, status: number): ReadAction<Map> => ({ type: 'fail', key, load, failure: { status, message: `HTTP ${status}` } })
const reset = (key: string, load: number): ReadAction<Map> => ({ type: 'reset', key, load })

const readyA = (): ScopedRead<Map> => reduceRead(reduceRead(idleRead(ORG_A), start(ORG_A, 1)), succeed(ORG_A, 1, mapA))

describe('ScopedRead state machine', () => {
  test('a fresh read is idle with no data', () => {
    assert.deepEqual(idleRead(ORG_A), { key: ORG_A, load: 0, phase: 'idle', data: null, failure: null })
  })

  test('the newest load of the current key lands: ready with its data', () => {
    const s = reduceRead(reduceRead(idleRead(ORG_A), start(ORG_A, 1)), succeed(ORG_A, 1, mapA))
    assert.deepEqual(s, { key: ORG_A, load: 1, phase: 'ready', data: mapA, failure: null })
  })

  test('switching the org starts empty — the previous org is not a preview of the new one', () => {
    const switched = reduceRead(readyA(), start(ORG_B, 2))
    assert.deepEqual(switched, { key: ORG_B, load: 2, phase: 'loading', data: null, failure: null })
  })

  test('the view for another key exposes nothing, even before the reload has started', () => {
    // The state still says org-a/ready while the screen already asks for org-b.
    const s = readyA()
    assert.deepEqual(readView(s, ORG_B), { key: ORG_B, load: 0, phase: 'idle', data: null, failure: null })
    assert.equal(readView(s, ORG_A), s, 'for its own key the view is the state itself')
  })

  test('a late completion of the previous org lands nothing — neither its data nor its failure', () => {
    const s = reduceRead(readyA(), start(ORG_B, 2))
    assert.deepEqual(reduceRead(s, succeed(ORG_A, 1, mapA)), s)
    assert.deepEqual(reduceRead(s, fail(ORG_A, 1, 500)), s)
  })

  test('a superseded load of the same key (a retry) cannot land either', () => {
    const s = reduceRead(readyA(), start(ORG_A, 2))
    assert.deepEqual(reduceRead(s, succeed(ORG_A, 1, mapB)), s)
    assert.deepEqual(s.data, mapA, 'the reload keeps the same-org data as stale')
    assert.deepEqual(reduceRead(s, succeed(ORG_A, 2, mapB)).data, mapB)
  })

  test('a failure drops the previous data and keeps the status for the copy branch', () => {
    const failed = reduceRead(reduceRead(readyA(), start(ORG_A, 2)), fail(ORG_A, 2, 404))
    assert.deepEqual(failed, { key: ORG_A, load: 2, phase: 'failed', data: null, failure: { status: 404, message: 'HTTP 404' } })
    assert.equal(reduceRead(failed, start(ORG_A, 3)).data, null, 'a retry never resurrects the dropped data')
  })

  test('clearing the scope resets to idle, and the load it superseded lands nothing', () => {
    const s = reduceRead(readyA(), start(ORG_A, 2))
    const cleared = reduceRead(s, reset('', 3))
    assert.deepEqual(cleared, { key: '', load: 3, phase: 'idle', data: null, failure: null })
    assert.deepEqual(reduceRead(cleared, succeed(ORG_A, 2, mapA)), cleared)
  })
})
