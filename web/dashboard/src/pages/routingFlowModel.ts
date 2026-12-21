import { ROUTING_FLOW_FILTERS, type RoutingFlowScope, type RoutingFlowPage, type RoutingFlowRow } from '../api/routing.ts'
import type { GlobalScopeState } from '../lib/globalScope.ts'

export function routingFlowScope(scope: Pick<GlobalScopeState, 'org' | 'from' | 'to'>, hash: URLSearchParams): RoutingFlowScope {
  const selection: RoutingFlowScope = { org_id: scope.org.trim(), from: scope.from, to: scope.to }
  for (const key of ROUTING_FLOW_FILTERS) selection[key] = hash.get(`flow_${key}`) ?? ''
  return selection
}

export function describeFlowPage(page: RoutingFlowPage) {
  const { coverage, rows, offset, next_offset } = page
  const state = coverage.terminal_rows === 0 ? 'empty-window' : rows.length === 0 ? 'empty-page' : 'rows'
  const pageCounts = { terminal_rows: 0, attributed_rows: 0, unattributed_rows: 0 }
  for (const row of rows) {
    pageCounts.terminal_rows += row.terminal_rows
    pageCounts.attributed_rows += row.attributed_rows
    pageCounts.unattributed_rows += row.unattributed_rows
  }
  return {
    state, pageCounts, attributionShare: coverage.attribution_share,
    partial: coverage.unattributed_rows > 0,
    paged: offset > 0 || next_offset !== null,
  }
}

export function flowRowId(row: RoutingFlowRow): string {
  return JSON.stringify([row.route, row.agent_id, row.model_requested, row.model_used, row.provider, row.attribution])
}

type Labels = readonly (string | null)[]
interface FlowNode {
  id: string
  labels: Labels
  terminalRows: number
  top: number
  width: number
  usedWidth: number
}

function stageLabels(row: RoutingFlowRow): Labels[] {
  return [[row.route, row.agent_id], [row.model_requested], [row.model_used, row.provider]]
}

function groupStage(labels: Labels[], rows: readonly RoutingFlowRow[]) {
  const nodes = new Map<string, FlowNode>()
  const pathNodes = labels.map((parts, i) => {
    const id = JSON.stringify(parts)
    const node = nodes.get(id) ?? { id, labels: parts, terminalRows: 0, top: 0, width: 0, usedWidth: 0 }
    node.terminalRows += rows[i].terminal_rows
    nodes.set(id, node)
    return node
  })
  return { pathNodes, nodes: [...nodes.values()] }
}

function placeNodes(nodes: FlowNode[], scale: number): number {
  let top = 0
  for (const node of nodes) {
    node.top = top
    node.width = node.terminalRows * scale
    top += Math.max(node.width, 24) + 12
  }
  return top
}

function takeBand(node: FlowNode, width: number) {
  const top = node.top + node.usedWidth
  node.usedWidth += width
  return { top, width }
}

export function layoutRoutingFlow(rows: readonly RoutingFlowRow[]) {
  const paths = rows.map(stageLabels)
  const stages = [0, 1, 2].map(i => groupStage(paths.map(path => path[i]), rows))
  const total = rows.reduce((sum, row) => sum + row.terminal_rows, 0)
  const scale = 156 / Math.max(1, total)
  const height = Math.max(0, ...stages.map(stage => placeNodes(stage.nodes, scale)))

  // Reuse each row's slot on both sides of the middle node so merges do not imply new paths.
  const ribbons = rows.map((row, i) => ({
    id: flowRowId(row), terminalRows: row.terminal_rows,
    bands: stages.map(stage => takeBand(stage.pathNodes[i], row.terminal_rows * scale)),
  }))
  return { stages: stages.map(stage => stage.nodes), ribbons, height }
}
