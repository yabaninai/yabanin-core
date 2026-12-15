import assert from 'node:assert/strict'
import { it } from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'

it('adopts navigation missed before the first scope subscription without rewriting the link', async t => {
  const location = new URL('https://example.test/#overview')
  const events = new EventTarget()
  const writes: string[] = []
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    location,
    addEventListener: events.addEventListener.bind(events),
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
})
