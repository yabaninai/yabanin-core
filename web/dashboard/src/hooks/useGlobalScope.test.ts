import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { describe, it } from 'node:test'
import { fileURLToPath } from 'node:url'
import { orgParamInUrl, resolveScopeOrg, type ScopeOrgOption } from './useGlobalScope.ts'
import { createElement } from 'react'
import { renderToString } from 'react-dom/server'
import { globalOrgRevision, useGlobalScope } from '../lib/globalScope.ts'
import { costScopeChange } from '../pages/costScopeChange.ts'

// hooks/useGlobalScope.ts). The store (lib/globalScope.ts) already folds the
// remembered last org into `currentOrg`, so '' here means: no explicit ?org=
// AND no memory.

const ORG_A: ScopeOrgOption = { id: 'org-a', name: 'Alpha' }
const ORG_B: ScopeOrgOption = { id: 'org-b', name: 'Beta' }
const ROOT = { identityKnown: true, isRoot: true, memberships: [] as ScopeOrgOption[] }
const IDENTITY_UNKNOWN = { identityKnown: false, isRoot: false, memberships: [] as ScopeOrgOption[] }

it('recognizes explicit empty and nonempty org in either URL query', () => {
  const prior = Object.getOwnPropertyDescriptor(globalThis, 'window')
  try {
    for (const [url, expected] of [
      ['https://example.test/?org=org-a#cost', true],
      ['https://example.test/?org=#cost', true],
      ['https://example.test/#cost?org=', true],
      ['https://example.test/?other=org#cost', false],
    ] as const) {
      Object.defineProperty(globalThis, 'window', { configurable: true, value: { location: new URL(url) } })
      assert.equal(orgParamInUrl(), expected, url)
    }
  } finally {
    if (prior) Object.defineProperty(globalThis, 'window', prior)
    else Reflect.deleteProperty(globalThis, 'window')
  }
})

it('rejects a stale Cost draft after same-org reselect and accepts a fresh change', () => {
  if (process.env.YABANIN_COST_SCOPE_STORE_CHILD !== '1') {
    const child = spawnSync(process.execPath, [
      '--test', '--experimental-strip-types', fileURLToPath(import.meta.url),
    ], {
      encoding: 'utf8',
      env: { ...process.env, YABANIN_COST_SCOPE_STORE_CHILD: '1' },
    })
    assert.equal(child.status, 0, `${child.stdout}\n${child.stderr}`)
    return
  }

  let url = new URL('https://example.test/#cost?org=org-b&provider=current')
  const writes: string[] = []
  const priorWindow = Object.getOwnPropertyDescriptor(globalThis, 'window')
  // @ts-expect-error minimal browser boundary for the real store
  globalThis.window = {
    get location() { return url },
    history: { replaceState: (_a: unknown, _b: unknown, value: string) => {
      url = new URL(value, url)
      writes.push(url.href)
    } },
  }
  try {
    let scope!: ReturnType<typeof useGlobalScope>
    function Capture() { scope = useGlobalScope(); return null }
    renderToString(createElement(Capture))
    scope.setOrg('org-b')
    const providers: string[] = []
    const oldBlur = costScopeChange(globalOrgRevision(), 'org-b', scope.setOrg, p => providers.push(p))
    const beforeReselect = globalOrgRevision()
    scope.setOrg('org-b')
    assert.equal(globalOrgRevision(), beforeReselect + 1)
    const selectedUrl = url.href
    const selectedWrites = writes.length
    oldBlur({ orgId: 'org-a', provider: 'old-draft' })
    assert.equal(url.href, selectedUrl, 'stale blur must not restore the old org in the URL')
    assert.equal(writes.length, selectedWrites)
    assert.deepEqual(providers, [])

    const freshBlur = costScopeChange(globalOrgRevision(), 'org-b', scope.setOrg, p => providers.push(p))
    freshBlur({ orgId: 'org-a', provider: 'fresh' })
    assert.equal(url.hash, '#cost?org=org-a&provider=current&period=7d')
    assert.deepEqual(providers, ['fresh'])
  } finally {
    if (priorWindow) Object.defineProperty(globalThis, 'window', priorWindow)
    else Reflect.deleteProperty(globalThis, 'window')
  }
})

describe('shell scope auto-selection (IMP-31)', () => {
  it('a deep link with ?org= always wins — even against the identity', () => {
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: true, currentOrg: 'org-z', listedOrgs: [ORG_A],
    }), 'org-z')
    assert.equal(resolveScopeOrg({
      explicitInUrl: true, identityKnown: true, isRoot: false,
      currentOrg: 'not-mine', memberships: [ORG_A], listedOrgs: null,
    }), 'not-mine', 'the server arbitrates a member deep link to a foreign org')
  })

  it('while the identity is unknown nothing is rewritten (no flicker, no 403-bait)', () => {
    assert.equal(resolveScopeOrg({
      ...IDENTITY_UNKNOWN, explicitInUrl: false, currentOrg: '', listedOrgs: null,
    }), '')
    assert.equal(resolveScopeOrg({
      ...IDENTITY_UNKNOWN, explicitInUrl: false, currentOrg: 'org-a', listedOrgs: [ORG_A],
    }), 'org-a')
  })

  it('a member is pinned to their own organizations; the single org is automatic', () => {
    assert.equal(resolveScopeOrg({
      explicitInUrl: false, identityKnown: true, isRoot: false,
      currentOrg: '', memberships: [ORG_A], listedOrgs: null,
    }), 'org-a', 'the only org is selected automatically')
    assert.equal(resolveScopeOrg({
      explicitInUrl: false, identityKnown: true, isRoot: false,
      currentOrg: 'org-b', memberships: [ORG_A, ORG_B], listedOrgs: null,
    }), 'org-b', 'a remembered org the caller still owns is kept')
    assert.equal(resolveScopeOrg({
      explicitInUrl: false, identityKnown: true, isRoot: false,
      currentOrg: 'org-gone', memberships: [ORG_A, ORG_B], listedOrgs: null,
    }), 'org-a', 'an org the caller lost falls back to the first membership')
    assert.equal(resolveScopeOrg({
      explicitInUrl: false, identityKnown: true, isRoot: false,
      currentOrg: '', memberships: [], listedOrgs: null,
    }), '', 'a member without memberships keeps the scope (server arbitrates)')
  })

  it('root: the last org is kept; only a single-org directory auto-selects', () => {
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: 'org-b', listedOrgs: [ORG_A, ORG_B],
    }), 'org-b', 'the remembered org beats "All organizations"')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: '', listedOrgs: [ORG_A],
    }), 'org-a', 'the only org is selected automatically')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: '', listedOrgs: [ORG_A, ORG_B],
    }), '', 'several orgs keep the root "All organizations" default')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: '', listedOrgs: [],
    }), '', 'an empty directory keeps "All organizations"')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: '', listedOrgs: null,
    }), '', 'a not-yet-loaded directory does not guess')
  })

  it('root: a remembered org that resolves nowhere is re-anchored (stale demo DB)', () => {
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: 'org-gone', listedOrgs: [ORG_A],
    }), 'org-a', 'the single listed org is adopted')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: 'org-gone', listedOrgs: [ORG_A, ORG_B],
    }), '', 'several orgs fall back to the honest "All organizations" view')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: 'org-b', memberships: [ORG_B], listedOrgs: [ORG_A],
    }), 'org-b', 'a root membership still anchors the org')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: 'org-gone', listedOrgs: null,
    }), 'org-gone', 'an unloaded directory does not guess')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: false, currentOrg: 'org-gone', listedOrgs: [],
    }), 'org-gone', 'an empty directory does not guess either')
    assert.equal(resolveScopeOrg({
      ...ROOT, explicitInUrl: true, currentOrg: 'org-gone', listedOrgs: [ORG_A],
    }), 'org-gone', 'a deep link still wins even against a stale org')
  })
})
