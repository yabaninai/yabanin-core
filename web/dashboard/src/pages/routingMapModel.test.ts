import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { requestExplorerWindow } from './requestExplorerWindow.ts'
import { edgeDrillParams, edgeRowId, recordedWindow } from './routingMapModel.ts'
import { routingFlowScope, describeFlowPage, layoutRoutingFlow } from './routingFlowModel.ts'
import type { RoutingFlowPage, RoutingFlowRow } from '../api/routing.ts'

test('second-precision links can differ from the aggregate at both boundaries', () => {
  const actualFrom = Date.parse('2026-12-04T09:00:00.400Z')
  const actualTo = Date.parse('2026-12-04T10:00:00.400Z')
  const linkedFrom = Date.parse('2026-12-04T09:00:00Z')
  const linkedTo = Date.parse('2026-12-04T10:00:00Z')
  const lower = Date.parse('2026-12-04T09:00:00.200Z')
  const upper = Date.parse('2026-12-04T10:00:00.200Z')
  assert.equal(lower >= actualFrom && lower < actualTo, false)
  assert.equal(lower >= linkedFrom && lower <= linkedTo, true)
  assert.equal(upper >= actualFrom && upper < actualTo, true)
  assert.equal(upper >= linkedFrom && upper <= linkedTo, false)
})

// The recorded-paths endpoint is read by lookback length, never by the
// selected start/end bounds; these pin what the screen must say about the
// window it shows, and that an edge drills into exactly that window.

const here = dirname(fileURLToPath(import.meta.url))
const REPORT = { from: '2026-11-27T10:00:00Z', to: '2026-12-04T10:00:00Z' }
const CUSTOM = { period: 'custom' as const, from: '2026-11-01T00:00:00Z', to: '2026-11-08T00:00:00Z' }
const ROLLING = { ...CUSTOM, period: '7d' as const }
const EDGE = { to: 'used-1' }
const PRESETS = ['24h', '7d', '30d', '90d'] as const

test('a preset is a rolling window: the statement carries the bounds the server reports', () => {
  for (const period of PRESETS) {
    assert.deepEqual(recordedWindow({ ...CUSTOM, period }, REPORT), { kind: 'rolling', ...REPORT })
  }
})

test('a custom window is stated as not applied — its bounds are never passed off as the window that was read', () => {
  assert.deepEqual(recordedWindow(CUSTOM, REPORT), {
    kind: 'custom-not-applied', customFrom: CUSTOM.from, customTo: CUSTOM.to, ...REPORT,
  })
})

test('an edge drills into the explorer on the model recorded as used', () => {
  assert.deepEqual(edgeDrillParams(EDGE, recordedWindow(ROLLING, REPORT)), { model: 'used-1', ...REPORT })
  assert.deepEqual(edgeDrillParams({ to: '  used-1 ' }, recordedWindow(ROLLING, REPORT)), { model: '  used-1 ', ...REPORT })
})

test('under a custom window the drill-down carries the window actually read, not the unapplied bounds', () => {
  const params = edgeDrillParams(EDGE, recordedWindow(CUSTOM, REPORT))
  assert.deepEqual(params, { model: 'used-1', from: REPORT.from, to: REPORT.to })
})

test('a preset row drills into the window the report read — not a fresh preset anchored to the explorer clock', () => {
  for (const period of PRESETS) {
    assert.deepEqual(edgeDrillParams(EDGE, recordedWindow({ ...CUSTOM, period }, REPORT)), { model: 'used-1', ...REPORT })
  }
  // What the explorer makes of the link: bounds in it are a pinned window, whatever its clock says.
  const later = new Date('2027-01-15T09:30:00Z')
  assert.deepEqual(requestExplorerWindow({ period: 'custom', from: REPORT.from, to: REPORT.to }, later), REPORT)
  // Left as a preset instead, the same explorer would read a window the report never counted.
  assert.notDeepEqual(requestExplorerWindow({ period: '7d', from: REPORT.from, to: REPORT.to }, later), REPORT)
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

test('the coverage sentence names its non-shadow population in every locale, with all four figures', () => {
  // The server counts non-shadow requests only (routing_actual.go excludes ab_group = shadow).
  const NON_SHADOW = {
    en: 'non-shadow', ja: 'シャドウ以外', ko: '섀도우가 아닌', hi: 'गैर-शैडो', id: 'non-shadow', 'pt-BR': 'não shadow', es: 'no shadow', ar: 'من غير حركة الظل',
  }
  for (const [locale, term] of Object.entries(NON_SHADOW)) {
    const bundle = JSON.parse(readFileSync(join(here, '..', 'i18n', `${locale}.json`), 'utf8')) as { routingMap: { actualCoverage: string } }
    const copy = bundle.routingMap.actualCoverage
    const tokens = [...copy.matchAll(/\{\{(\w+)\}\}/g)].map(m => m[1]).sort().join(',')
    assert.equal(tokens, 'attributed,share,total,unattributed', `${locale}: the four figures stay interpolated`)
    assert.ok(copy.includes(term), `${locale}: the total is qualified as the non-shadow count`)
  }
})

const FLOW_ROWS: RoutingFlowRow[] = [
  { route: '/chat', agent_id: null, model_requested: 'choose', model_used: 'live', provider: null,
    attribution: 'client_terminal', terminal_rows: 7, attributed_rows: 7, unattributed_rows: 0 },
  { route: '/chat', agent_id: null, model_requested: 'choose', model_used: 'live', provider: null,
    attribution: 'cache', terminal_rows: 3, attributed_rows: 0, unattributed_rows: 3 },
  { route: '/chat', agent_id: null, model_requested: 'choose', model_used: null, provider: null,
    attribution: 'terminal_unknown', terminal_rows: 2, attributed_rows: 0, unattributed_rows: 2 },
  { route: '/other', agent_id: null, model_requested: 'choose', model_used: 'live', provider: null,
    attribution: 'unlinked', terminal_rows: 1, attributed_rows: 0, unattributed_rows: 1 },
]
const FLOW: RoutingFlowPage = {
  org_id: 'org-a', from: CUSTOM.from, to: CUSTOM.to, offset: 0, limit: 25, next_offset: 25,
  rows: FLOW_ROWS,
  coverage: { terminal_rows: 20, attributed_rows: 8, unattributed_rows: 12, attribution_share: 0.4,
    provider_identity: 'not_recorded', client_calls_exact: false },
}

test('traffic flow keeps whole row paths intact through a shared middle node', () => {
  const chart = layoutRoutingFlow(FLOW_ROWS)
  assert.deepEqual(chart.stages.map(stage => stage.map(n => [n.labels, n.terminalRows])), [
    [[['/chat', null], 12], [['/other', null], 1]],
    [[['choose'], 13]],
    [[['live', null], 11], [[null, null], 2]],
  ])
  assert.deepEqual(chart.ribbons.map(r => [r.terminalRows, r.bands.map(b => b.top), r.bands.map(b => b.width)]), [
    [7, [0, 0, 0], [84, 84, 84]],
    [3, [84, 84, 84], [36, 36, 36]],
    [2, [120, 120, 144], [24, 24, 24]],
    [1, [156, 144, 120], [12, 12, 12]],
  ])
})

test('Sankey has at most 75 nodes and 50 stage edges at the dashboard page size', () => {
  const rows = Array.from({ length: 25 }, (_, i) => ({
    ...FLOW_ROWS[0], route: `/route-${i}`, model_requested: `requested-${i}`, model_used: `used-${i}`,
  }))
  const chart = layoutRoutingFlow(rows)
  assert.deepEqual(chart.stages.map(stage => stage.length), [25, 25, 25])
  assert.equal(chart.ribbons.length, 25)
  assert.equal(chart.ribbons[0].bands.length, 3)
})

test('page counts and API coverage have separate denominators', () => {
  assert.deepEqual(describeFlowPage(FLOW), {
    state: 'rows', pageCounts: { terminal_rows: 13, attributed_rows: 7, unattributed_rows: 6 },
    attributionShare: 0.4, partial: true, paged: true,
  })
})

test('no matching terminals, an empty page and zero attribution do not collapse into one state', () => {
  const empty = describeFlowPage({ ...FLOW, rows: [], next_offset: null, coverage: {
    ...FLOW.coverage, terminal_rows: 0, attributed_rows: 0, unattributed_rows: 0, attribution_share: null,
  } })
  const later = describeFlowPage({ ...FLOW, rows: [], offset: 25, next_offset: null })
  const zero = describeFlowPage({ ...FLOW, rows: FLOW_ROWS.slice(1), next_offset: null, coverage: {
    ...FLOW.coverage, terminal_rows: 6, attributed_rows: 0, unattributed_rows: 6, attribution_share: 0,
  } })
  assert.deepEqual([empty.state, empty.attributionShare, empty.partial], ['empty-window', null, false])
  assert.deepEqual([later.state, later.paged, later.attributionShare], ['empty-page', true, 0.4])
  assert.deepEqual([zero.state, zero.attributionShare, zero.partial], ['rows', 0, true])
})

test('flow scope preserves concrete date bounds and exact filter values, not the explorer query or timezone', () => {
  const hash = new URLSearchParams('flow_route=%2Fchat%20&flow_agent_id=agent&flow_model_requested=a%2Bb&flow_model_used=used&query=model%3Dother&tz=Asia%2FTokyo')
  assert.deepEqual(routingFlowScope({ ...CUSTOM, org: ' org-a ' }, hash), {
    org_id: 'org-a', from: CUSTOM.from, to: CUSTOM.to,
    route: '/chat ', agent_id: 'agent', model_requested: 'a+b', model_used: 'used',
  })
  assert.deepEqual(routingFlowScope({ ...ROLLING, org: 'org-b' }, new URLSearchParams()), {
    org_id: 'org-b', from: CUSTOM.from, to: CUSTOM.to,
    route: '', agent_id: '', model_requested: '', model_used: '',
  })
})
