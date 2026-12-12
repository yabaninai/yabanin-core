import { globalOrgRevision } from '../lib/globalScope.ts'
import { guardCostScopeChange } from '../lib/costScopeRevision.ts'

type CostScope = { orgId: string; provider: string }

export function costScopeChange(
  revision: number, orgId: string, setOrg: (org: string) => void, setProvider: (provider: string) => void,
): (next: CostScope) => void {
  return guardCostScopeChange(revision, globalOrgRevision, next => {
    if (next.orgId !== orgId) setOrg(next.orgId)
    setProvider(next.provider)
  })
}
