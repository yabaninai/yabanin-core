import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ApiError } from '../../api/http'
import { listRoutingRules, setRoutingRuleEnabled, deleteRoutingRule, type RoutingRule } from '../../api/rules'
import { listModels } from '../../api/models'
import { useGlobalScope } from '../../hooks/useGlobalScope'
import { useScopedQuery } from '../../hooks/useScopedQuery'
import { usePermissions } from '../../hooks/usePermissions'
import { useTableUrlState, type TableUrlStateApi } from '../../hooks/useTableUrlState'
import { globalOrgRevision } from '../../lib/globalScope'
import { useInspectParam } from '../../hooks/useInspectParam'
import { currentHashQuery, relatedListHref } from '../../lib/inspectUrl'
import { Pagination } from '../../components/Pagination'
import { OrgName } from '../../components/astra/OrgName'
import { PageHeader } from '../../components/astra/PageHeader'
import { StateNotice } from '../../components/astra/StateNotice'
import { DataTable, type DataTableColumn } from '../../components/astra/DataTable'
import { BulkActions, BULK_SELECTION_LIMIT } from '../../components/astra/BulkActions'
import { EntityDrawer } from '../../components/astra/EntityDrawer'
import { RowActions } from '../../components/astra/RowActions'
import { useAction, auditReasonOpts } from '../../components/astra/ActionDialog'
import type { SortState } from '../../lib/tableSort'
import { RuleFormDrawer, type RuleDraftPrefill } from './RuleFormDrawer'

function useRuleList(org: string, { page, sort }: TableUrlStateApi) {
  const ordering = JSON.stringify([globalOrgRevision(), org, sort])
  const key = `${ordering}:${page}`
  const listFetcher = useCallback(async (signal: AbortSignal) => {
    const resp = await listRoutingRules(org, page, { signal, sort: sort?.key, dir: sort?.dir })
    return {
      ordering,
      rows: resp.data ?? [],
      total: resp.pagination?.total ?? resp.data?.length ?? 0,
      totalPages: Math.max(1, resp.pagination?.total_pages ?? 1),
    }
  }, [org, page, sort, ordering])
  const list = useScopedQuery({
    key,
    org,
    enabled: org !== '',
    fetcher: listFetcher,
  })
  const data = list.appliedKey === key && list.errorKey !== key ? list.data : null
  // A failed page change still needs a way back without showing the prior page's rows.
  const pagination = list.data?.ordering === ordering ? list.data : null
  const rows = useMemo(() => data?.rows ?? [], [data])
  return {
    ...list, key, rows,
    loaded: data !== null,
    total: pagination?.total ?? 0,
    totalPages: pagination?.totalPages ?? page,
    refreshStale: data !== null && list.refreshStale,
  }
}

export function RulesPage() {
  const { t } = useTranslation()
  const { org } = useGlobalScope()
  const { isRoot } = usePermissions(org || undefined)
  const table = useTableUrlState('rules')
  const { page, setPage } = table
  const list = useRuleList(org, table)
  const [models, setModels] = useState<string[]>([])
  const [notice, setNotice] = useState('')
  const [draft, setDraft] = useState<RuleDraftPrefill | null>(null)

  // An org switch resets pagination to page 1 (the row set is
  // org-scoped); the scoped key change reloads under the new scope.
  const prevOrgRef = useRef(org)
  useEffect(() => {
    if (prevOrgRef.current === org) return
    prevOrgRef.current = org
    setNotice('')
    if (page !== 1) setPage(1)
  }, [org, page, setPage])

  // Best-effort model registry slice (page 1) for the target autocomplete —
  // never a validator.
  useEffect(() => {
    listModels(1)
      .then(resp => setModels((resp.data ?? []).map(m => m.model_name)))
      .catch(() => setModels([]))
  }, [])

  // On first load, a hash carrying ?draft_expr=…&draft_model=…&
  // draft_from=quality pre-fills the form (via the drawer's prefill) and
  // surfaces the provenance banner. The params are stripped so a reload
  // does not re-apply the draft; nothing is saved.
  useEffect(() => {
    try {
      const hash = window.location.hash
      const q = new URLSearchParams(hash.includes('?') ? hash.slice(hash.indexOf('?') + 1) : '')
      const expr = q.get('draft_expr')
      const model = q.get('draft_model')
      const from = q.get('draft_from')
      const priorityRaw = q.get('draft_priority')
      if (!expr || !model || from !== 'quality') return
      const priority = priorityRaw ? Number(priorityRaw) : NaN
      setDraft({
        match_expr: expr,
        target_model: model,
        priority: Number.isFinite(priority) ? priority : undefined,
      })
      const base = hash.split('?')[0]
      const rest = new URLSearchParams(hash.slice(hash.indexOf('?') + 1))
      for (const k of ['draft_expr', 'draft_model', 'draft_priority', 'draft_from']) rest.delete(k)
      const qs = rest.toString()
      window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}${qs ? `${base}?${qs}` : base}`)
    } catch {
      // Non-browser environment (tests) — draft pre-fill is best-effort.
    }
  }, [])

  const [drawerOpen, setDrawerOpen] = useState(false)
  const [editing, setEditing] = useState<RoutingRule | null>(null)
  const openCreate = () => { setEditing(null); setDrawerOpen(true) }
  const openEdit = (rule: RoutingRule) => { setEditing(rule); setDrawerOpen(true) }
  const onSaved = (created: boolean) => {
    setNotice(t(created ? 'rules.created' : 'rules.saved'))
    if (created && page !== 1) setPage(1)
    else list.load({ refresh: true })
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t('rules.title')}
        purpose={t('rules.purpose')}
        appliedScope={org ? <OrgName orgId={org} /> : undefined}
        primaryAction={{ label: t('rules.newRule'), disabled: !isRoot, onClick: openCreate }}
      />
      {notice && <p className="text-xs" style={{ color: 'var(--astra-success)' }}>{notice}</p>}
      {draft && (
        <StateNotice state="stale" message={t('rules.draftBanner', { from: draft.match_expr, to: draft.target_model })} />
      )}
      <div className="card">
        {/* Remount actions and Undo per view, but keep Pagination's URL sync mounted. */}
        <RuleList key={list.key} org={org} table={table} list={list} canManageRules={isRoot}
          openEdit={openEdit} clearNotice={() => setNotice('')} />
        {org && (
          <Pagination page={page} pageSize={50} total={list.total} totalPages={list.totalPages}
            loading={list.loading} onChange={setPage} />
        )}
      </div>
      <RuleFormDrawer
        open={drawerOpen}
        editing={editing}
        prefill={editing ? null : draft}
        orgId={org}
        models={models}
        onClose={() => setDrawerOpen(false)}
        onSaved={onSaved}
        onFieldEdit={() => setDraft(null)}
      />
    </div>
  )
}

type RuleListProps = {
  org: string
  table: TableUrlStateApi
  list: ReturnType<typeof useRuleList>
  canManageRules: boolean
  openEdit: (rule: RoutingRule) => void
  clearNotice: () => void
}

function useRuleToggle(refresh: () => void) {
  const { t } = useTranslation()
  const toggleRuleAction = useAction({ id: 'rules.toggle', risk: 'low', reversible: true })
  const [busyRuleId, setBusyRuleId] = useState('')
  const run = (rule: RoutingRule, onError: (message: string) => void) => {
    const change = async (expectedEnabled: boolean) => {
      setBusyRuleId(rule.id)
      try {
        await setRoutingRuleEnabled(rule.id, !expectedEnabled, { expectedEnabled })
      } catch (error) {
        if (!(error instanceof ApiError && error.status === 409)) throw error
        refresh()
        throw new Error(t('prompts.versionConflict'))
      } finally {
        setBusyRuleId('')
      }
    }
    toggleRuleAction.run({
      confirmLabel: rule.enabled ? t('rules.disable') : t('rules.enable'),
      execute: () => change(rule.enabled),
      undo: () => change(!rule.enabled),
      onDone: refresh,
      onError,
    })
  }
  return { busyRuleId, run, ui: toggleRuleAction.ui }
}

function RuleList({ org, table, list, canManageRules, openEdit, clearNotice }: RuleListProps) {
  const { t } = useTranslation()
  const { page, setPage, sort, setSort } = table
  const { rows } = list
  const [inspectId, setInspectId] = useInspectParam()
  const [selectedRuleIds, setSelectedRuleIds] = useState<string[]>([])
  const [actionError, setActionError] = useState('')
  const rulesHint = canManageRules ? undefined : t('perms.requiredRoot')
  const live = useRef(false)
  useEffect(() => {
    live.current = true
    return () => { live.current = false }
  }, [])
  const refresh = () => {
    if (live.current) list.load({ refresh: true })
  }
  const toggle = useRuleToggle(refresh)
  const { busyRuleId } = toggle
  const disabled = !canManageRules || busyRuleId !== '' || list.loading || list.refreshStale
  const handleToggleRule = (rule: RoutingRule) => {
    setActionError('')
    clearNotice()
    toggle.run(rule, setActionError)
  }
  const deleteRuleAction = useAction({
    id: 'rules.delete', risk: 'high', reversible: false, impact: t('rules.deleteConfirm'),
  })

  const handleDeleteRule = (rule: RoutingRule) => {
    setActionError('')
    clearNotice()
    deleteRuleAction.run({
      entity: rule.match_expr,
      confirmLabel: t('common.delete'),
      reason: {},
      execute: async ({ reason }) => {
        await deleteRoutingRule(rule.id, auditReasonOpts(reason))
      },
      onDone: refresh,
      onError: setActionError,
    })
  }

  // Bulk enable/disable through the existing single-rule endpoint
  // (no batch API). Rule CRUD is root-only server-side, so the bar buttons
  // carry the root gate.
  const bulkRulesAction = useAction({ id: 'rules.bulk', risk: 'medium', reversible: true })

  // Sort contract: a header click in server mode re-asks the backend; the
  // sort change resets the page to 1 (the view is a new ordering).
  const handleSortChange = (next: SortState | null) => {
    setSort(next)
    setPage(1)
  }

  const columns: DataTableColumn<RoutingRule>[] = [
    {
      key: 'priority',
      header: t('rules.priorityHeader'),
      type: 'number',
      unit: 'count',
      align: 'right',
      render: r => <span style={{ fontVariantNumeric: 'tabular-nums' }}>{r.priority}</span>,
    },
    {
      key: 'match_expr',
      header: t('rules.match'),
      type: 'text',
      render: r => (
        // The match expression opens the entity inspector (read-only).
        <button
          type="button"
          onClick={() => setInspectId(r.id)}
          title={t('drawer.inspectHint')}
          className="inline-flex min-h-[36px] items-center text-start break-all font-mono text-xs text-[color:var(--astra-ink)] hover:underline"
        >
          {r.match_expr}
        </button>
      ),
    },
    {
      key: 'target_model',
      header: t('rules.target'),
      type: 'text',
      render: r => <span className="whitespace-nowrap font-mono text-xs text-[color:var(--astra-text-muted)]">{r.target_model}</span>,
    },
    {
      key: 'enabled',
      header: t('rules.enabled'),
      type: 'text',
      getSortValue: r => (r.enabled ? 1 : 0),
      render: r => (
        <span className="whitespace-nowrap text-xs">
          <span aria-hidden="true" style={{ color: r.enabled ? 'var(--astra-success)' : 'var(--astra-text-muted)' }}>
            {r.enabled ? '●' : '○'}
          </span>{' '}
          {r.enabled ? t('rules.enabled') : t('rules.disabled')}
        </span>
      ),
    },
  ]

  return (
    <div className="space-y-6">
      <RuleNotices list={list} actionError={actionError} refresh={refresh} />
      {toggle.ui}
      {deleteRuleAction.ui}

      {/* Sticky bulk bar + per-row report for the rules table. */}
      <BulkActions
        rows={rows}
        getRowId={r => r.id}
        getRowLabel={r => r.match_expr}
        selectedIds={selectedRuleIds}
        onSelectionChange={setSelectedRuleIds}
        limit={BULK_SELECTION_LIMIT}
        dialog={bulkRulesAction}
        onChanged={refresh}
        actions={[
          {
            id: 'rules.bulk.enable',
            label: t('rules.enable'),
            disabled,
            title: rulesHint,
            applyRow: (r, reason) => setRoutingRuleEnabled(r.id, true, auditReasonOpts(reason)),
            revertRow: (r, reason) => setRoutingRuleEnabled(r.id, false, auditReasonOpts(reason)),
          },
          {
            id: 'rules.bulk.disable',
            label: t('rules.disable'),
            disabled,
            title: rulesHint,
            applyRow: (r, reason) => setRoutingRuleEnabled(r.id, false, auditReasonOpts(reason)),
            revertRow: (r, reason) => setRoutingRuleEnabled(r.id, true, auditReasonOpts(reason)),
          },
        ]}
      />

      <div className="overflow-x-auto">
        {rows.length === 0 ? (
          <RuleListPlaceholder org={org} list={list} canManageRules={canManageRules} />
        ) : (
          <DataTable
            columns={columns}
            rows={rows}
            getRowId={r => r.id}
            selection={{
              selectedRowIds: selectedRuleIds,
              onSelectionChange: setSelectedRuleIds,
              limit: BULK_SELECTION_LIMIT,
              rowLabel: r => r.match_expr,
            }}
            page={page}
            pageSize={50}
            onPageChange={setPage}
            pagination="external"
            serverTotal={list.total}
            sortMode="server"
            sort={sort}
            onSortChange={handleSortChange}
            caption={t('rules.title')}
            renderActions={r => (
              // One primary row action (the reversible
              // enable/disable); Edit/Delete live in the «⋯» menu.
              <div className="flex justify-end gap-2">
                <button
                  type="button"
                  onClick={() => handleToggleRule(r)}
                  disabled={disabled || r.org_id !== org || typeof r.enabled !== 'boolean'}
                  title={rulesHint}
                  className="btn-secondary !px-3 !py-1 !text-xs"
                >
                  {busyRuleId === r.id ? '…' : r.enabled ? t('rules.disable') : t('rules.enable')}
                </button>
                <RowActions
                  label={t('common.actions')}
                  items={[
                    {
                      id: 'edit',
                      label: t('common.edit'),
                      disabled,
                      onSelect: () => openEdit(r),
                    },
                    {
                      id: 'delete',
                      label: t('common.delete'),
                      risk: 'high' as const,
                      disabled,
                      onSelect: () => handleDeleteRule(r),
                    },
                  ]}
                />
              </div>
            )}
          />
        )}
      </div>

      <RuleInspector list={list} inspectId={inspectId} onClose={() => setInspectId(null)} />
    </div>
  )
}

function RuleNotices({ list, actionError, refresh }: {
  list: RuleListProps['list']; actionError: string; refresh: () => void
}) {
  const { t } = useTranslation()
  return <>
    {actionError && <StateNotice state="error" title={t('actions.errorLabel')} message={actionError} />}
    {list.refreshStale && <StateNotice state="stale" message={t('freshness.stale')}
      action={{ label: t('common.retry'), onClick: refresh }} />}
  </>
}

function RuleListPlaceholder({ org, list, canManageRules }: Pick<RuleListProps, 'org' | 'list' | 'canManageRules'>) {
  const { t } = useTranslation()
  if (!org) return <StateNotice state="not-loaded" message={canManageRules ? t('rules.orgRequired') : t('rules.createOrgFirst')} />
  if (list.errorKey === list.key) return <StateNotice state="error" message={list.error}
    action={{ label: t('common.retry'), onClick: () => list.load() }} />
  if (!list.loaded) return <StateNotice state="loading" message={t('rules.fetching')} />
  return <StateNotice state="empty" message={t('rules.empty')} />
}

function RuleInspector({ list, inspectId, onClose }: {
  list: RuleListProps['list']; inspectId: string; onClose: () => void
}) {
  const { t } = useTranslation()
  const inspectedRule = list.rows.find(r => r.id === inspectId)
  if (!inspectId || !list.loaded || (!inspectedRule && list.loading)) return null
  return (
    <EntityDrawer
      kind={t('rules.title')}
      title={inspectedRule ? inspectedRule.match_expr : inspectId}
      onClose={onClose}
      missing={!inspectedRule}
      ids={inspectedRule ? [{ label: t('drawer.id'), value: inspectedRule.id }] : []}
      fields={inspectedRule ? [
        { label: t('rules.matchExpression'), value: inspectedRule.match_expr, mono: true },
        { label: t('rules.targetModel'), value: inspectedRule.target_model, mono: true },
        { label: t('rules.priorityHeader'), value: inspectedRule.priority },
        { label: t('rules.enabled'), value: inspectedRule.enabled ? t('drawer.yes') : t('drawer.no') },
        { label: t('rules.organization'), value: inspectedRule.org_id, mono: true },
      ] : []}
      links={inspectedRule ? [
        { label: t('app.navRequestsExplorer'), href: relatedListHref('requests-explorer', currentHashQuery(), { org: inspectedRule.org_id }) },
        { label: t('app.navModels'), href: relatedListHref('models', currentHashQuery()) },
      ] : []}
    />
  )
}
