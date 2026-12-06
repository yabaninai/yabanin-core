import { parseYQL, YQL_MAX_LEN, type YqlNode } from './queryLang.ts'

export interface DrillScope {
  org: string
  from: string
  to: string
  filter: string
  tz?: string
}

export function sameDrillScope(a: DrillScope | null, b: DrillScope): boolean {
  return a !== null && a.org === b.org && a.from === b.from && a.to === b.to && a.filter === b.filter && a.tz === b.tz
}

export function composeDrillYql(filter: unknown, constraints: string | null): string | null {
  if (typeof filter !== 'string' || constraints === null) return null
  const point = predicate(constraints)
  if (point === null) return null
  let query = point
  if (filter !== '') {
    const applied = predicate(filter)
    if (applied === null) return null
    query = `(${applied}) and (${point})`
  }
  if (new TextEncoder().encode(query).length > YQL_MAX_LEN) return null
  return predicate(query) === null ? null : query
}

function predicate(query: string): string | null {
  const parsed = parseYQL(query)
  return parsed.ok && parsed.root && !parsed.order ? parsed.canonical : null
}

function hasRelativeTime(node: YqlNode): boolean {
  if (node.kind === 'binary') return hasRelativeTime(node.left) || hasRelativeTime(node.right)
  if (node.kind === 'not') return hasRelativeTime(node.child)
  return node.field === 'created' && node.values.some(value => /^(now|-\d+[smhdw])$/i.test(value))
}

// Relative timestamps are resolved by the server at each request, not at the board window.
export function composeBoardYql(filter: unknown, constraints: string | null): string | null {
  const query = composeDrillYql(filter, constraints)
  if (query === null) return null
  const parsed = parseYQL(query)
  return parsed.ok && parsed.root && !hasRelativeTime(parsed.root) ? query : null
}
