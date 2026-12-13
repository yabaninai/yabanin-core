import assert from 'node:assert/strict'
import test from 'node:test'
import { bReadsFollowTrustedClick, costScope, isCostPath, type ScopeObservation } from './costscope-observation.ts'

const B = '22222222-2222-4222-8222-222222222222'

test('omitted and empty organization Cost paths remain observed as unscoped', () => {
  for (const path of ['/api/analytics/cost', '/api/analytics//cost']) {
    assert.equal(isCostPath(path), true)
    assert.equal(costScope(path), null)
  }
  assert.equal(costScope(`/api/analytics/${B}/cost`), B)
})

test('valid B reads from both endpoints follow the trusted click', () => {
  const trace: ScopeObservation[] = [
    { order: 2, kind: 'trusted-b-click', optionId: `org-switcher-option-${B}` },
    { order: 3, kind: 'fetch-start', path: `/api/analytics/${B}/cost`, org: B },
    { order: 4, kind: 'fetch-start', path: '/api/admin/dimensions/components', org: B },
  ]
  assert.equal(bReadsFollowTrustedClick(trace), true)
})

test('an earlier B read fails even when a later B read follows the click on either endpoint', () => {
  const click: ScopeObservation = { order: 2, kind: 'trusted-b-click', optionId: `org-switcher-option-${B}` }
  const laterReads: ScopeObservation[] = [
    { order: 3, kind: 'fetch-start', path: `/api/analytics/${B}/cost`, org: B },
    { order: 4, kind: 'fetch-start', path: '/api/admin/dimensions/components', org: B },
  ]
  const earlyReads: ScopeObservation[] = [
    { order: 1, kind: 'fetch-start', path: `/api/analytics/${B}/cost`, org: B },
    { order: 1, kind: 'fetch-start', path: '/api/admin/dimensions/components', org: B },
  ]
  for (const earlyRead of earlyReads) {
    assert.equal(bReadsFollowTrustedClick([click, ...laterReads, earlyRead]), false)
  }
})
