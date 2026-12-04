import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

// CV-01 (V01 rendering child): the routing map's state wiring, pinned at
// source level (the JSX pages cannot execute under the node strip-types
// harness; the pure view model they render IS executed in
// src/lib/routingTopology.test.ts, and the API error branches in
// src/api/routing.test.ts):
//
//   - failure is honest: the map is cleared (no stale rows painted as
//     current), and the notice copy branches on the status the API contract
//     defines (401/403 session/permission; 404 foreign-org OR
//     member-without-permission — indistinguishable by design; anything
//     else is a plain failure) with ONE next action: retry;
//   - reloading with a previous map is stale, not loading-from-scratch:
//     the old configuration stays visible under a stale notice;
//   - partial is named, not hidden: configured-but-unregistered targets
//     (missingTargetNames) get a partial notice; the graph renders them as
//     dashed phantoms (pinned in routingGraph.test.ts);
//   - the graph is the topology visualizer: lanes alias → rule → model →
//     provider, uniform edge width (width is never traffic), the olive
//     selected path, icon+text status, motion only under
//     prefers-reduced-motion: no-preference.

const here = dirname(fileURLToPath(import.meta.url))
const src = (...parts: string[]): string => readFileSync(join(here, ...parts), 'utf8')

describe('CV-01 routing map states (V01 rendering child)', () => {
  it('RoutingMapPage: failure branches on the status contract and always offers retry', () => {
    const page = src('RoutingMapPage.tsx')
    assert.match(page, /status === 401 \|\| status === 403\) return t\('routingMap\.mapSessionRequired'\)/,
      '401/403 is a session/permission problem with its own copy')
    assert.match(page, /status === 404\) return t\('routingMap\.mapNoAccess'\)/,
      '404 says both possible causes — the API deliberately does not distinguish them')
    assert.match(page, /return t\('routingMap\.mapFailed'\)/, 'any other failure is the plain load-failure copy')
    assert.match(page, /action=\{\{ label: t\('common\.retry'\), onClick: onRetry \}\}/,
      'the one useful next action is retry')
    assert.match(page, /onRetry=\{\(\) => setMapTick\(n => n \+ 1\)\} \/>/,
      'retry bumps the tick that re-runs the map effect')
  })

  it('RoutingMapPage: a failed load drops the stale map and records why', () => {
    const page = src('RoutingMapPage.tsx')
    assert.match(page, /\.catch\(\(err: unknown\) => \{[\s\S]*?setMap\(null\)[\s\S]*?setMapState\('failed'\)/,
      'failure clears the map — old data is never painted as current')
    assert.match(page, /err instanceof ApiError \? \{ status: err\.status, message: err\.message \} : \{ message: String\(err\) \}/,
      'the HTTP status is captured for the copy branch')
    assert.match(page, /import \{ ApiError \} from '\.\.\/api\/transport'/, 'ApiError comes from the transport layer')
  })

  it('RoutingMapPage: reloading with a map is stale, not loading-from-scratch', () => {
    const page = src('RoutingMapPage.tsx')
    assert.match(page, /if \(mapState === 'loading'\) \{\s*return map === null\s*\?\s*<StateNotice state="loading" \/>\s*: <StateNotice state="stale" message=\{t\('routingMap\.mapStale'\)\} \/>\s*\}/,
      'loading-with-map is the stale notice; loading-without-map is loading')
    assert.match(page, /map !== null && \(mapState === 'ready' \|\| mapState === 'loading'\)/,
      'the previous configuration stays visible while reloading')
  })

  it('RoutingMapPage: partial input is named through missingTargetNames', () => {
    const page = src('RoutingMapPage.tsx')
    assert.match(page, /import \{ missingTargetNames \} from '\.\.\/lib\/routingTopology'/,
      'the partial input is the pure model over the payload, not a UI re-derivation')
    assert.match(page, /const missingTargets = useMemo\(\(\) => \(map === null \? \[\] : missingTargetNames\(map\)\), \[map\]\)/,
      'recomputed per map, null-safe')
    assert.match(page, /<MissingTargetsNotice names=\{missingTargets\} \/>/, 'rendered above the payload views')
    assert.match(page, /state="partial"[\s\S]*?message=\{t\('routingMap\.mapPartial'\)\}/,
      'a partial StateNotice, never a fake complete view')
    assert.match(page, /if \(names\.length === 0\) return null/, 'absent when the input is complete')
  })

  it('RoutingGraph: renders the topology model — lanes, uniform edges, olive path', () => {
    const graph = src('..', 'components', 'astra', 'RoutingGraph.tsx')
    assert.match(graph, /import \{[\s\S]*?buildTopology, focusTopology, layoutTopology, selectionPath,[\s\S]*?\} from '\.\.\/\.\.\/lib\/routingTopology'/,
      'the component consumes the pure topology view model')
    const edgeView = graph.slice(graph.indexOf('function TopoEdgeView'), graph.indexOf('function TopoNodeView'))
    assert.match(graph, /const EDGE_W = 1\.5/, 'one edge width constant')
    assert.match(edgeView, /strokeWidth=\{EDGE_W\}/, 'every edge uses it')
    assert.doesNotMatch(edgeView, /strokeWidth=\{[^}]*\?/, 'edge width never branches — width would read as traffic volume')
    assert.match(graph, /onPath\) return \{ stroke: 'var\(--astra-selection\)'/,
      'the selected path is olive, through the astra selection token')
    assert.match(graph, /hasSelection && !onPath \? 0\.35 : 1/, 'selection dims off-path content instead of widening anything')
    const bandBlock = graph.slice(graph.indexOf('const BAND_KEY'), graph.indexOf('const NAV:'))
    for (const key of ['laneAliases', 'laneRules', 'laneModels', 'laneProviders']) {
      assert.ok(bandBlock.includes(`'routingMap.${key}'`), `${key} lives in the BAND_KEY map`)
    }
    const bands = [...graph.matchAll(/'routingMap\.lane(?:Aliases|Rules|Models|Providers)'/g)]
    assert.equal(bands.length, 4, 'lane titles are not scattered — only the BAND_KEY map names them')
    assert.match(graph, /BAND_KEY: Record<TopoBand, string>/, 'all four bands titled')
    assert.match(graph, /'\u25CF' : '\u25CB'/, "registry status carries a \u25CF/\u25CB icon next to its text")
    assert.match(graph, /className="routing-topo"/, 'the svg opts into the motion rules')
  })

  it('RoutingGraph: the honest-error affordances survive the rewrite', () => {
    const graph = src('..', 'components', 'astra', 'RoutingGraph.tsx')
    for (const testid of [
      'routing-graph',
      'routing-graph-canvas',
      'routing-graph-search',
      'routing-graph-reset',
      'routing-graph-count',
      'routing-graph-edge',
      'routing-graph-node-',
      'routing-graph-inspector',
      'routing-graph-mode-config',
      'routing-graph-mode-recorded',
      'routing-graph-mode-simulation',
    ]) {
      assert.ok(graph.includes(`"${testid}`) || graph.includes(`\`${testid}`) || graph.includes(testid),
        `${testid} testid preserved`)
    }
    assert.match(graph, /<StateNotice state="empty" message=\{t\('routingMap\.graphEmpty'\)\} \/>/,
      'an empty registry is an explicit empty state, not a blank canvas')
    assert.match(graph, /flowOut[\s\S]*?edge\.owner === nodeId/, 'chain ownership still reads as outgoing flow')
  })

  it('index.css: topology transitions, none under prefers-reduced-motion', () => {
    const css = src('..', 'index.css')
    assert.match(css, /\.routing-topo \.topo-edge,\s*\.routing-topo \.topo-node \{\s*transition: opacity 140ms ease-out, stroke 140ms ease-out;\s*\}/,
      'opacity/stroke-only ease for selection')
    const reduced = css.match(/@media \(prefers-reduced-motion: reduce\) \{[\s\S]*?\n\}/)
    assert.ok(reduced !== null, 'the reduced-motion block exists')
    assert.match(reduced![0], /\.routing-topo \.topo-edge,\s*\.routing-topo \.topo-node \{ transition: none; \}/,
      'selection eases are disabled there')
  })
})

// CUI-04-03 (routing actual/snapshot UI leaf): the same pinning rationale as
// the CV-01 blocks above — the JSX page cannot execute under the node
// strip-types harness, so the panel wiring and the status-branched copy are
// pinned at source level here, while the wrappers' URL/query/payload
// contract and their ApiError surfacing run for real in
// src/api/routing.test.ts (the Go side of the contract is pinned by
// services/admin/handlers/routing_actual_snapshot_test.go).
describe('CUI-04-03 recorded paths and snapshot panels', () => {
  const page = src('RoutingMapPage.tsx')
  const actual = page.slice(page.indexOf('// ===== Recorded request paths'), page.indexOf('// ===== Active routing snapshot'))
  const snapshot = page.slice(page.indexOf('// ===== Active routing snapshot'))

  it('RoutingMapPage: mounts both panels inside the org scope, no second period control', () => {
    assert.match(page, /import \{[\s\S]*?getRoutingActual[\s\S]*?getRoutingSnapshot[\s\S]*?\} from '\.\.\/api\/routing'/,
      'both new wrappers come from the routing API module')
    assert.match(page, /<ActualPanel org=\{org\} period=\{healthPeriod\} \/>/,
      'the recorded-paths panel reuses the shared GlobalScope period (healthPeriodParam vocabulary)')
    assert.match(page, /<SnapshotPanel org=\{org\} \/>/,
      'the snapshot panel needs only the org — it is a point-in-time read, not windowed')
  })

  it('ActualPanel: fetches the shared window; failure is honest and offers retry', () => {
    assert.match(actual, /data-testid="routing-actual"/, 'the panel is addressable as a unit')
    assert.match(actual, /getRoutingActual\(org, period\)/, 'fetches org + the shared period')
    assert.match(actual, /const g = \+\+actualGen\.current/, 'stale responses are ignored by generation')
    assert.match(actual, /\.catch\(\(err: unknown\) => \{[\s\S]*?setReport\(null\)[\s\S]*?setState\('failed'\)/,
      'a failed load drops the stale rows — old data is never painted as current')
    assert.match(actual, /err instanceof ApiError \? \{ status: err\.status, message: err\.message \} : \{ message: String\(err\) \}/,
      'the HTTP status is captured for the copy branch')
  })

  it('ActualPanel: the copy branches on the same status contract as the map', () => {
    assert.match(actual, /if \(status === 401 \|\| status === 403\) return t\('routingMap\.actualSessionRequired'\)/,
      '401/403 is a session/permission problem with its own copy')
    assert.match(actual, /if \(status === 404\) return t\('routingMap\.actualNoAccess'\)/,
      '404 says both possible causes — foreign org or member without analytics permission, indistinguishable by design')
    assert.match(actual, /return t\('routingMap\.actualFailed'\)/, 'any other failure is the plain load-failure copy')
    assert.match(actual, /action=\{\{ label: t\('common\.retry'\), onClick: \(\) => setTick\(n => n \+ 1\) \}\}/,
      'the one useful next action is retry')
    assert.match(actual, /empty=\{t\('routingMap\.emptyActual'\)\}/,
      'an empty window is an honest empty state, not an error')
  })

  it('ActualTable: the API numbers as-is, share as percent, explorer drill-down', () => {
    assert.match(actual, /key: 'from', header: t\('routingMap\.colRequested'\), type: 'text', mono: true/)
    assert.match(actual, /key: 'to', header: t\('routingMap\.colUsed'\), type: 'text', mono: true/)
    assert.match(actual, /key: 'requests', header: t\('routingMap\.colRequests'\), format: 'number', align: 'right'/)
    assert.match(actual, /key: 'share', header: t\('routingMap\.colShare'\), format: 'percent', align: 'right'/,
      'edge share is the API fraction (of attributed traffic) formatted as a percent')
    assert.match(actual, /report\.coverage\.attributed_requests[\s\S]*?report\.coverage\.total_requests[\s\S]*?report\.coverage\.unattributed_requests/,
      'the coverage sentence interpolates the API coverage fields — never re-derived client-side')
    assert.match(actual, /formatPercentRatio\(report\.coverage\.share, uiLocale\(\)\)/,
      'the coverage share renders locale-formatted')
    assert.match(actual, /renderActions=\{e => <RequestsLink model=\{e\.to\} \/>/,
      'each edge drills into the request explorer on the model that served it (UI contract #9)')
  })

  it('SnapshotPanel: fetches once per org; failure copy and retry follow the same contract', () => {
    assert.match(snapshot, /data-testid="routing-snapshot"/, 'the panel is addressable as a unit')
    assert.match(snapshot, /getRoutingSnapshot\(org\)/, 'fetches the org snapshot')
    assert.match(snapshot, /const g = \+\+snapshotGen\.current/, 'stale responses are ignored by generation')
    assert.match(snapshot, /\.catch\(\(err: unknown\) => \{[\s\S]*?setSnap\(null\)[\s\S]*?setState\('failed'\)/,
      'a failed load drops the stale snapshot')
    assert.match(snapshot, /if \(status === 401 \|\| status === 403\) return t\('routingMap\.snapshotSessionRequired'\)/,
      '401/403 is a session/permission problem with its own copy')
    assert.match(snapshot, /if \(status === 404\) return t\('routingMap\.snapshotNoAccess'\)/,
      '404 says both possible causes — foreign org or member without routing permission')
    assert.match(snapshot, /return t\('routingMap\.snapshotFailed'\)/, 'any other failure is the plain load-failure copy')
    assert.match(snapshot, /action=\{\{ label: t\('common\.retry'\), onClick: \(\) => setTick\(n => n \+ 1\) \}\}/,
      'the one useful next action is retry')
    assert.match(snapshot, /empty=\{t\('routingMap\.emptySnapshot'\)\}/,
      'no active overrides is an honest empty state — the base map routes traffic')
  })

  it('SnapshotTable: evaluation-order columns, capture time, explorer drill-down', () => {
    assert.match(snapshot, /rows=\{snap\.active_overrides\}/,
      'the table is the active overrides in the API evaluation order (priority DESC)')
    assert.match(snapshot, /key: 'match_expr', header: t\('routingMap\.colRule'\), type: 'text', mono: true/)
    assert.match(snapshot, /key: 'priority', header: t\('routingMap\.colPriority'\), type: 'number', align: 'right'/)
    assert.match(snapshot, /key: 'target_model', header: t\('routingMap\.colTarget'\), type: 'text', mono: true/)
    assert.match(snapshot, /formatDateTime\(snap\.captured_at\)/,
      'the capture time renders through the shared locale-aware formatter')
    assert.match(snapshot, /renderActions=\{o => <RequestsLink model=\{o\.target_model\} \/>/,
      'each override drills into the request explorer on its target (UI contract #9)')
  })

  it('RoutingGraph: the recorded mode stays a disabled placeholder — the aggregate ships as the table', () => {
    const graph = src('..', 'components', 'astra', 'RoutingGraph.tsx')
    assert.match(graph, /disabled aria-describedby="routing-graph-mode-recorded-reason"/,
      'the recorded-paths graph overlay is not wired; flipping the radio without the overlay would lie')
  })
})
