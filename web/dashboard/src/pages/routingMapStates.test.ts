import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

// Source pins for the routing-map GRAPH and its motion rules (the pure view
// model the graph renders IS executed in src/lib/routingTopology.test.ts and
// src/lib/routingGraph.test.ts):
//
//   - partial is named, not hidden: configured-but-unregistered targets
//     render as dashed phantoms (missingTargetNames in
//     src/lib/routingTopology.test.ts);
//   - the graph is the topology visualizer: lanes alias → rule → model →
//     provider, uniform edge width (width is never traffic), the olive
//     selected path, icon+text status, motion only under
//     prefers-reduced-motion: no-preference.
//
// The page's own behavior (state wiring, org switching, failure copy,
// windows, drill-downs, envelopes) is executed for real in
// src/pages/routingMapPage.test.ts (real Chromium), src/lib/scopedRead.test.ts,
// src/pages/routingMapModel.test.ts and src/api/routing.test.ts.

const here = dirname(fileURLToPath(import.meta.url))
const src = (...parts: string[]): string => readFileSync(join(here, ...parts), 'utf8')

describe('Routing map graph and motion pins', () => {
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
