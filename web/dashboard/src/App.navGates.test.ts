import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

// Navigation gates mirror the server permissions for each page.

const here = dirname(fileURLToPath(import.meta.url))
const appSource = readFileSync(join(here, 'App.tsx'), 'utf8')

// The server-side permission universe (pkg/adminstore/permissions.go,
// AllPermissions). UI anyOrg gates may only name these — a permission the
// server does not define is dead UI vocabulary that silently gates nobody
// and drifts from /api/me's permissions array.
const SERVER_PERMISSIONS = [
  'analytics.read', 'requests.read', 'requests.read_payloads',
  'lineage.read', 'lineage.verify', 'audit.read',
  'keys.manage', 'agent_keys.manage', 'budgets.manage',
  'members.manage', 'routing.manage', 'policies.manage', 'org.update',
] as const

// The server defines no budgets.read permission. Only root bypasses this gate.
const DOCUMENTED_WARTS = ['budgets.read'] as const

type NavGate = { rootOnly?: boolean; anyOrg?: string[]; anyOrgRole?: string[]; anySession?: boolean }

const EXPECTED_GATES: Record<string, NavGate> = {
  // Overview — reads the global (root-only) aggregates.
  overview: { rootOnly: true },           // GET / dashboard aggregate — TestTP01 + sweep (root)
  cost: { rootOnly: true },               // cost dashboard — root-only money surfaces
  credits: { anyOrg: ['budgets.manage'] },// RequireOrgPermissionCreditsRead — TestCreditsOrgView_AuthzMatrix
  // Explore.
  'requests-explorer': { anyOrg: ['requests.read'] },
  analytics: { anyOrg: ['analytics.read'] },
  dashboards: { rootOnly: true },
  tasks: { anyOrg: ['analytics.read'] },
  'tool-calls': { rootOnly: true },
  lineage: { anyOrg: ['lineage.read'] },
  compare: { rootOnly: true },
  cache: { rootOnly: true },
  classifier: { rootOnly: true },
  feedback: { rootOnly: true },
  keys: { anyOrg: ['keys.manage', 'agent_keys.manage'] },
  // Both key custodians need access to setup.
  agents: { anyOrg: ['keys.manage', 'agent_keys.manage'] },
  budgets: { anyOrg: ['budgets.manage', 'agent_keys.manage', 'analytics.read'] },
  exports: { anyOrg: ['budgets.read'] },  // documented wart — see DOCUMENTED_WARTS
  'model-access': { rootOnly: true },     // whitelist/aliases/teams — MustBeRoot mounts
  members: { anyOrg: ['members.manage'] },// RequireOrgPermission(MembersManage) — role sweep
  // Routing & policies.
  models: { rootOnly: true },
  rules: { rootOnly: true },
  'routing-map': { anyOrg: ['routing.manage'] }, // requireOrgRead — TestRoutingMap_RightsMatrix
  'tool-policy': { rootOnly: true },
  'policy-editor': { anyOrg: ['policies.manage'] },
  'policy-decisions': { anyOrg: ['policies.manage'] },
  prompts: { anyOrg: ['policies.manage'] },
  'label-policy': { anyOrg: ['analytics.read'] },
  // A user with analytics.read can open the label policy card.
  guardrails: { anyOrg: ['analytics.read'] },
  // All detector pack operations require root, including reads.
  'guard-packs': { rootOnly: true },
  orgs: { rootOnly: true },
  // Global audit accepts the security_auditor role in any organization.
  'audit-log': { anyOrgRole: ['security_auditor'] },
  'admin-users': { rootOnly: true },
  'org-settings': { rootOnly: true },     // every tab endpoint is MustBeRoot
  'mcp-credentials': { rootOnly: true },  // root-only MCP mount
  // GET /api/rates/catalog is
  // session-gated only (any authenticated admin session; no org store
  // dependency) — so the nav item is anySession, the same class the server
  // enforces. Not rootOnly: hiding a catalog any session may read would be
  // example-D drift in the opposite direction.
  rates: { anySession: true },
}

const navStart = appSource.indexOf('const NAV_SECTIONS')
const navEnd = appSource.indexOf('\n]', navStart)

// One NAV_SECTIONS item per line: id, labelKey, icon, access.
const ITEM_LINE = /^\s*\{ id: '([\w-]+)', labelKey: '[\w.]+', icon: <\w+ size=\{16\} \/>, access: (\{.+?\}) \},\s*$/

function parseNavTable(source: string): Record<string, NavGate> {
  const out: Record<string, NavGate> = {}
  for (const line of source.split('\n')) {
    const m = ITEM_LINE.exec(line)
    if (!m) continue
    const gate: NavGate = {}
    const access = m[2]
    if (/rootOnly: true/.test(access)) gate.rootOnly = true
    const anyOrg = /anyOrg: \[([^\]]*)\]/.exec(access)
    if (anyOrg) {
      gate.anyOrg = anyOrg[1].split(',').map(s => s.trim().replaceAll("'", '')).filter(Boolean)
    }
    const anyOrgRole = /anyOrgRole: \[([^\]]*)\]/.exec(access)
    if (anyOrgRole) {
      gate.anyOrgRole = anyOrgRole[1].split(',').map(s => s.trim().replaceAll("'", '')).filter(Boolean)
    }
    if (/anySession: true/.test(access)) gate.anySession = true
    out[m[1]] = gate
  }
  return out
}

describe('nav gate table vs server gates (R031-04 INV-1)', () => {
  const table = (() => {
    assert.ok(navStart > -1 && navEnd > navStart, 'NAV_SECTIONS table not found in App.tsx')
    const parsed = parseNavTable(appSource.slice(navStart, navEnd))
    // Floor guard: a formatting or extraction regression must not silently
    // shrink the pinned surface.
    assert.ok(Object.keys(parsed).length >= 20,
      `parsed only ${Object.keys(parsed).length} nav items — the extraction is broken`)
    return parsed
  })()

  it('the nav table is exactly the audited gate map', () => {
    assert.deepEqual(table, EXPECTED_GATES)
  })

  it('the R031-02 dashboards fix holds: rootOnly, not the broken analytics.read gate', () => {
    assert.deepEqual(table.dashboards, { rootOnly: true })
  })

  it('the R031-D1 audit-log gate mirrors RequireGlobalAuditRead', () => {
    assert.deepEqual(table['audit-log'], { anyOrgRole: ['security_auditor'] })
  })

  it('every anyOrgRole gate names a role the server global-gates', () => {
    // adminstore.CanReadGlobalAudit admits exactly the security_auditor org
    // role for non-root callers (pkg/adminstore/permissions.go:57).
    const GLOBAL_ROLES = new Set(['security_auditor'])
    for (const [id, gate] of Object.entries(table)) {
      for (const role of gate.anyOrgRole ?? []) {
        assert.ok(GLOBAL_ROLES.has(role),
          `${id} gates on global role "${role}" which the server does not admit`)
      }
    }
  })

  it('every anyOrg permission exists on the server (or is a documented wart)', () => {
    const known = new Set<string>([...SERVER_PERMISSIONS, ...DOCUMENTED_WARTS])
    for (const [id, gate] of Object.entries(table)) {
      for (const perm of gate.anyOrg ?? []) {
        assert.ok(known.has(perm),
          `${id} gates on "${perm}" which is neither a server permission nor a documented wart`)
      }
    }
  })

  it('every pinned page is still in the table (no silent removals)', () => {
    for (const id of Object.keys(EXPECTED_GATES)) {
      assert.ok(id in table, `pinned nav item "${id}" disappeared from NAV_SECTIONS`)
    }
  })
})
