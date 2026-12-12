export interface CostScopeDraft {
  orgId: string
  provider: string
}

export function guardCostScopeChange(
  revision: number,
  currentRevision: () => number,
  apply: (scope: CostScopeDraft) => void,
): (scope: CostScopeDraft) => void {
  return scope => {
    if (currentRevision() !== revision) return
    apply(scope)
  }
}
