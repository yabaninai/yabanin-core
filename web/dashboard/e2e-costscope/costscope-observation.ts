export type ScopeObservation = {
  order: number
  kind: 'trusted-b-click' | 'fetch-start'
  path?: string
  org?: string | null
  optionId?: string
}

const B = '22222222-2222-4222-8222-222222222222'

export function isCostPath(path: string) {
  return path === '/api/analytics/cost' || /^\/api\/analytics\/[^/]*\/cost$/.test(path)
}

export function costScope(path: string): string | null {
  return path.match(/^\/api\/analytics\/([^/]*)\/cost$/)?.[1] || null
}

export function bReadsFollowTrustedClick(trace: ScopeObservation[]) {
  const clicks = trace.filter(event => event.kind === 'trusted-b-click' && event.optionId === `org-switcher-option-${B}`)
  if (clicks.length !== 1) return false
  const clickOrder = clicks[0].order
  const costReads = trace.filter(event => event.kind === 'fetch-start' && event.path === `/api/analytics/${B}/cost`)
  const dimensionReads = trace.filter(event => event.kind === 'fetch-start' && event.path === '/api/admin/dimensions/components' && event.org === B)
  return costReads.length > 0 && dimensionReads.length > 0 && [...costReads, ...dimensionReads].every(event => event.order > clickOrder)
}
