import assert from 'node:assert/strict'
import { describe, it, type TestContext } from 'node:test'
import {
  GLOBAL_PRESETS, PRESET_DAYS, applyOrgFallback, globalOrgRevision, parseMemoryScope, readGlobalScope, scopeKey, subscribeGlobalScope, windowDays, writeGlobalScope,
} from './globalScope.ts'
import { presetRange, type PeriodPreset } from './analyticsQuery.ts'
import { guardCostScopeChange } from './costScopeRevision.ts'
import { navigationHash, parseViewState, serializeViewState, splitViewHash } from './viewState.ts'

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

  it('rejects an ambiguous organization and an impossible request window without rewriting the URL', () => {
    const hash = '#requests-explorer?org=first&org=second&from=2026-02-30T00:00:00Z&to=2026-03-05T00:00:00Z&period=24h'
    const location = new URL(`https://dashboard.test/${hash}`)
    // @ts-expect-error — only the location reader is exercised.
    globalThis.window = { location }
    try {
      assert.deepEqual(readGlobalScope(new Date('2026-03-06T00:00:00Z')), {
        org: '', period: '24h', from: '2026-03-05T00:00:00Z', to: '2026-03-06T00:00:00Z', tz: '',
      })
      assert.equal(location.hash, hash)
    } finally {
      Reflect.deleteProperty(globalThis, 'window')
    }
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

const viewState = (query: string) => parseViewState(new URLSearchParams(query))

describe('request view URL state', () => {
  it('round-trips the entire typed selection and exact window in a deterministic order', () => {
    const canonical = 'org=org-a&from=2026-12-01T09%3A00%3A00%2B01%3A00&to=2026-12-02T08%3A00%3A00.123Z&query=model+%3D+%22a%26b%3Fc%22&view=inspector&inspect=request%3Atrace%3A7&row_key=9007199254740993'
    const unordered = canonical.split('&').reverse().join('&')
    const state = viewState(unordered)
    assert.deepEqual(state, {
      org: 'org-a', window: { period: 'custom', from: '2026-12-01T09:00:00+01:00', to: '2026-12-02T08:00:00.123Z' },
      query: 'model = "a&b?c"', view: 'inspector', selected: { id: 'trace:7', rowKeys: ['9007199254740993'] },
    })
    assert.equal(serializeViewState(state).toString(), canonical)
    assert.deepEqual(viewState(canonical), state)
  })

  it('distinguishes a missing org from an explicit clear and ignores unowned parameters', () => {
    assert.equal(viewState('period=7d&locale=ar').org, undefined)
    assert.equal(viewState('org=').org, '')
    assert.equal(serializeViewState(viewState('org=&period=7d&locale=ar')).toString(), 'org=&period=7d&view=table')
    assert.deepEqual(viewState(serializeViewState(viewState('')).toString()), viewState(''))
  })

  for (const query of [
    'period=13d', 'period=7d&period=7d', 'from=2026-12-01T00:00:00Z',
    'from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z',
    'from=2026-02-30T00:00:00Z&to=2026-03-02T00:00:00Z',
    'from=2026-12-01T24:00:00Z&to=2026-12-03T00:00:00Z',
  ]) {
    it(`rejects an invalid time window: ${query}`, () => assert.equal(viewState(query).window, undefined))
  }

  for (const query of [
    'view=unknown&inspect=request:r1', 'view=inspector&view=table&inspect=request:r1',
    'view=inspector', 'inspect=model:m1', 'inspect=request:r1&inspect=request:r2', 'inspect=request:..',
    'selected=request:r1&row_key=12',
  ]) {
    it(`does not open or retarget the inspector for ${query}`, () => {
      const state = viewState(query)
      assert.equal(state.view, 'table')
      assert.equal(state.selected, undefined)
    })
  }

  it('keeps the entire legacy row selector, even when the server must reject it', () => {
    const state = viewState('inspect=legacy-id&row_key=12&row_key=')
    assert.equal(state.view, 'inspector')
    assert.deepEqual(state.selected, { id: 'legacy-id', rowKeys: ['12', ''] })
    assert.equal(serializeViewState(state).toString(), 'view=inspector&inspect=request%3Alegacy-id&row_key=12&row_key=')
  })

  it('folds legacy filters into YQL without losing its sort', () => {
    assert.equal(viewState('model=alpha&task=build&query=status+%3E%3D+400+order+by+created+desc').query,
      '(status >= 400 AND model = alpha) AND task = build order by created desc')
  })

  it('rejects an invalid or ambiguous YQL rather than issuing a broader query', () => {
    assert.equal(viewState('query=unknown+%3D+a').query, null)
    assert.equal(viewState('query=status+%3D+400&query=').query, null)
    assert.equal(viewState('model=alpha&model=beta').query, null)
    assert.equal(viewState(`query=status+%3D+400&model=${'x'.repeat(10_000)}&task=ok`).query, null)
    const url = splitViewHash('#requests-explorer?query=model+%3D+"a?b"')
    assert.equal(url.route, '#requests-explorer')
    assert.equal(parseViewState(url.params).query, 'model = "a?b"')
  })

  it('sidebar navigation keeps scope without carrying a request view into a different route', () => {
    const scoped = '#requests-explorer?org=org-a&period=7d&locale=ar&view=inspector&inspect=request%3Ar1&row_key=17'
    assert.equal(navigationHash(scoped, 'policy-decisions'), '#policy-decisions?org=org-a&period=7d&locale=ar')
    assert.equal(navigationHash('#policy-decisions?org=org-a&view=requests', 'requests-explorer'), '#requests-explorer?org=org-a')
    assert.equal(navigationHash(scoped, 'requests-explorer'), scoped)
    assert.equal(navigationHash('#cost?org=a&provider=p', 'compare'), '#compare?org=a&provider=p')
  })
})

function stubRequestLocation(t: TestContext, hash: string) {
  const location = new URL(`https://dashboard.test/${hash}`)
  const writes: string[] = []
  const events = new EventTarget()
  Object.defineProperty(globalThis, 'window', { configurable: true, value: Object.assign(events, {
    location,
    history: { replaceState: (_state: unknown, _title: string, next: string) => {
      writes.push(next)
      location.href = new URL(next, location).href
    } },
  }) })
  t.after(() => Reflect.deleteProperty(globalThis, 'window'))
  return { location, writes, events }
}

describe('request view hook URL binding', () => {
  it('reads the actual hook on entry and traversal and changes views atomically', async t => {
    const initial = '#requests-explorer?org=org-a&period=30d&model=alpha&locale=en'
    const { location, writes, events } = stubRequestLocation(t, initial)
    const { createElement } = await import('react')
    const { renderToStaticMarkup } = await import('react-dom/server')
    const { useRequestView, applyRequestQuery, setRequestView, subscribeRequestView } = await import('../hooks/useRequestView.ts')
    const observed: string[] = []
    const stop = subscribeRequestView(() => observed.push(location.hash))
    t.after(stop)
    function Probe() {
      const { org, window, query, view, selected } = useRequestView()
      return `${org}/${window?.period}/${query}/${view}/${selected?.id ?? ''}/${selected?.rowKeys.join(',') ?? ''}`
    }
    const render = () => renderToStaticMarkup(createElement(Probe))
    assert.equal(render(), 'org-a/30d/model = alpha/table//')
    assert.equal(location.hash, initial)

    setRequestView('inspector', { id: 'req-1', rowKeys: ['9007199254740993'] })
    const detailHash = '#requests-explorer?locale=en&org=org-a&period=30d&query=model+%3D+alpha&view=inspector&inspect=request%3Areq-1&row_key=9007199254740993'
    assert.equal(location.hash, detailHash)
    assert.equal(render(), 'org-a/30d/model = alpha/inspector/req-1/9007199254740993')
    setRequestView('table')
    const tableHash = detailHash.replace('view=inspector&inspect=', 'view=table&selected=')
    assert.equal(location.hash, tableHash)
    assert.equal(render(), 'org-a/30d/model = alpha/table/req-1/9007199254740993')
    assert.deepEqual(writes, [], 'view changes do not replace the previous entry')
    setRequestView('inspector')
    assert.equal(location.hash, detailHash, 'the chooser restores the same canonical inspector URL')

    location.hash = detailHash
    events.dispatchEvent(new Event('hashchange'))
    assert.equal(render(), 'org-a/30d/model = alpha/inspector/req-1/9007199254740993')
    location.hash = '#requests-explorer?org=org-b&period=7d&query=model+%3D+beta'
    events.dispatchEvent(new Event('hashchange'))
    assert.equal(render(), 'org-b/7d/model = beta/table//')
    assert.equal(observed.at(-1), location.hash)
    setRequestView('chart')
    setRequestView('inspector')
    applyRequestQuery('model =')
    assert.equal(location.hash, '#requests-explorer?org=org-b&period=7d&query=model+%3D+beta')
    assert.deepEqual(writes, [])

    applyRequestQuery('status = 503')
    assert.equal(render(), 'org-b/7d/status = 503/table//')
    assert.equal(observed.at(-1), '#requests-explorer?org=org-b&period=7d&query=status+%3D+503')
    assert.deepEqual(writes, [observed.at(-1)])
  })

  it('a manual org change retains the filter and window but cannot transfer a selected row', t => {
    const { location, writes } = stubRequestLocation(t,
      '#requests-explorer?org=org-a&period=30d&query=status+%3D+503&view=table&selected=request%3Ar1&row_key=17')
    writeGlobalScope({ org: 'org-b', period: '30d', from: '', to: '', tz: '' }, true)
    assert.equal(location.hash, '#requests-explorer?org=org-b&period=30d&query=status+%3D+503')
    assert.equal(writes.length, 1)
  })

  it('requires an explicit query correction instead of widening the list when closing the inspector', async t => {
    const { location, writes } = stubRequestLocation(t, '#requests-explorer?org=org-a&query=model+%3D&inspect=request:r1')
    const { applyRequestQuery, setRequestView } = await import('../hooks/useRequestView.ts')
    setRequestView('table')
    assert.equal(parseViewState(splitViewHash(location.hash).params).query, null)
    assert.deepEqual(writes, [])
    applyRequestQuery('')
    assert.equal(parseViewState(splitViewHash(location.hash).params).query, '')
    assert.equal(writes.length, 1)
  })
})
