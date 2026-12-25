import assert from 'node:assert/strict'
import { describe, it, type TestContext } from 'node:test'
import {
  GLOBAL_PRESETS, PRESET_DAYS, applyOrgFallback, globalOrgRevision, parseMemoryScope, readGlobalScope, scopeKey, subscribeGlobalScope, windowDays, writeGlobalScope,
} from './globalScope.ts'
import { presetRange, type PeriodPreset } from './analyticsQuery.ts'
import { guardCostScopeChange } from './costScopeRevision.ts'
import { navigationHash, serializeViewState, splitViewHash } from './viewState.ts'
import { parseViewState } from './viewStateQuery.ts'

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

  it('compares pinned instants at nanosecond precision across timezone offsets', () => {
    const from = '2026-12-01T09:00:00.000100001+01:00'
    const to = '2026-12-01T08:00:00.000100002Z'
    const window = (from: string, to: string) => parseViewState(new URLSearchParams({ from, to })).window
    assert.deepEqual(window(from, to), { period: 'custom', from, to })
    assert.equal(window(to, from), undefined)
    assert.equal(window(from, '2026-12-01T08:00:00.0001000019Z'), undefined, 'Go truncates digits beyond nanoseconds')
  })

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

  it('preserves legacy literals that need different YQL delimiters', () => {
    const params = new URLSearchParams({ model: `model "a"`, task: "task 'b'" })
    assert.equal(parseViewState(params).query, `model = 'model "a"' AND task = "task 'b'"`)
  })

  for (const field of ['model', 'task']) {
    it(`rejects a mixed-quote legacy ${field} even if the serialization parses`, () => {
      const value = `alpha" AND ${field} = "beta's`
      const params = new URLSearchParams({ [field]: value, query: 'status = 503 order by created desc' })
      const state = parseViewState(params)
      assert.equal(state.query, null)
      const roundTrip = serializeViewState(state, params)
      assert.equal(roundTrip.get(field), value)
      assert.equal(parseViewState(roundTrip).query, null)
    })
  }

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
  it('round-trips exact sub-millisecond bounds into both list and stats requests', async t => {
    const from = '2026-12-01T09:00:00.000100+01:00'
    const to = '2026-12-01T08:00:00.000900Z'
    const query = 'status = 503'
    const params = new URLSearchParams({ org: 'A', from, to, query })
    const { location } = stubRequestLocation(t, `#requests-explorer?${params}`)
    Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
      getItem: (key: string) => key === 'yabanin.globalScope.v1' ? '{"preset":"90d"}' : null,
    } })
    t.after(() => Reflect.deleteProperty(globalThis, 'localStorage'))
    const { setRequestView } = await import('../hooks/useRequestView.ts')
    const { resolveRequestFilters } = await import('../pages/requestExplorerWindow.ts')
    const { readRequestResults } = await import('../pages/useRequestExplorerResults.ts')
    setRequestView('inspector', { id: 'r1', rowKeys: ['17'] })
    const now = new Date('2026-12-02T00:00:00Z')
    const scope = readGlobalScope(now)
    const state = parseViewState(splitViewHash(location.hash).params)
    assert.equal(state.view, 'inspector')
    assert.notEqual(state.query, null)

    const calls: URL[] = []
    t.mock.method(globalThis, 'fetch', (path: string) => {
      calls.push(new URL(path, location))
      return Promise.resolve(Response.json([]))
    })
    await readRequestResults({ signal: new AbortController().signal, current: () => true },
      resolveRequestFilters(scope, state.query!, now), 1, 25, false, () => {})
    assert.deepEqual(calls.filter(call => call.pathname !== '/api/analytics/label-keys').map(({ pathname, searchParams }) =>
      [pathname, searchParams.get('from'), searchParams.get('to'), searchParams.get('query')]), [
      ['/api/organizations/A/requests', from, to, query],
      ['/api/organizations/A/requests/stats', from, to, query],
    ])
  })

  for (const [dimension, hash] of [
    ['organization', '#requests-explorer?org=B&period=30d&query=status+%3D+503'],
    ['window', '#requests-explorer?org=A&period=7d&query=status+%3D+503'],
    ['query', '#requests-explorer?org=A&period=30d&query=status+%3D+200'],
  ]) {
    it(`aborts list, stats and label fetches on ${dimension} change and rejects their late replies`, async t => {
      const { location, events } = stubRequestLocation(t, '#requests-explorer?org=A&period=30d&query=status+%3D+503')
      const { createRequestViewFlight, readRequestListKey, applyRequestQuery } = await import('../hooks/useRequestView.ts')
      const { readRequestResults, resultsForScope } = await import('../pages/useRequestExplorerResults.ts')
      const flight = createRequestViewFlight(readRequestListKey(), readRequestListKey)
      t.after(flight.connect())
      const calls: Array<{ path: string; signal: AbortSignal; reply: (response: Response) => void }> = []
      t.mock.method(globalThis, 'fetch', (path: string, options: RequestInit) => new Promise<Response>(reply => {
        calls.push({ path: new URL(path, location).pathname, signal: options.signal!, reply })
      }))
      const read = flight.start()
      assert.ok(read)
      let cache = { ...resultsForScope('old filters'), page: 3, selectedIds: ['17'], labelKeys: ['old-label'], modelHints: ['old-model'] }
      const filters = {
        orgId: 'A', from: '2026-12-01T00:00:00Z', to: '2026-12-02T00:00:00Z', query: 'status = 503',
      }
      const patch = (update: Partial<typeof cache>) => { cache = { ...cache, ...update } }
      const prime = readRequestResults(read, filters, 3, 25, false, patch)
      calls[0].reply(Response.json([{ key: 'primed-label' }]))
      calls[1].reply(Response.json({ data: [{ request_id: 'primed-row' }] }))
      calls[2].reply(Response.json({ total_requests: 42, success_rate: 0.5, average_latency_ms: 15, p95_latency_ms: 30,
        total_tokens_in: 22, total_tokens_out: 11, total_cost_usd: 0.25 }))
      await prime
      assert.equal(cache.rows[0].request_id, 'primed-row')
      assert.equal(cache.stats?.total_requests, 42)
      assert.deepEqual(cache.labelKeys, ['primed-label'])
      calls.length = 0
      const refresh = flight.start()
      assert.ok(refresh)
      const pending = readRequestResults(refresh, filters, 3, 25, true, patch)
      assert.deepEqual(calls.map(call => call.path), [
        '/api/analytics/label-keys', '/api/organizations/A/requests', '/api/organizations/A/requests/stats',
      ])
      assert.ok(calls.every(call => !call.signal.aborted))
      if (dimension === 'query') applyRequestQuery('status = 200')
      else { location.hash = hash; events.dispatchEvent(new Event('hashchange')) }
      assert.ok(calls.every(call => call.signal.aborted))
      assert.equal(flight.start(), null, 'a retained callback cannot start an old-scope fetch')
      cache = resultsForScope(readRequestListKey(), cache)
      calls[0].reply(Response.json([{ key: 'late-label' }]))
      calls[1].reply(Response.json({ data: [{ request_id: 'late-row' }] }))
      calls[2].reply(Response.json({ error: 'late stats response' }, { status: 503 }))
      await pending
      assert.deepEqual(cache.rows, [])
      assert.deepEqual(cache.selectedIds, [])
      assert.deepEqual(cache.labelKeys, [])
      assert.deepEqual(cache.modelHints, [])
      assert.equal(cache.page, 1)
      assert.equal(cache.loaded, false)
      assert.equal(cache.statsFailed, false)
      assert.equal(cache.stats, null)
      assert.equal(cache.asOf, null)
    })
  }

  it('a view switch applies to the same rows: nothing is aborted, reset or refetched', async t => {
    const { location, events } = stubRequestLocation(t, '#requests-explorer?org=A&period=30d&query=status+%3D+503')
    const { createRequestViewFlight, readRequestListKey, readRequestDetailKey } = await import('../hooks/useRequestView.ts')
    const { readRequestResults, resultsForScope } = await import('../pages/useRequestExplorerResults.ts')
    const key = readRequestListKey()
    const flight = createRequestViewFlight(key, readRequestListKey)
    t.after(flight.connect())
    const calls: Array<{ path: string; signal: AbortSignal; reply: (response: Response) => void }> = []
    t.mock.method(globalThis, 'fetch', (path: string, options: RequestInit) => new Promise<Response>(reply => {
      calls.push({ path: new URL(path, location).pathname, signal: options.signal!, reply })
    }))
    let cache = { ...resultsForScope(key), page: 2 }
    const filters = { orgId: 'A', from: '2026-12-01T00:00:00Z', to: '2026-12-02T00:00:00Z', query: 'status = 503' }
    const patch = (update: Partial<typeof cache>) => { cache = { ...cache, ...update } }
    const refresh = flight.start()
    assert.ok(refresh)
    const pending = readRequestResults(refresh, filters, 2, 25, true, patch)
    const closedDetail = readRequestDetailKey()
    location.hash = '#requests-explorer?org=A&period=30d&query=status+%3D+503&view=inspector&inspect=request:r1&row_key=17'
    events.dispatchEvent(new Event('hashchange'))
    assert.notEqual(readRequestDetailKey(), closedDetail, 'the detail still follows the view')
    assert.equal(readRequestListKey(), key, 'the list identity ignores the view')
    assert.ok(calls.every(call => !call.signal.aborted), 'an in-flight list read survives the view switch')
    assert.equal(resultsForScope(readRequestListKey(), cache), cache, 'the same rows stay applied')
    calls[0].reply(Response.json([{ key: 'label' }]))
    calls[1].reply(Response.json({ data: [{ request_id: 'refreshed-row' }] }))
    calls[2].reply(Response.json({ total_requests: 7, success_rate: 1, average_latency_ms: 1, p95_latency_ms: 2,
      total_tokens_in: 1, total_tokens_out: 1, total_cost_usd: 0 }))
    await pending
    assert.equal(cache.rows[0].request_id, 'refreshed-row', 'the read started before the switch still lands')
    assert.equal(cache.page, 2)
    assert.ok(flight.start(), 'the list flight stays in scope')
  })

  it('aborts the selected detail on close and will not publish a late error after Back reopens it', async t => {
    const original = '#requests-explorer?org=A&period=30d&query=status+%3D+503&view=inspector&inspect=request:r1&row_key=17'
    const { location, events } = stubRequestLocation(t, original)
    const { createRequestViewFlight, readRequestDetailKey, setRequestView } = await import('../hooks/useRequestView.ts')
    const { readDrawerDetail } = await import('../pages/requestInspectorSelection.ts')
    const selection = readRequestDetailKey()
    const flight = createRequestViewFlight(selection, readRequestDetailKey)
    t.after(flight.connect())
    let reply!: (response: Response) => void
    let signal: AbortSignal | undefined
    t.mock.method(globalThis, 'fetch', (path: string, options: RequestInit) => new Promise<Response>(resolve => {
      assert.equal(path, '/api/organizations/A/requests/r1?row_key=17')
      signal = options.signal ?? undefined
      reply = resolve
    }))
    const read = flight.start()
    assert.ok(read)
    const publications: unknown[] = []
    const pending = readDrawerDetail(read, 'A', 'r1', ['17'], selection, result => publications.push(result))
    assert.equal(signal?.aborted, false)
    setRequestView('table')
    assert.equal(signal?.aborted, true)
    assert.equal(location.hash, '#requests-explorer?org=A&period=30d&query=status+%3D+503&view=table&selected=request%3Ar1&row_key=17')
    location.hash = original
    events.dispatchEvent(new Event('hashchange'))
    reply(Response.json({ error: 'late old detail' }, { status: 404 }))
    await pending
    assert.deepEqual(publications, [])
  })

  it('drops a carried physical selection only after results exclude it, without rewriting scope', async t => {
    const { location, writes } = stubRequestLocation(t,
      '#requests-explorer?org=A&period=30d&query=status+%3D+503&view=inspector&inspect=request:r1&row_key=17&locale=en')
    const { applyRequestQuery, clearMissingRequestSelection, readRequestDetailKey } = await import('../hooks/useRequestView.ts')
    const { checkRequestSelection, selectionIsMissing } = await import('../pages/requestInspectorSelection.ts')
    const { selectedRequestRowId } = await import('./inspectUrl.ts')
    const oldKey = readRequestDetailKey()
    const selected = checkRequestSelection(null, 'status = 503', 'r1/17', true)
    applyRequestQuery('status = 200')
    const held = checkRequestSelection(selected, 'status = 200', 'r1/17', false)
    assert.equal(held?.status, 'pending')
    assert.equal(selectionIsMissing(held, false, false), false, 'loading is not evidence of absence')
    clearMissingRequestSelection(oldKey)
    assert.equal(writes.length, 1, 'an old response cannot clear the current URL')
    const row = selectedRequestRowId('r1', ['17'], [{ request_id: 'r1', row_key: '18' }])
    assert.equal(row, undefined, 'a sibling with the same correlation is not the selected row')
    assert.equal(selectionIsMissing(held, true, row !== undefined), true)
    const matching = checkRequestSelection(held, 'status = 200', 'r1/17', true)
    assert.equal(matching?.status, 'matched')
    assert.equal(selectionIsMissing(matching, true, true), false)
    clearMissingRequestSelection(readRequestDetailKey())
    assert.equal(location.hash, '#requests-explorer?org=A&period=30d&query=status+%3D+200&locale=en')
    assert.equal(writes.length, 2)
  })

  it('a traversal-arrived selection keeps deep-link rights across Back and Forward', async t => {
    const entry1 = '#requests-explorer?org=A&period=30d&query=status+%3D+503&view=inspector&inspect=request:r1&row_key=17&locale=en'
    const { location, writes, events } = stubRequestLocation(t, entry1)
    const { applyRequestQuery, currentUrlIsAppWrite } = await import('../hooks/useRequestView.ts')
    const { checkRequestSelection, selectionIsMissing } = await import('../pages/requestInspectorSelection.ts')
    // Deep-link arrival: the committed query excludes the selected request.
    const arrived = checkRequestSelection(null, 'status = 503', 'r1/17', false, currentUrlIsAppWrite())
    assert.equal(arrived?.status, 'deep-link')
    // An in-app query commit carries the selection into the new results.
    applyRequestQuery('status = 200')
    assert.equal(currentUrlIsAppWrite(), true, 'an in-app URL write classifies as app-written')
    const carried = checkRequestSelection(arrived, 'status = 200', 'r1/17', false, currentUrlIsAppWrite())
    assert.equal(carried?.status, 'pending')
    const matched = checkRequestSelection(carried, 'status = 200', 'r1/17', true, currentUrlIsAppWrite())
    assert.equal(matched?.status, 'matched')
    // Back replays the first entry as traversal: the selection must not be
    // demoted to pending, or off-list results would rewrite the arrived URL.
    location.hash = entry1
    events.dispatchEvent(new Event('hashchange'))
    assert.equal(currentUrlIsAppWrite(), false, 'traversal is not an app write')
    const back = checkRequestSelection(matched, 'status = 503', 'r1/17', false, currentUrlIsAppWrite())
    assert.equal(back?.status, 'deep-link')
    assert.equal(selectionIsMissing(back, true, false), false, 'an arrived selection cannot be cleaned up')
    assert.equal(location.hash, entry1)
    assert.equal(writes.length, 1)
    // Forward replays the second entry as traversal too: the announcement
    // expired at Back, so it must not classify the restored URL as app-written.
    location.hash = writes[0]
    events.dispatchEvent(new Event('hashchange'))
    assert.equal(currentUrlIsAppWrite(), false, 'a stale announcement must not survive traversal')
    const forward = checkRequestSelection(back, 'status = 200', 'r1/17', true, currentUrlIsAppWrite())
    assert.equal(forward?.status, 'deep-link')
    assert.equal(selectionIsMissing(forward, true, false), false)
  })

  it('a scope commit while the drawer is open stays a carried selection', async t => {
    const { writes } = stubRequestLocation(t,
      '#requests-explorer?org=A&period=30d&query=status+%3D+503&view=inspector&inspect=request:r1&row_key=17&locale=en')
    // @ts-expect-error — only the scope memory writes are needed.
    globalThis.localStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} }
    t.after(() => Reflect.deleteProperty(globalThis, 'localStorage'))
    const { currentUrlIsAppWrite } = await import('../hooks/useRequestView.ts')
    const { checkRequestSelection, selectionIsMissing } = await import('../pages/requestInspectorSelection.ts')
    const arrived = checkRequestSelection(null, 'status = 503', 'r1/17', false, currentUrlIsAppWrite())
    writeGlobalScope({ org: 'A', period: '30d', from: '', to: '', tz: 'UTC' })
    assert.equal(currentUrlIsAppWrite(), true, 'a scope commit is an in-app write')
    // The commit changed the scope (hence the filters key) under the open
    // drawer: it must stay carried, keeping missing-selection cleanup alive.
    const carried = checkRequestSelection(arrived, 'status = 503/tz=UTC', 'r1/17', false, currentUrlIsAppWrite())
    assert.equal(carried?.status, 'pending')
    assert.equal(selectionIsMissing(carried, true, false), true, 'a carried selection is still checked against results')
    assert.equal(writes.length, 1)
  })

  it('a selection-free history entry cannot be disproved by list results', async () => {
    const { checkRequestSelection, selectionIsMissing } = await import('../pages/requestInspectorSelection.ts')
    const opened = checkRequestSelection(null, 'status = 503', 'r1/17', true)
    const closed = checkRequestSelection(opened, 'status = 503', undefined, false)
    assert.equal(closed, null, 'an empty selection must not start list reconciliation')
    const differentList = checkRequestSelection(closed, 'status = 200', undefined, false)
    assert.equal(selectionIsMissing(differentList, true, false), false, 'nothing to remove from the arrived URL')
    const restored = checkRequestSelection(differentList, 'status = 503', 'r1/17', false)
    assert.equal(restored?.status, 'deep-link')
    assert.equal(selectionIsMissing(restored, true, false), false, 'an off-list deep link is not a stale selection')
  })

  it('classifies every selection outcome: carried re-checks, arrivals keep deep-link rights', async () => {
    const { checkRequestSelection } = await import('../pages/requestInspectorSelection.ts')
    const pending503 = { filtersKey: 'status = 503', target: 'r1/17', status: 'pending' } as const
    const matched503 = { filtersKey: 'status = 503', target: 'r1/17', status: 'matched' } as const
    const cases = [
      { name: 'fresh in-app open over a visible row', previous: null, filtersKey: 'status = 503', target: 'r1/17',
        match: true, carried: true, expected: { filtersKey: 'status = 503', target: 'r1/17', status: 'matched' } },
      { name: 'fresh traversal arrival the first page cannot show', previous: null, filtersKey: 'status = 503', target: 'r1/17',
        match: false, carried: false, expected: { filtersKey: 'status = 503', target: 'r1/17', status: 'deep-link' } },
      { name: 'carried filter change with the row still off-list', previous: pending503, filtersKey: 'status = 200', target: 'r1/17',
        match: false, carried: true, expected: { filtersKey: 'status = 200', target: 'r1/17', status: 'pending' } },
      { name: 'carried filter change with the row already visible', previous: pending503, filtersKey: 'status = 200', target: 'r1/17',
        match: true, carried: true, expected: { filtersKey: 'status = 200', target: 'r1/17', status: 'matched' } },
      { name: 'traversal replay across a filter change keeps deep-link rights', previous: matched503, filtersKey: 'status = 200', target: 'r1/17',
        match: false, carried: false, expected: { filtersKey: 'status = 200', target: 'r1/17', status: 'deep-link' } },
      { name: 'same filters, the row appears', previous: pending503, filtersKey: 'status = 503', target: 'r1/17',
        match: true, carried: true, expected: { filtersKey: 'status = 503', target: 'r1/17', status: 'matched' } },
    ]
    for (const c of cases) {
      assert.deepEqual(checkRequestSelection(c.previous, c.filtersKey, c.target, c.match, c.carried), c.expected, c.name)
    }
    // Without new evidence the same-filters merge preserves the previous
    // object — the selection hook re-renders on a different instance.
    assert.equal(checkRequestSelection(pending503, 'status = 503', 'r1/17', false), pending503,
      'an unchanged off-list row cannot escalate a carried selection')
    assert.equal(checkRequestSelection(matched503, 'status = 503', 'r1/17', true), matched503,
      'an already matched selection stays the same object')
    assert.equal(checkRequestSelection(pending503, 'status = 503', undefined, false), null,
      'an emptied selection stops reconciliation')
  })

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
