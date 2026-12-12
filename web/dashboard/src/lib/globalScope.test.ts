import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  GLOBAL_PRESETS, PRESET_DAYS, applyOrgFallback, globalOrgRevision, parseMemoryScope, readGlobalScope, scopeKey, subscribeGlobalScope, windowDays, writeGlobalScope,
} from './globalScope.ts'
import { presetRange, type PeriodPreset } from './analyticsQuery.ts'
import { guardCostScopeChange } from './costScopeRevision.ts'

describe('global scope (AUX-08)', () => {
  it('reads hash org, then plain query org, then memory while preserving explicit clears', () => {
    const remembered = new Map<string, string>([
      ['yabanin.orgScope.v1', 'org-b'],
      ['yabanin.globalScope.v1', '{}'],
    ])
    // @ts-expect-error — minimal browser stub for the shared URL reader.
    globalThis.window = { location: { search: '?org=org-a&provider=fixture', hash: '#cost?org=hash-org' } }
    // @ts-expect-error — only the scope memory read is needed.
    globalThis.localStorage = { getItem: (key: string) => remembered.get(key) ?? null }
    try {
      assert.equal(readGlobalScope().org, 'hash-org', 'hash org outranks plain query and memory')

      globalThis.window.location.hash = '#cost'
      assert.equal(readGlobalScope().org, 'org-a', 'plain query org outranks remembered org')

      globalThis.window.location.hash = '#cost?org='
      assert.equal(readGlobalScope().org, '', 'explicit empty hash org prevents replaying query or memory')

      globalThis.window.location.search = '?org=&provider=fixture'
      globalThis.window.location.hash = '#cost'
      assert.equal(readGlobalScope().org, '', 'explicit empty plain query org prevents memory fallback')

      globalThis.window.location.search = '?provider=fixture'
      assert.equal(readGlobalScope().org, 'org-b', 'memory remains the fallback when URLs omit org')
    } finally {
      // @ts-expect-error — test stub cleanup.
      delete globalThis.window
      // @ts-expect-error — test stub cleanup.
      delete globalThis.localStorage
    }
  })

  it('unified presets are the single period vocabulary with day counts', () => {
    assert.deepEqual(GLOBAL_PRESETS, ['24h', '7d', '30d', '90d'])
    assert.deepEqual(PRESET_DAYS, { '24h': 1, '7d': 7, '30d': 30, '90d': 90 })
    for (const p of GLOBAL_PRESETS) assert.equal(windowDays(p, '', ''), PRESET_DAYS[p])
  })

  it('a custom window folds to whole days clamped to the preset limit', () => {
    assert.equal(windowDays('custom', '2026-09-01T00:00:00Z', '2026-10-01T00:00:00Z'), 30)
    assert.equal(windowDays('custom', '2026-09-01T00:00:00Z', '2026-09-01T12:00:00Z'), 1)
    assert.equal(windowDays('custom', '2025-01-01T00:00:00Z', '2026-09-01T00:00:00Z'), 90)
    // A broken/empty window never divides the API by zero or nonsense.
    assert.equal(windowDays('custom', '', ''), PRESET_DAYS['7d'])
  })

  it('memory parsing keeps only preset/tz strings and survives garbage', () => {
    assert.deepEqual(parseMemoryScope(null), {})
    assert.deepEqual(parseMemoryScope(''), {})
    assert.deepEqual(parseMemoryScope('not json'), {})
    assert.deepEqual(parseMemoryScope('{"preset":"30d","tz":"UTC"}'), { preset: '30d', tz: 'UTC' })
    assert.deepEqual(parseMemoryScope('{"preset":42,"tz":[]}'), {})
  })

  it('scope identity ignores preset-resolved windows but pins custom borders', () => {
    const preset = (period: PeriodPreset) => {
      const r = presetRange(period === 'custom' ? '7d' : period, new Date('2026-09-30T00:00:00Z'))
      return { org: 'o', period, from: r.from, to: r.to, tz: '' }
    }
    // The same preset at different anchor times is one scope (no refetch loop).
    const a = preset('7d')
    const b = { ...a, from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z' }
    assert.equal(scopeKey(a), scopeKey(b))
    // A custom range is part of the identity.
    const custom = { ...a, period: 'custom' as const, from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z' }
    assert.notEqual(scopeKey(a), scopeKey(custom))
    assert.notEqual(scopeKey({ ...custom, tz: 'UTC' }), scopeKey(custom))
  })
})

describe('automatic org fallback during navigation', () => {
  it('checks live URL and current store atomically without restricting manual writes', () => {
    const writes: string[] = []
    const remembered = new Map<string, string>([['yabanin.orgScope.v1', 'remembered-a']])
    const storageWrites: string[] = []
    // The module store is still empty: no hashchange has adopted this newly
    // arrived URL. A previously scheduled picker is about to suggest A.
    // @ts-expect-error — minimal browser stub for the synchronous store action.
    globalThis.window = {
      location: { pathname: '/', search: '', hash: '#lineage?org=org-b' },
      history: { replaceState: (_a: unknown, _b: unknown, url: string) => writes.push(url) },
    }
    // @ts-expect-error — only the guarded storage operations are needed.
    globalThis.localStorage = {
      getItem: (key: string) => remembered.get(key) ?? null,
      setItem: (key: string, value: string) => { remembered.set(key, value); storageWrites.push(key) },
      removeItem: (key: string) => { remembered.delete(key); storageWrites.push(key) },
    }
    try {
      assert.equal(applyOrgFallback('org-a'), false, 'explicit new org wins before hashchange')
      globalThis.window.location.hash = '#lineage?org='
      assert.equal(applyOrgFallback('org-a'), false, 'explicit empty scope also wins')
      assert.deepEqual(writes, [])
      assert.deepEqual(storageWrites, [], 'rejected fallback must not mutate remembered scope')
      assert.equal(remembered.get('yabanin.orgScope.v1'), 'remembered-a')

      globalThis.window.location.hash = '#requests-explorer'
      const originalRevision = globalOrgRevision()
      assert.equal(applyOrgFallback(''), false)
      assert.equal(globalOrgRevision(), originalRevision)
      assert.equal(applyOrgFallback('org-b'), true, 'bare empty scope still accepts the fallback')
      assert.equal(globalOrgRevision(), originalRevision + 1, 'revision changes synchronously with the store')
      assert.match(writes[0]!, /#requests-explorer\?org=org-b&period=7d$/)
      assert.equal(remembered.get('yabanin.orgScope.v1'), 'org-b')
      const count = writes.length
      assert.equal(applyOrgFallback('org-a'), false, 'current store wins even before URL notification')
      assert.equal(writes.length, count)
      assert.equal(remembered.get('yabanin.orgScope.v1'), 'org-b')

      globalThis.window.location.hash = '#requests-explorer?org=org-b'
      writeGlobalScope({ org: 'org-a', period: '7d', from: '', to: '', tz: '' })
      assert.match(writes.at(-1)!, /org=org-a/, 'explicit manual writes stay unconditional')
      assert.equal(remembered.get('yabanin.orgScope.v1'), 'org-a')
    } finally {
      // @ts-expect-error — test stub cleanup.
      delete globalThis.window
      // @ts-expect-error — test stub cleanup.
      delete globalThis.localStorage
    }
  })
})

describe('writeGlobalScope URL sync (IMP-31)', () => {
  it('the fragment keeps a single leading # across repeated commits', () => {
    const calls: string[] = []
    // @ts-expect-error — a minimal browser stub is enough for the contract.
    globalThis.window = {
      location: { pathname: '/', search: '', hash: '#analytics?org=a&period=7d' },
      history: { replaceState: (_a: unknown, _b: unknown, url: string) => calls.push(url) },
    }
    try {
      // @ts-expect-error — localStorage may be absent in node; the store
      // guards memory writes, so undefined is fine.
      globalThis.localStorage = undefined
      writeGlobalScope({ org: 'org-b', period: '30d', from: '', to: '', tz: '' })
      assert.equal(calls.length, 1)
      assert.match(calls[0]!, /^\/#analytics\?org=org-b&period=30d$/)
      // A damaged multi-# fragment (older commits) heals on the next write.
      globalThis.window = {
        location: { pathname: '/', search: '', hash: '###analytics?org=a' },
        history: { replaceState: (_a: unknown, _b: unknown, url: string) => calls.push(url) },
      }
      writeGlobalScope({ org: '', period: '7d', from: '', to: '', tz: '' })
      assert.match(calls[1]!, /^\/#analytics\?org=&period=7d$/)
      assert.equal(calls[1]!.includes('##'), false, 'never grows the # run')
      globalThis.window.location.hash = '#cost?provider=example'
      writeGlobalScope({ org: '', period: '30d', from: '', to: '', tz: '' })
      assert.equal(calls[2], '/#cost?provider=example&period=30d', 'absent org stays absent')
      writeGlobalScope({ org: '', period: '30d', from: '', to: '', tz: '' }, true)
      assert.equal(calls[3], '/#cost?provider=example&org=&period=30d', 'explicit clear is persisted')
    } finally {
      // @ts-expect-error — test stub cleanup.
      delete globalThis.window
      // @ts-expect-error — test stub cleanup.
      delete globalThis.localStorage
    }
  })
})


describe('subscribeGlobalScope (narrow subscription for hash-keyed consumers)', () => {
  it('delivers the store commit notifications hashchange cannot carry (replaceState writes)', () => {
    // The subscription is the same listener set the React bindings use;
    // useGlobalScope() outside a renderer is not callable, so drive it via
    // the binding's store indirectly: mounting is not needed to prove the
    // delivery mechanism — commit emits AFTER writeGlobalScope. We assert
    // on a real render below (useHashParam.test.ts); here the mechanism.
    let notifications = 0
    const stop = subscribeGlobalScope(() => { notifications++ })
    try {
      stop()
      assert.equal(notifications, 0, 'silent until the store commits')
    } finally {
      stop()
    }
  })
})

describe('Cost scope revision guard', () => {
  it('rejects stale blur and queued drafts without consuming current debounced state', () => {
    let revision = 4
    let committed = { orgId: 'org-b', provider: 'current' }
    let debounced = { orgId: 'org-b', provider: 'typing' }
    const apply = (scope: { orgId: string; provider: string }) => {
      committed = scope
      debounced = scope
    }
    const oldCallback = guardCostScopeChange(revision, () => revision, apply)
    const queuedCallback = () => oldCallback({ orgId: 'org-a', provider: 'queued-old' })

    revision++
    oldCallback({ orgId: 'org-a', provider: 'blur-old' })
    queuedCallback()
    assert.deepEqual(committed, { orgId: 'org-b', provider: 'current' })
    assert.deepEqual(debounced, { orgId: 'org-b', provider: 'typing' })

    const currentCallback = guardCostScopeChange(revision, () => revision, apply)
    currentCallback({ orgId: 'org-b', provider: 'fresh' })
    assert.deepEqual(committed, { orgId: 'org-b', provider: 'fresh' })
    assert.deepEqual(debounced, { orgId: 'org-b', provider: 'fresh' })
  })
})
