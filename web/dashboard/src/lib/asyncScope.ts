// Associate each request with the scope that started it.
export interface AsyncScope {
  org: string
  epoch: number
}

export function isCurrentScope(seen: AsyncScope, current: AsyncScope): boolean {
  return seen.org === current.org && seen.epoch === current.epoch
}
