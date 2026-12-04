import { test } from 'node:test'
import assert from 'node:assert/strict'
import { edgeDrillParams, edgeRowId, recordedWindow } from './routingMapModel.ts'

// The recorded-paths endpoint is read by lookback length, never by the
// selected start/end bounds; these pin what the screen must say about the
// window it shows and where an edge may drill down to.

const REPORT = { from: '2026-11-27T10:00:00Z', to: '2026-12-04T10:00:00Z' }
const CUSTOM = { period: 'custom' as const, from: '2026-11-01T00:00:00Z', to: '2026-11-08T00:00:00Z' }
const ROLLING = { ...CUSTOM, period: '7d' as const }

test('a preset is a rolling window: the statement carries the bounds the server reports', () => {
  for (const period of ['24h', '7d', '30d', '90d'] as const) {
    assert.deepEqual(recordedWindow({ ...CUSTOM, period }, REPORT), { kind: 'rolling', ...REPORT })
  }
})

test('a custom window is stated as not applied — its bounds are never passed off as the window that was read', () => {
  assert.deepEqual(recordedWindow(CUSTOM, REPORT), {
    kind: 'custom-not-applied', customFrom: CUSTOM.from, customTo: CUSTOM.to, ...REPORT,
  })
})

test('an edge drills into the explorer on the model that served it', () => {
  assert.deepEqual(edgeDrillParams({ to: 'used-1' }, recordedWindow(ROLLING, REPORT)), { model: 'used-1' })
  assert.deepEqual(edgeDrillParams({ to: '  used-1 ' }, recordedWindow(ROLLING, REPORT)), { model: 'used-1' })
})

test('under a custom window the drill-down carries the window actually read, not the unapplied bounds', () => {
  const params = edgeDrillParams({ to: 'used-1' }, recordedWindow(CUSTOM, REPORT))
  assert.deepEqual(params, { model: 'used-1', from: REPORT.from, to: REPORT.to })
})

test('a blank serving model yields no drill-down — no unfiltered link, no borrowed model', () => {
  for (const covered of [recordedWindow(CUSTOM, REPORT), recordedWindow(ROLLING, REPORT)]) {
    for (const to of ['', '   ']) {
      assert.equal(edgeDrillParams({ to }, covered), null)
    }
  }
})

test('row identity survives blank and separator-like model names without colliding', () => {
  const pairs = [['a>', ''], ['a', ''], ['a', '>'], ['', ''], ['a', 'b']]
  const ids = pairs.map(([from, to]) => edgeRowId({ from, to }))
  assert.equal(new Set(ids).size, ids.length)
})
