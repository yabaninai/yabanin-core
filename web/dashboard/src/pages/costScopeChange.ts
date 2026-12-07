import { globalOrgRevision } from '../lib/globalScope'
import { guardCostScopeChange } from '../lib/costScopeRevision'

type CostScope = { orgId: string; provider: string }

export function costScopeChange(
  revision: number, orgId: string, setOrg: (org: string) => void, setProvider: (provider: string) => void,
): (next: CostScope) => void {
  return guardCostScopeChange(revision, globalOrgRevision, next => {
    if (next.orgId !== orgId) setOrg(next.orgId)
    setProvider(next.provider)
  })
}
