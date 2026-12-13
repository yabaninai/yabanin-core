import { lazy, Suspense, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { SessionGate } from './components/astra/SessionGate'
import {
  LayoutDashboard, DollarSign, BarChart3, ShieldCheck, Shield, Wallet, Upload,
  Building2,   KeyRound, Boxes, GitBranch, FileSearch,
  GitCompareArrows, ListTodo, Wrench,   ShieldAlert, TrendingUp, LayoutGrid, Tags, History, PiggyBank,
  KeySquare, Users, UserCog, Settings, Waypoints, Route, ThumbsUp, ScrollText, FileCode2, Blocks, Bot, FileEdit, PackageSearch, ReceiptText,
  Fingerprint, Radar, Workflow, Settings2 } from 'lucide-react'
import { ChunkErrorBoundary } from './components/ChunkErrorBoundary'
import { usePermissions } from './hooks/usePermissions'
import { useShellScope } from './hooks/useGlobalScope'
import { Topbar } from './components/shell/Topbar'
import { Sidebar, SidebarNav, type NavSectionView } from './components/shell/Sidebar'
import { Breadcrumbs } from './components/shell/Breadcrumbs'
import { loginNextUrl } from './api/transport'
import { VersionBanner } from './components/astra/VersionBanner'
import { ERRORS_ONLY_YQL, actionHref, type CommandOption } from './lib/commandPalette'
import { getOrgOnboarding } from './api/onboarding'
import { listOrganizations } from './api/orgs'
import { readLastOrg } from './lib/orgScope'

const CommandPalette = lazy(() => import('./components/astra/CommandPalette').then(m => ({ default: m.CommandPalette })))
const OverviewPage = lazy(() => import('./pages/OverviewPage').then(m => ({ default: m.OverviewPage })))
const ClassifierPage = lazy(() => import('./pages/ClassifierPage').then(m => ({ default: m.ClassifierPage })))
const CachePage = lazy(() => import('./pages/CachePage').then(m => ({ default: m.CachePage })))
const CreditsPage = lazy(() => import('./pages/CreditsPage').then(m => ({ default: m.CreditsPage })))
const OrgsPage = lazy(() => import('./pages/OrgsPage').then(m => ({ default: m.OrgsPage })))
const KeysPage = lazy(() => import('./pages/KeysPage').then(m => ({ default: m.KeysPage })))
const AgentsPage = lazy(() => import('./pages/AgentsPage').then(m => ({ default: m.AgentsPage })))
const ModelsPage = lazy(() => import('./pages/models/ModelsPage').then(m => ({ default: m.ModelsPage })))
const RulesPage = lazy(() => import('./pages/rules/RulesPage').then(m => ({ default: m.RulesPage })))
const LineagePage = lazy(() => import('./pages/LineagePage').then(m => ({ default: m.LineagePage })))
const CostDashboard = lazy(() => import('./pages/CostDashboard'))
const ComparePage = lazy(() => import('./pages/ComparePage').then(m => ({ default: m.ComparePage })))
const ToolCallsPage = lazy(() => import('./pages/ToolCallsPage').then(m => ({ default: m.ToolCallsPage })))
const RequestExplorerPage = lazy(() => import('./pages/RequestExplorerPage').then(m => ({ default: m.RequestExplorerPage })))
const AnalyticsExplorerPage = lazy(() => import('./pages/AnalyticsExplorerPage').then(m => ({ default: m.AnalyticsExplorerPage })))
const DashboardsPage = lazy(() => import('./pages/DashboardsPage').then(m => ({ default: m.DashboardsPage })))
const TasksPage = lazy(() => import('./pages/TasksPage').then(m => ({ default: m.TasksPage })))
const ToolPolicyPage = lazy(() => import('./pages/ToolPolicyPage').then(m => ({ default: m.ToolPolicyPage })))
const PolicyDecisionsPage = lazy(() => import('./pages/PolicyDecisionsPage').then(m => ({ default: m.PolicyDecisionsPage })))
const PolicyEditorPage = lazy(() => import('./pages/PolicyEditorPage').then(m => ({ default: m.PolicyEditorPage })))
const PromptsPage = lazy(() => import('./pages/prompts/PromptsPage').then(m => ({ default: m.PromptsPage })))
const LabelPolicyPage = lazy(() => import('./pages/LabelPolicyPage').then(m => ({ default: m.LabelPolicyPage })))
const GuardrailsPage = lazy(() => import('./pages/GuardrailsPage').then(m => ({ default: m.GuardrailsPage })))
const GuardPacksPage = lazy(() => import('./pages/GuardPacksPage').then(m => ({ default: m.GuardPacksPage })))
const AuditLogPage = lazy(() => import('./pages/AuditLogPage').then(m => ({ default: m.AuditLogPage })))
const ExportsPage = lazy(() => import('./pages/ExportsPage').then(m => ({ default: m.ExportsPage })))
const BudgetsPage = lazy(() => import('./pages/BudgetsPage').then(m => ({ default: m.BudgetsPage })))
const ModelAccessPage = lazy(() => import('./pages/ModelAccessPage').then(m => ({ default: m.ModelAccessPage })))
const MembersPage = lazy(() => import('./pages/MembersPage').then(m => ({ default: m.MembersPage })))
const AdminUsersPage = lazy(() => import('./pages/AdminUsersPage').then(m => ({ default: m.AdminUsersPage })))
const OrgSettingsPage = lazy(() => import('./pages/OrgSettingsPage').then(m => ({ default: m.OrgSettingsPage })))
const RoutingMapPage = lazy(() => import('./pages/RoutingMapPage').then(m => ({ default: m.RoutingMapPage })))
const OnboardingPage = lazy(() => import('./pages/OnboardingPage').then(m => ({ default: m.OnboardingPage })))
const FeedbackPage = lazy(() => import('./pages/FeedbackPage').then(m => ({ default: m.FeedbackPage })))
const McpCredentialsPage = lazy(() => import('./pages/McpCredentialsPage').then(m => ({ default: m.McpCredentialsPage })))
const RatesPage = lazy(() => import('./pages/RatesPage').then(m => ({ default: m.RatesPage })))

type Page =
  | 'overview' | 'cost' | 'compare' | 'credits' | 'classifier' | 'cache' | 'feedback'
  | 'orgs' | 'keys' | 'agents' | 'models' | 'rules' | 'lineage'
  | 'requests-explorer' | 'analytics' | 'dashboards' | 'tool-calls' | 'tasks' | 'tool-policy' | 'policy-editor' | 'policy-decisions' | 'label-policy' | 'prompts'
  | 'guardrails'
  | 'guard-packs'
  | 'audit-log' | 'budgets' | 'model-access' | 'members' | 'admin-users' | 'org-settings' | 'exports' | 'routing-map'
  | 'mcp-credentials'
  | 'rates'
  // First login deep-links to onboarding without a navigation entry.
  | 'onboarding'

// These hints only filter navigation. The server enforces access even on deep links.
type NavAccess = {
  rootOnly?: boolean
  anyOrg?: string[]
  anyOrgRole?: string[]
  /** The rate catalog requires only an authenticated admin session. */
  anySession?: boolean
}

// The sidebar and command palette must filter the same navigation entries.
  const NAV_SECTIONS: { labelKey: string; items: { id: Page; labelKey: string; icon: React.ReactNode; access: NavAccess }[] }[] = [
  {
    labelKey: 'app.sectionOverview',
    items: [
      { id: 'overview', labelKey: 'app.navOverview', icon: <LayoutDashboard size={16} />, access: { rootOnly: true } },
      { id: 'cost', labelKey: 'app.navCost', icon: <DollarSign size={16} />, access: { rootOnly: true } },
      { id: 'credits', labelKey: 'app.navCredits', icon: <Wallet size={16} />, access: { anyOrg: ['budgets.manage'] } },
    ],
  },
  {
    labelKey: 'app.sectionExplore',
    items: [
      { id: 'requests-explorer', labelKey: 'app.navRequestsExplorer', icon: <FileSearch size={16} />, access: { anyOrg: ['requests.read'] } },
      { id: 'analytics', labelKey: 'app.navAnalytics', icon: <TrendingUp size={16} />, access: { anyOrg: ['analytics.read'] } },
      // Dashboards read GET /api/organizations/{id}, which requires root.
      { id: 'dashboards', labelKey: 'app.navDashboards', icon: <LayoutGrid size={16} />, access: { rootOnly: true } },
      { id: 'tasks', labelKey: 'app.navTasks', icon: <ListTodo size={16} />, access: { anyOrg: ['analytics.read'] } },
      { id: 'tool-calls', labelKey: 'app.navToolCalls', icon: <Wrench size={16} />, access: { rootOnly: true } },
      { id: 'lineage', labelKey: 'app.navLineage', icon: <Waypoints size={16} />, access: { anyOrg: ['lineage.read'] } },
      { id: 'compare', labelKey: 'app.navCompare', icon: <GitCompareArrows size={16} />, access: { rootOnly: true } },
    ],
  },
  {
    labelKey: 'app.sectionOptimization',
    items: [
      { id: 'cache', labelKey: 'app.navCache', icon: <ShieldCheck size={16} />, access: { rootOnly: true } },
      { id: 'classifier', labelKey: 'app.navClassifier', icon: <BarChart3 size={16} />, access: { rootOnly: true } },
      { id: 'feedback', labelKey: 'app.navFeedback', icon: <ThumbsUp size={16} />, access: { rootOnly: true } },
    ],
  },
  {
    labelKey: 'app.sectionAccess',
    items: [
      { id: 'keys', labelKey: 'app.navApiKeys', icon: <KeyRound size={16} />, access: { anyOrg: ['keys.manage', 'agent_keys.manage'] } },
      { id: 'agents', labelKey: 'app.navAgents', icon: <Bot size={16} />, access: { anyOrg: ['keys.manage', 'agent_keys.manage'] } },
      // The screen checks additional permissions for individual budget controls.
      { id: 'budgets', labelKey: 'app.navBudgets', icon: <PiggyBank size={16} />, access: { anyOrg: ['budgets.manage', 'agent_keys.manage', 'analytics.read'] } },
      { id: 'exports', labelKey: 'app.navExports', icon: <Upload size={16} />, access: { anyOrg: ['budgets.read'] } },
      { id: 'model-access', labelKey: 'app.navModelAccess', icon: <KeySquare size={16} />, access: { rootOnly: true } },
      { id: 'members', labelKey: 'app.navMembers', icon: <Users size={16} />, access: { anyOrg: ['members.manage'] } },
    ],
  },
  {
    labelKey: 'app.sectionRouting',
    items: [
      // Label policy is the least restricted link on the guardrails page.
      { id: 'guardrails', labelKey: 'app.navGuardrails', icon: <Shield size={16} />, access: { anyOrg: ['analytics.read'] } },
      // Even read-only detector pack endpoints require root.
      { id: 'guard-packs', labelKey: 'app.navGuardPacks', icon: <PackageSearch size={16} />, access: { rootOnly: true } },
      { id: 'models', labelKey: 'app.navModels', icon: <Boxes size={16} />, access: { rootOnly: true } },
      { id: 'rules', labelKey: 'app.navRoutingRules', icon: <GitBranch size={16} />, access: { rootOnly: true } },
      // Provider health alone does not grant access to the routing map.
      { id: 'routing-map', labelKey: 'app.navRoutingMap', icon: <Route size={16} />, access: { anyOrg: ['routing.manage'] } },
      { id: 'tool-policy', labelKey: 'app.navToolPolicy', icon: <ShieldAlert size={16} />, access: { rootOnly: true } },
      { id: 'policy-editor', labelKey: 'app.navPolicyEditor', icon: <FileEdit size={16} />, access: { anyOrg: ['policies.manage'] } },
      { id: 'policy-decisions', labelKey: 'app.navPolicyDecisions', icon: <ScrollText size={16} />, access: { anyOrg: ['policies.manage'] } },
      { id: 'prompts', labelKey: 'app.navPrompts', icon: <FileCode2 size={16} />, access: { anyOrg: ['policies.manage'] } },
      // Reading label-policy sits under analytics.read (writes need policies.manage).
      { id: 'label-policy', labelKey: 'app.navLabelPolicy', icon: <Tags size={16} />, access: { anyOrg: ['analytics.read'] } },
    ],
  },
  {
    labelKey: 'app.sectionAdmin',
    items: [
      { id: 'orgs', labelKey: 'app.navOrganizations', icon: <Building2 size={16} />, access: { rootOnly: true } },
      // Global audit accepts a security_auditor role in any organization.
      { id: 'audit-log', labelKey: 'app.navAuditLog', icon: <History size={16} />, access: { anyOrgRole: ['security_auditor'] } },
      { id: 'admin-users', labelKey: 'app.navAdminUsers', icon: <UserCog size={16} />, access: { rootOnly: true } },
      { id: 'org-settings', labelKey: 'app.navOrgSettings', icon: <Settings size={16} />, access: { rootOnly: true } },
      { id: 'mcp-credentials', labelKey: 'app.navMcpCredentials', icon: <Blocks size={16} />, access: { rootOnly: true } },
      { id: 'rates', labelKey: 'app.navRates', icon: <ReceiptText size={16} />, access: { anySession: true } },
    ],
  },
]

// D-UI-2 (owner decision 2026-11-06): Core never decides entitlement.
// Keep links locked with NO runtime entitlement detection. The /ee/ app resolves access.
const EE_NAV_SECTION: NavSectionView = {
  labelKey: 'app.sectionEnterprise',
  items: [
    { id: 'ee-identity', labelKey: 'app.navEeIdentity', icon: <Fingerprint size={16} />, href: '/ee/', locked: true },
    { id: 'ee-threat-posture', labelKey: 'app.navEeThreatPosture', icon: <Radar size={16} />, href: '/ee/', locked: true },
    { id: 'ee-loop-runs', labelKey: 'app.navEeLoopRuns', icon: <Workflow size={16} />, href: '/ee/', locked: true },
    { id: 'ee-settings', labelKey: 'app.navEeSettings', icon: <Settings2 size={16} />, href: '/ee/', locked: true },
  ],
}

function findNav(id: Page): { sectionKey: string; item: { id: Page; labelKey: string; icon: React.ReactNode } } | null {
  for (const s of NAV_SECTIONS) {
    const item = s.items.find(i => i.id === id)
    if (item) return { sectionKey: s.labelKey, item }
  }
  return null
}

const pageComponents = {
  overview: OverviewPage,
  cost: CostDashboard,
  compare: ComparePage,
  tasks: TasksPage,
  credits: CreditsPage,
  classifier: ClassifierPage,
  feedback: FeedbackPage,
  cache: CachePage,
  orgs: OrgsPage,
  keys: KeysPage,
  agents: AgentsPage,
  budgets: BudgetsPage,
  models: ModelsPage,
  rules: RulesPage,
  'routing-map': RoutingMapPage,
  lineage: LineagePage,
  'requests-explorer': RequestExplorerPage,
  analytics: AnalyticsExplorerPage,
  dashboards: DashboardsPage,
  'tool-calls': ToolCallsPage,
  'tool-policy': ToolPolicyPage,
  'policy-editor': PolicyEditorPage,
  'policy-decisions': PolicyDecisionsPage,
  prompts: PromptsPage,
  'label-policy': LabelPolicyPage,
  guardrails: GuardrailsPage,
  'guard-packs': GuardPacksPage,
  'audit-log': AuditLogPage,
  exports: ExportsPage,
  'model-access': ModelAccessPage,
  members: MembersPage,
  'admin-users': AdminUsersPage,
  'org-settings': OrgSettingsPage,
  'mcp-credentials': McpCredentialsPage,
  rates: RatesPage,
  onboarding: OnboardingPage,
} satisfies Record<Page, React.ComponentType>


function AppShell() {
  const { t } = useTranslation()
  // Keep navigation available until /api/me resolves. The server enforces access.
  const perms = usePermissions()
  const scopeCtl = useShellScope()
  const navVisible = (access: NavAccess): boolean => {
    if (perms.loading) return true // rights unknown yet — keep today's nav
    if (perms.me === null) return true // endpoint unavailable — server arbitrates
    if (perms.isRoot) return true
    if (access.anySession) return true
    if (access.rootOnly) return false
    // Check all memberships, as the server does for global audit.
    if (access.anyOrgRole) {
      return (perms.me.organizations ?? []).some(o => access.anyOrgRole!.includes(o.role))
    }
    return perms.canAnyOrg(...(access.anyOrg ?? []))
  }
  const readPage = (): Page => {
    // Strip the locale query that may ride in the hash (#page?locale=pseudo).
    const id = window.location.hash.slice(1).split('?')[0]
    // Onboarding accepts deep links without a navigation entry.
    if (id === 'onboarding') return 'onboarding'
    return NAV_SECTIONS.some(s => s.items.some(i => i.id === id)) ? id as Page : 'overview'
  }
  const [page, setPage] = useState<Page>(readPage)
  const [navOpen, setNavOpen] = useState(false)
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [signedOut, setSignedOut] = useState(false)
  const toggleRef = useRef<HTMLButtonElement>(null)
  const paletteButtonRef = useRef<HTMLButtonElement>(null)
  // Pages read hash parameters on mount, including same-page palette actions.
  const [pageNonce, setPageNonce] = useState(0)
  useEffect(() => {
    const onHashChange = () => setPage(readPage())
    window.addEventListener('hashchange', onHashChange)
    return () => window.removeEventListener('hashchange', onHashChange)
  }, [])

  const goto = (id: Page) => {
    // Keep the organization and locale across page changes.
    const prevQuery = window.location.hash.split('?')[1]
    window.location.hash = id + (prevQuery ? `?${prevQuery}` : '')
    setPage(id)
    // Mobile disclosure: close after navigation and return focus to the toggle.
    if (navOpen) {
      setNavOpen(false)
      toggleRef.current?.focus()
    }
  }

  // Only choose a landing page when the URL has no explicit destination.
  const landingDone = useRef(false)
  useEffect(() => {
    if (landingDone.current || perms.loading) return
    landingDone.current = true
    const me = perms.me
    if (me === null) return
    if (window.location.hash.split('?')[0].slice(1)) return // explicit deep link
    void (async () => {
      const seatMember = () => {
        if (perms.isRoot) return
        const first = NAV_SECTIONS.flatMap(s => s.items).find(i => navVisible(i.access))
        if (first) goto(first.id)
      }
      let orgCandidate = readLastOrg()
      if (!orgCandidate) orgCandidate = me.organizations?.[0]?.id ?? ''
      if (!orgCandidate && perms.isRoot) {
        try {
          const orgs = await listOrganizations(1)
          orgCandidate = orgs.data?.[0]?.id ?? ''
        } catch { /* org list unavailable — keep today's landing */ }
      }
      if (!orgCandidate) {
        seatMember()
        return
      }
      const flag = await getOrgOnboarding(orgCandidate)
      if (flag && !flag.completed && !flag.skipped) {
        goto('onboarding')
        return
      }
      seatMember()
    })()
  }, [perms.loading, perms.me, perms.isRoot]) // eslint-disable-line react-hooks/exhaustive-deps

  const visibleSections = useMemo<NavSectionView[]>(
    () => [
      ...NAV_SECTIONS
        .map(s => ({ labelKey: s.labelKey, items: s.items.filter(i => navVisible(i.access)) }))
        .filter(s => s.items.length > 0),
      EE_NAV_SECTION,
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [perms.loading, perms.me],
  )

  // Resolve labels at render time so locale changes reach the palette.
  const pageCommands: CommandOption[] = NAV_SECTIONS.flatMap(section =>
    section.items
      .filter(item => navVisible(item.access))
      .map(item => ({ id: item.id, label: t(item.labelKey), section: t(section.labelKey), keywords: [item.id] })),
  )
  const actionCommands: CommandOption[] = [
    // Requests with the errors-only YQL applied; same right as the page.
    ...(navVisible({ anyOrg: ['requests.read'] }) ? [{
      id: 'palette-requests-errors',
      label: t('palette.actionRequestsErrors'),
      section: t('palette.sectionActions'),
      href: actionHref('requests-explorer', { query: ERRORS_ONLY_YQL }),
    }] : []),
    // Creating a key happens on the keys screen; the right is narrower
    // than reading it (keys.manage vs the page's manage-any gate).
    ...(navVisible({ anyOrg: ['keys.manage'] }) ? [{
      id: 'palette-key-create',
      label: t('palette.actionNewKey'),
      section: t('palette.sectionActions'),
    }] : []),
  ]
  const commands = [...pageCommands, ...actionCommands]

  const runCommand = (id: string) => {
    const command = commands.find(c => c.id === id)
    if (!command) return
    if (command.href) {
      const target = command.href.slice(1).split('?')[0]
      window.location.hash = command.href
      if (target === page) setPageNonce(n => n + 1)
      else setPage(readPage())
    } else {
      goto(id as Page)
    }
  }

  // Intercept the shortcut before the browser focuses the location bar.
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && !event.altKey && !event.shiftKey && (event.key === 'k' || event.key === 'K')) {
        event.preventDefault()
        setPaletteOpen(open => !open)
      }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [])

  // Mobile disclosure: Escape closes and returns focus to the toggle.
  useEffect(() => {
    if (!navOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setNavOpen(false)
        toggleRef.current?.focus()
      }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [navOpen])

  const crumb = findNav(page)
  const navId = 'admin-nav'
  const CurrentPage = pageComponents[page]

  if (signedOut) {
    return <SignedOutNotice />
  }

  return (
    <div className="flex min-h-screen flex-col bg-[color:var(--astra-paper)]">
      <a href="#admin-content" onClick={e => { e.preventDefault(); document.getElementById('admin-content')?.focus() }} className="sr-only focus:not-sr-only">{t('app.skipToContent')}</a>

      {/* Topbar owns the period preset · version-banner slot · ⌘K · user menu; the disclosure toggle and the
          below-lg scope controls live inside the Topbar too. */}
      <Topbar
        scope={scopeCtl}
        navId={navId}
        navOpen={navOpen}
        onToggleNav={() => setNavOpen(o => !o)}
        navToggleRef={toggleRef}
        navSlot={<SidebarNav sections={visibleSections} page={page} onNavigate={id => goto(id as Page)} heading />}
        paletteOpen={paletteOpen}
        onTogglePalette={() => setPaletteOpen(true)}
        paletteButtonRef={paletteButtonRef}
        onSignedOut={() => setSignedOut(true)}
      />

      {/* VersionBanner decides its own visibility: hidden unless the build is stale
          (low api_level, or /api/version answered 404); persistent for the session. */}
      <VersionBanner />

      {/* Body: calm paper sidebar with grouped sections (lg+) beside the
          working column. Both scroll with the page; the document never gets
          a second independent scroll region on wide screens. */}
      <div className="mx-auto flex w-full max-w-[1600px] flex-1 items-stretch">
        <Sidebar sections={visibleSections} page={page} onNavigate={id => goto(id as Page)} />

        {/* Main content: breadcrumb (Раздел / Страница) first, then the page
            composition. */}
        <div className="min-w-0 flex-1">
          <Breadcrumbs
            sectionKey={crumb?.sectionKey ?? 'app.sectionOverview'}
            pageKey={crumb?.item.labelKey ?? 'app.navOverview'}
          />

          <main id="admin-content" tabIndex={-1} className="min-w-0 p-4 md:p-6">
            <Suspense fallback={<p role="status" className="text-sm text-[color:var(--astra-text-muted)]">{t('app.loadingPage')}</p>}>
              <ChunkErrorBoundary key={`${page}:${pageNonce}`}>
                <CurrentPage />
              </ChunkErrorBoundary>
            </Suspense>
          </main>
        </div>
      </div>

      {/* Navigation shortcuts use the same permissions as the sidebar. */}
      {paletteOpen && (
        <Suspense fallback={null}><CommandPalette
          commands={commands}
          onRun={runCommand}
          onClose={() => setPaletteOpen(false)}
        /></Suspense>
      )}
    </div>
  )
}

// Preserve the deep link through sign-in.
function SignedOutNotice() {
  const { t } = useTranslation()
  const signInRef = useRef<HTMLAnchorElement>(null)
  useEffect(() => {
    signInRef.current?.focus()
  }, [])
  return (
    <div
      role="alertdialog"
      aria-labelledby="signed-out-title"
      aria-describedby="signed-out-message"
      className="fixed inset-0 z-50 flex items-center justify-center bg-[color:var(--astra-paper)] px-4"
    >
      <div className="astra-panel flex w-full max-w-md flex-col gap-2 px-6 py-8">
        <span className="flex items-center gap-2 text-base font-semibold text-[color:var(--astra-ink)]">
          <span aria-hidden="true" className="text-[color:var(--astra-ink)]">○</span>
          <span id="signed-out-title">{t('userMenu.signedOutTitle')}</span>
        </span>
        <p id="signed-out-message" className="text-sm text-[color:var(--astra-text-muted)]">
          {t('userMenu.signedOutMessage')}
        </p>
        <a ref={signInRef} href={loginNextUrl(window.location)} className="btn-primary mt-2 w-fit" data-testid="signed-out-sign-in">
          {t('session.signIn')}
        </a>
      </div>
    </div>
  )
}

// session-expired gate; the sign-in link preserves the deep link via `next`.
export default function App() {
  return (
    <SessionGate>
      <AppShell />
    </SessionGate>
  )
}
