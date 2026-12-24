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
