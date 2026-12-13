// Every list request signs its page_size, so the server slices exactly what the
// page labels promise (the builder's own reason is in api/http.ts). The wrapper
// tests pin that each list function routes through that builder instead of
// adding its own query string.
import { test, afterEach } from 'node:test'
import assert from 'node:assert/strict'
import { listQuery, listOrganizations, listAPIKeys, listAuditLogs, listAdminUsers } from '../api/client.ts'

// ---- listQuery itself: the signed range --------------------------------

test('listQuery signs every range with page_size (D-05)', () => {
  const q = new URLSearchParams(listQuery(2, 25))
  assert.equal(q.get('page'), '2')
  assert.equal(q.get('page_size'), '25')
})

test('listQuery carries sort/dir when given and omits them otherwise', () => {
  const sorted = new URLSearchParams(listQuery(3, 25, 'name', 'desc'))
  assert.equal(sorted.get('page'), '3')
  assert.equal(sorted.get('page_size'), '25')
  assert.equal(sorted.get('sort'), 'name')
  assert.equal(sorted.get('dir'), 'desc')

  const plain = new URLSearchParams(listQuery(1, 50))
  assert.equal(plain.get('sort'), null)
  assert.equal(plain.get('dir'), null)
})

test('listQuery defaults: page=1 with the server page size (50)', () => {
  const q = new URLSearchParams(listQuery(1, 50))
  assert.equal(q.get('page'), '1')
  assert.equal(q.get('page_size'), '50')
  assert.equal(q.get('sort'), null)
  assert.equal(q.get('dir'), null)
})

// ---- wrapper level: every list endpoint routes through listQuery --------

const realFetch = globalThis.fetch
let lastUrl = ''

function stubListBody(body: unknown) {
  lastUrl = ''
  globalThis.fetch = (async (url: RequestInfo | URL): Promise<Response> => {
    lastUrl = String(url)
    return { ok: true, status: 200, json: async () => body } as unknown as Response
  }) as typeof fetch
}

afterEach(() => {
  globalThis.fetch = realFetch
})

const EMPTY_PAGE = { data: [], pagination: { page: 1, page_size: 50, total: 0, total_pages: 0 } }

test('listOrganizations sends page_size and keeps the AUX-03 sort/dir', async () => {
  stubListBody(EMPTY_PAGE)
  await listOrganizations(2, { pageSize: 25, sort: 'name', dir: 'asc' })
  const url = new URL(lastUrl, 'http://localhost')
  assert.equal(url.pathname, '/api/organizations')
  assert.equal(url.searchParams.get('page'), '2')
  assert.equal(url.searchParams.get('page_size'), '25')
  assert.equal(url.searchParams.get('sort'), 'name')
  assert.equal(url.searchParams.get('dir'), 'asc')
})

test('listOrganizations falls back to the server page size (50)', async () => {
  stubListBody(EMPTY_PAGE)
  await listOrganizations(1)
  const url = new URL(lastUrl, 'http://localhost')
  assert.equal(url.searchParams.get('page'), '1')
  assert.equal(url.searchParams.get('page_size'), '50')
})

test('listAPIKeys routes its pageSize through listQuery (no ad-hoc suffix)', async () => {
  stubListBody(EMPTY_PAGE)
  await listAPIKeys('org-1', 2, { pageSize: 25 })
  const url = new URL(lastUrl, 'http://localhost')
  assert.equal(url.pathname, '/api/api-keys')
  assert.equal(url.searchParams.get('org_id'), 'org-1')
  assert.equal(url.searchParams.get('page'), '2')
  assert.equal(url.searchParams.get('page_size'), '25')
})

test('listAuditLogs and listAdminUsers send page_size too', async () => {
  stubListBody({ audit_logs: [], total: 0, page: 3, page_size: 25 })
  await listAuditLogs(3, { pageSize: 25 })
  const auditUrl = new URL(lastUrl, 'http://localhost')
  assert.equal(auditUrl.pathname, '/api/audit-logs')
  assert.equal(auditUrl.searchParams.get('page'), '3')
  assert.equal(auditUrl.searchParams.get('page_size'), '25')

  stubListBody(EMPTY_PAGE)
  await listAdminUsers(1, { pageSize: 50 })
  const adminsUrl = new URL(lastUrl, 'http://localhost')
  assert.equal(adminsUrl.pathname, '/api/admin-users')
  assert.equal(adminsUrl.searchParams.get('page'), '1')
  assert.equal(adminsUrl.searchParams.get('page_size'), '50')
})
