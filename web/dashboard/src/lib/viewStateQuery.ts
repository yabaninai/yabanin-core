// Kept apart from viewState.ts so the shell's startup bundle never loads the YQL parser.
import { INSPECT_PARAM, readInspectRowKeys } from './inspectUrl.ts'
import { parseYQL, serializeYQL, type YqlClause, type YqlNode, type YqlOrder } from './queryLang.ts'
import {
  isViewResourceId, readViewOrg, readViewWindow, SELECTED_REQUEST_PARAM, singleParam,
  type ParsedRequestView, type RequestSelection,
} from './viewState.ts'

function readSelection(params: URLSearchParams, key: string): RequestSelection | undefined {
  const raw = singleParam(params, key)?.trim()
  if (!raw) return undefined
  const prefix = 'request:'
  if (raw.includes(':') && !raw.startsWith(prefix)) return undefined
  const id = raw.startsWith(prefix) ? raw.slice(prefix.length) : raw
  if (!id || !isViewResourceId(id)) return undefined
  // Preserve blank and repeated row keys for the server's strict selector check.
  return { id, rowKeys: readInspectRowKeys(params) ?? [] }
}

function readQuery(params: URLSearchParams): string | null {
  const supplied = singleParam(params, 'query')
  if (params.has('query') && supplied === undefined) return null
  const query = supplied ?? ''
  const parsed = parseYQL(query)
  if (!parsed.ok) return null
  const model = params.getAll('model')
  const task = params.getAll('task')
  if (model.length > 1 || task.length > 1) return null
  const root = withLegacyFilter(withLegacyFilter(parsed.root, 'model', model[0]), 'task', task[0])
  if (root === parsed.root) return query
  const combined = serializeYQL(root, parsed.order)
  return roundTripsQuery(combined, root, parsed.order) ? combined : null
}

function roundTripsQuery(query: string, root: YqlNode | null, order: YqlOrder | null): boolean {
  const reparsed = parseYQL(query)
  // YQL has no quote escaping: a parseable result can still change the literal.
  return reparsed.ok && JSON.stringify([reparsed.root, reparsed.order]) === JSON.stringify([root, order])
}

function withLegacyFilter(root: YqlNode | null, field: 'model' | 'task', value: string | undefined): YqlNode | null {
  const id = value?.trim()
  if (!id) return root
  const clause: YqlClause = { kind: 'clause', field, op: '=', values: [id] }
  return root ? { kind: 'binary', op: 'AND', left: root, right: clause } : clause
}

export function parseViewState(params: URLSearchParams): ParsedRequestView {
  const requested = singleParam(params, 'view')
  const scope = { org: readViewOrg(params), window: readViewWindow(params), query: readQuery(params) }
  if (requested === 'table') return { ...scope, view: 'table', selected: readSelection(params, SELECTED_REQUEST_PARAM) }
  if (requested === 'inspector' || !params.has('view')) {
    const selected = readSelection(params, INSPECT_PARAM)
    if (selected) return { ...scope, view: 'inspector', selected }
  }
  return { ...scope, view: 'table', selected: undefined }
}
