import assert from 'node:assert/strict'
import { it, type TestContext } from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'

it('adopts navigation missed before the first scope subscription without rewriting the link', async t => {
  const location = new URL('https://example.test/#overview')
  const events = new EventTarget()
  const writes: string[] = []
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    location,
    addEventListener: events.addEventListener.bind(events),
    removeEventListener: events.removeEventListener.bind(events),
    history: { replaceState: () => writes.push('history') },
  } })
  t.after(() => Reflect.deleteProperty(globalThis, 'window'))
  const { useGlobalScope, subscribeGlobalScope, globalOrgRevision } = await import('./globalScope.ts')
  function ScopeOrg() { return useGlobalScope().org }
  const org = () => renderToStaticMarkup(createElement(ScopeOrg))
  assert.equal(org(), '')

  location.hash = '#rules?org=seed'
  events.dispatchEvent(new Event('hashchange'))
  const notifications: number[] = []
  const stop = subscribeGlobalScope(() => { notifications.push(globalOrgRevision()) })
  t.after(stop)
  assert.equal(org(), 'seed', 'first subscription must adopt the arriving Rules link')
  assert.equal(globalOrgRevision(), 1)
  events.dispatchEvent(new Event('hashchange'))
  assert.equal(globalOrgRevision(), 1, 'delivery of the same hash does not change the revision')
  assert.equal(location.hash, '#rules?org=seed')

  location.hash = '#rules?org='
  events.dispatchEvent(new Event('hashchange'))
  assert.equal(org(), '')
  assert.equal(globalOrgRevision(), 2)
  assert.deepEqual(notifications, [1, 2])
  assert.deepEqual(writes, [])

  await t.test('adopts scope and request selection together on history traversal without editing either entry', async t => {
    await assertRequestTraversal(t, location, events)
    assert.deepEqual(writes, [])
  })

  await t.test('a selected traversal arrival adopts the arrived org and pinned window and cancels the stale in-flight read', async t => {
    const start = '#requests-explorer?org=B&period=7d&view=inspector&inspect=request:r9&row_key=3'
    const arrived = '#requests-explorer?org=A&from=2026-12-01T10%3A00%3A00Z&to=2026-12-01T11%3A00%3A00Z&view=inspector&inspect=request:r1&row_key=17'
    const { subscribeRequestView, useRequestView, readRequestDetailKey, createRequestViewFlight } = await import('../hooks/useRequestView.ts')
    const { readDrawerDetail } = await import('../pages/requestInspectorSelection.ts')
    function Probe() {
      const { org } = useGlobalScope()
      const { window, view, selected } = useRequestView()
      return `${org}/${view}/${window?.period ?? ''}/${window?.period === 'custom' ? window.from : ''}/` +
        `${window?.period === 'custom' ? window.to : ''}/${selected?.id ?? ''}/${selected?.rowKeys.join(',') ?? ''}`
    }
    const render = () => renderToStaticMarkup(createElement(Probe))
    const observed: string[] = []
    t.after(subscribeRequestView(() => observed.push(render())))
    const calls: Array<{ path: string; signal: AbortSignal; reply: (response: Response) => void }> = []
    t.mock.method(globalThis, 'fetch', (path: string, options: RequestInit) => new Promise<Response>(reply => {
      calls.push({ path, signal: options.signal!, reply })
    }))
    // Traversal lands on the org-B selected entry first.
    observed.length = 0
    location.hash = start
    events.dispatchEvent(new Event('popstate'))
    assert.deepEqual([...new Set(observed)], ['B/inspector/7d///r9/3'])
    // A detail read for that scope is already in flight when the next
    // traversal lands on a different org with a hand-pinned window.
    const staleFlight = createRequestViewFlight(readRequestDetailKey(), readRequestDetailKey)
    t.after(staleFlight.connect())
    const staleRead = staleFlight.start()
    assert.ok(staleRead)
    const publications: Array<{ selection: string; detail: unknown; failure: string | null }> = []
    const stalePending = readDrawerDetail(staleRead, 'B', 'r9', ['3'], readRequestDetailKey(), result => publications.push(result))
    assert.equal(calls.length, 1)
    assert.equal(calls[0].path, '/api/organizations/B/requests/r9?row_key=3')
    observed.length = 0
    location.hash = arrived
    events.dispatchEvent(new Event('popstate'))
    assert.deepEqual([...new Set(observed)], ['A/inspector/custom/2026-12-01T10:00:00Z/2026-12-01T11:00:00Z/r1/17'],
      'no subscriber sees the arriving view with stale scope')
    assert.equal(calls[0].signal.aborted, true, 'the stale-scope read must be cancelled by the arrival')
    assert.equal(location.hash, arrived)
    assert.deepEqual(writes, [], 'the arrived URL survives without rewrite')
    // The late stale reply cannot publish into the arrived drawer.
    calls[0].reply(Response.json({ error: 'late old detail' }, { status: 404 }))
    await stalePending
    assert.deepEqual(publications, [])
    // Nothing reads on its own in this static render: the test issues the
    // arrived selection's first detail read itself ('A', 'r1', ['17']) and
    // pins that it uses the arrived org and row key.
    const flight = createRequestViewFlight(readRequestDetailKey(), readRequestDetailKey)
    t.after(flight.connect())
    const read = flight.start()
    assert.ok(read)
    const arrivedKey = readRequestDetailKey()
    const arrivedPending = readDrawerDetail(read, 'A', 'r1', ['17'], arrivedKey, result => publications.push(result))
    assert.equal(calls.length, 2)
    assert.equal(calls[1].path, '/api/organizations/A/requests/r1?row_key=17')
    const row = {
      request_id: 'r1', org_id: 'A', model_requested: '', model_used: '', method: 'POST', created_at: '',
      home_region: '', status_code: 200, duration_ms: 0, tokens_in: 0, tokens_out: 0,
      counterfactual_cost_usd: 0, cost_in_usd: 0, tool_calls: [], tool_call_invocations: [],
      first_token_ms: null, attempt_count: null, retry_count: null,
    }
    calls[1].reply(Response.json(row))
    await arrivedPending
    assert.deepEqual(publications, [{ selection: arrivedKey, detail: row, failure: null }])
  })
})

async function assertRequestTraversal(t: TestContext, location: URL, events: EventTarget) {
  const detail = '#requests-explorer?org=A&period=30d&query=status%20%3D%20503&inspect=request:r1&row_key=17'
  const list = '#requests-explorer?org=A&period=30d&query=status%20%3D%20503&view=table'
  const otherList = '#requests-explorer?org=B&period=7d&query=status+%3D+200&view=table'
  location.hash = detail
  events.dispatchEvent(new Event('hashchange'))
  const { useGlobalScope } = await import('./globalScope.ts')
  const { subscribeRequestView, useRequestView } = await import('../hooks/useRequestView.ts')
  function Probe() {
    const { org, period } = useGlobalScope()
    const { view, selected, query } = useRequestView()
    return `${org}/${period}/${query}/${view}/${selected?.id ?? ''}/${selected?.rowKeys.join(',') ?? ''}`
  }
  const render = () => renderToStaticMarkup(createElement(Probe))
  const observed: string[] = []
  t.after(subscribeRequestView(() => observed.push(render())))
  assert.equal(render(), 'A/30d/status = 503/inspector/r1/17')
  assert.equal(location.hash, detail)

  for (const [hash, expected] of [
    [list, 'A/30d/status = 503/table//'],
    [otherList, 'B/7d/status = 200/table//'],
    [list, 'A/30d/status = 503/table//'],
    [detail, 'A/30d/status = 503/inspector/r1/17'],
  ]) {
    observed.length = 0
    location.hash = hash
    events.dispatchEvent(new Event('popstate'))
    assert.deepEqual([...new Set(observed)], [expected], 'no subscriber sees the arriving view with stale scope')
    assert.equal(location.hash, hash)
  }
}

it('delivers a Back traversal restore even when the recorded store snapshot is stale', async t => {
  const location = new URL('https://example.test/#requests-explorer?org=o1&view=table')
  const events = new EventTarget()
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    location,
    addEventListener: events.addEventListener.bind(events),
    removeEventListener: events.removeEventListener.bind(events),
    history: { replaceState: () => {} },
  } })
  t.after(() => Reflect.deleteProperty(globalThis, 'window'))
  const { subscribeRequestView, readRequestViewSnapshot } = await import('../hooks/useRequestView.ts')
  // Client model of useSyncExternalStore on the page store: React records
  // the snapshot at mount and re-syncs the recorded value only in a commit's
  // passive effect. The failing journey measured those passives staying
  // deferred across the whole write→Back sequence (the recorded value still
  // held the mount-time snapshot), so a hash change must materialize a NEW
  // snapshot object: the recorded value — however stale — then fails the
  // identity check and the render is delivered.
  const recorded = readRequestViewSnapshot()
  const hashOf = (snapshot: string | { readonly hash: string }): string =>
    typeof snapshot === 'string' ? snapshot : snapshot.hash
  const rendered: string[] = []
  t.after(subscribeRequestView(() => {
    const snapshot = readRequestViewSnapshot()
    if (!Object.is(recorded, snapshot)) rendered.push(hashOf(snapshot))
  }))
  const table = '#requests-explorer?org=o1&view=table'
  const inspector = '#requests-explorer?org=o1&view=inspector&inspect=req-1&row_key=1'

  // The app writes the inspector hash and announces the write; the write
  // render commits but its passive effect stays deferred, so the recorded
  // value keeps holding the mount-time hash.
  location.hash = inspector
  events.dispatchEvent(new Event('request-view-write'))
  assert.deepEqual([...new Set(rendered)], [inspector], 'the announced write must open the inspector')

  // Back restores the mount-time hash. Delivery must not depend on the
  // recorded snapshot having caught up, and the browser's follow-up
  // hashchange for the same traversal must deliver the same view again.
  rendered.length = 0
  location.hash = table
  events.dispatchEvent(new Event('popstate'))
  assert.deepEqual([...new Set(rendered)], [table],
    'Back must deliver the restored view even when it equals the stale recorded snapshot')
  events.dispatchEvent(new Event('hashchange'))
  assert.deepEqual([...new Set(rendered)], [table],
    'the follow-up hashchange for the same traversal must keep delivering the restored view')
  assert.equal(location.hash, table)
})

it('reads the arrived hash on a remount after a traversal no subscriber witnessed', async t => {
  const location = new URL('https://example.test/#requests-explorer?org=o1&view=inspector&inspect=req-1&row_key=1')
  const events = new EventTarget()
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    location,
    addEventListener: events.addEventListener.bind(events),
    removeEventListener: events.removeEventListener.bind(events),
    history: { replaceState: () => {} },
  } })
  t.after(() => Reflect.deleteProperty(globalThis, 'window'))
  const { subscribeRequestView, readRequestViewSnapshot } = await import('../hooks/useRequestView.ts')
  const hashOf = (snapshot: string | { readonly hash: string }): string =>
    typeof snapshot === 'string' ? snapshot : snapshot.hash
  const mounted = '#requests-explorer?org=o1&view=inspector&inspect=req-1&row_key=1'
  const left = '#policy-decisions?org=o1'
  const restored = '#requests-explorer?org=o1&view=table'

  // First mount reads the inspector hash; the page store caches that read.
  // The subscriber models a render: every adoption reads the store snapshot.
  const stop = subscribeRequestView(() => { readRequestViewSnapshot() })
  t.after(stop)
  assert.equal(hashOf(readRequestViewSnapshot()), mounted)

  // Navigating away runs the page store's adopt one last time with the new
  // route, and that leaving render re-reads — and re-caches — the snapshot
  // under the policy-decisions hash. Then the page unmounts.
  location.hash = left
  events.dispatchEvent(new Event('hashchange'))
  assert.equal(hashOf(readRequestViewSnapshot()), left)
  stop()

  // A traversal restores the requests deep link with no page-store subscriber
  // to adopt it.
  location.hash = restored
  events.dispatchEvent(new Event('popstate'))

  // The requests page remounts. Its first store read must carry the current
  // URL — the mount render parses it — never a snapshot left over from the
  // previous mount's leaving render.
  assert.equal(hashOf(readRequestViewSnapshot()), restored,
    'a remount must read the arrived hash, not a snapshot cached by the previous mount')
})
