import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  listAgentKeys, listAgentProfiles, createAgentKey, revokeAgentKey,
  getAgentBudget, upsertAgentBudget, delegateAgentKey, issueAgentKeyDelegation,
  listAgentKeyDelegations, revokeAgentKeyDelegation,
  MAX_DELEGATE_TTL_SECONDS, MAX_DELEGATION_TTL_SECONDS,
  type AgentKey, type PrincipalDelegation,
} from '../../api/agentKeys'
import { StateNotice } from '../../components/astra/StateNotice'
import { DataTable, type DataTableColumn } from '../../components/astra/DataTable'
import { RowActions } from '../../components/astra/RowActions'
import { FormDrawer } from '../../components/astra/FormDrawer'
import { EntityDrawer } from '../../components/astra/EntityDrawer'
import { useAction, auditReasonOpts } from '../../components/astra/ActionDialog'
import { useScopedQuery } from '../../hooks/useScopedQuery'
import type { ScopedQueryApi } from '../../hooks/useScopedQuery'
import { usePermissions } from '../../hooks/usePermissions'
import { formatMoneyCell } from '../../lib/columnFormat'
import { formatDateTimeIn } from '../../i18n/date'
import { OneTimeSecretBanner } from './OneTimeSecretBanner'
import {
  DELEGATION_PERMISSION_OPTIONS, DELEGATION_STATE_LABEL_KEY, TTL_UNITS,
  canDelegatePermission, canRevokeDelegation, delegationState, delegationViewer,
  maxTtlAmount, parseDelegateChildDraft, parseDelegationIssueDraft,
  type DelegationViewer, type TtlDraft, type TtlUnit,
} from './agentDelegationModel'

// Agent keys list. Creation lives in the FormDrawer (name + optional
// profile); the daily budget is edited
// through the row's ⋯ menu with the amount entered in CURRENCY and stored
// as cents. Budgets are fetched per agent only when the caller holds
// agent_keys.manage (a reader never fires the budget requests).

type AgentKeysPanelProps = {
  org: string
  createOpen: boolean
  onCreateClosed: () => void
}

// The body is keyed by org on purpose. An org switch unmounts the previous
// org's whole tree in the same commit, so none of its rows, drawers,
// dialogs or one-time secrets can render — or be acted on — under the next
// org, and a completion of its in-flight work lands on a detached tree.
// Inside the body the org therefore never changes.
export function AgentKeysPanel(props: AgentKeysPanelProps) {
  return <AgentKeysPanelBody key={props.org} {...props} />
}

function AgentKeysPanelBody({ org, createOpen, onCreateClosed }: AgentKeysPanelProps) {
  const { t } = useTranslation()
  const perms = usePermissions(org || undefined)
  const canManage = perms.can('agent_keys.manage')
  const viewer = useMemo(() => delegationViewer(perms.me, org), [perms.me, org])
  const lifetime = useLifetime()

  const fetchAgentKeys = useCallback(
    (signal: AbortSignal) => listAgentKeys(org, { signal }),
    [org],
  )
  const keysQuery = useScopedQuery({
    key: `agent-keys|${org}`,
    org,
    fetcher: fetchAgentKeys,
  })
  const { load: loadKeys } = keysQuery
  // A mutation succeeded, so the list is re-read as a refresh — and only
  // while this tree is live. A failed reload keeps the last verified rows
  // and raises the stale marker instead of an error.
  const reloadKeys = useCallback(() => {
    if (lifetime.current.signal.aborted) return
    loadKeys({ refresh: true })
  }, [lifetime, loadKeys])
  // While the list is stale its rows are unverified: nothing row-state
  // dependent (revoke, delegate) acts on them until a reload lands.
  const keysStale = keysQuery.refreshStale
  const keysActionsPaused = keysQuery.loading || keysStale
  const fetchProfiles = useCallback(
    (signal: AbortSignal) => listAgentProfiles(org, { signal }),
    [org],
  )
  const profilesQuery = useScopedQuery({
    key: `agent-profiles|${org}`,
    org,
    fetcher: fetchProfiles,
  })
  const agentKeys = keysQuery.data ?? []
  const profiles = profilesQuery.data ?? []

  // Daily budgets: one GET per listed agent (small sets). Unknown stays
  // unknown — a missing budget row means DENIED, never 0.
  const [budgets, setBudgets] = useState<Record<string, number | null>>({})
  const agentIds = agentKeys.map(k => k.id).join('\n')
  useEffect(() => {
    if (!canManage || agentIds === '') { setBudgets({}); return }
    let alive = true
    const ids = agentIds.split('\n')
    void Promise.all(ids.map(async id => [id, await getAgentBudget(id).then(b => b.daily_limit_cents).catch(() => null) as number | null] as const))
      .then(pairs => {
        if (alive) setBudgets(Object.fromEntries(pairs))
      })
    return () => { alive = false }
  }, [agentIds, canManage])

  const [agentName, setAgentName] = useState('')
  const [issueProfileId, setIssueProfileId] = useState('')
  const [error, setError] = useState('')
  // The one-time secret of the last issued key, created here or delegated
  // below. It is panel state, not a flow's: a new issuance replaces it, the
  // explicit dismiss clears it, and no drawer or dialog depends on it.
  const [issuedSecret, setIssuedSecret] = useState<IssuedSecret | null>(null)
  // "Delegate child key" and "Delegations", opened from a row's ⋯ menu
  // (null = none open).
  const [delegationFlow, setDelegationFlow] = useState<DelegationFlow | null>(null)
  const closeDelegationFlow = useCallback(() => setDelegationFlow(null), [])
  const clearIssuedSecret = useCallback(() => setIssuedSecret(null), [])

  // The drawer closes at once; the create keeps running. A completion that
  // arrives after this org's tree unmounted is dropped: its secret is not
  // shown and nothing is refreshed. The request itself is aborted with the
  // tree unless the server already answered.
  const submitCreate = async () => {
    void (async () => {
      try {
        const resp = await createAgentKey(agentName.trim(), org, issueProfileId || undefined, { signal: lifetime.current.signal })
        if (lifetime.current.signal.aborted) return
        setIssuedSecret({ title: t('keys.newAgentKeyTitle'), secret: resp.key })
        setAgentName('')
        setIssueProfileId('')
        reloadKeys()
      } catch (err: unknown) {
        if (lifetime.current.signal.aborted) return
        setError(err instanceof Error ? err.message : String(err))
      }
    })()
  }

  const revokeAction = useAction({
    id: 'keys.agent.revoke', risk: 'high', permission: 'agent_keys.manage', reversible: false,
    impact: t('keys.revokeConfirm'),
  })
  const handleRevoke = (k: AgentKey) => {
    setError('')
    revokeAction.run({
      entity: k.name,
      confirmLabel: t('keys.revoke'),
      reason: {},
      execute: async ({ reason }) => {
        await revokeAgentKey(k.id, org, { ...auditReasonOpts(reason), signal: lifetime.current.signal })
      },
      onDone: reloadKeys,
    })
  }

  // The daily limit is entered in currency (e.g. 25.50) and stored in cents.
  const budgetAction = useAction({
    id: 'keys.agent.budget', risk: 'medium', permission: 'agent_keys.manage', reversible: false,
  })
  const handleSetBudget = (k: AgentKey) => {
    setError('')
    const current = budgets[k.id]
    budgetAction.run({
      entity: k.name,
      input: { label: t('keys.dailyLimitMoney'), initial: current != null ? String(current / 100) : '' },
      was: current != null ? formatMoneyCell(current / 100).text : t('keys.budgetNotSet'),
      confirmLabel: t('budgets.editLimit'),
      reason: {},
      execute: async ({ value }) => {
        const amount = Number(value.replace(',', '.'))
        if (!Number.isFinite(amount) || amount <= 0) throw new Error(t('keys.dailyLimitMoney'))
        await upsertAgentBudget(k.id, Math.round(amount * 100), { signal: lifetime.current.signal })
      },
      onDone: reloadKeys,
      onError: (message) => setError(message),
    })
  }

  const removeBudgetAction = useAction({
    id: 'keys.agent.budget.delete', risk: 'high', permission: 'agent_keys.manage', reversible: false,
    impact: t('keys.removeBudgetConfirm'),
  })
  const handleRemoveBudget = (k: AgentKey) => {
    setError('')
    removeBudgetAction.run({
      entity: k.name,
      confirmLabel: t('keys.remove'),
      reason: {},
      execute: async ({ reason }) => {
        const { deleteAgentBudget } = await import('../../api/agentKeys')
        await deleteAgentBudget(k.id, { ...auditReasonOpts(reason), signal: lifetime.current.signal })
      },
      onDone: reloadKeys,
    })
  }

  const columns: DataTableColumn<AgentKey>[] = useMemo(() => [
    {
      key: 'name',
      header: t('keys.name'),
      type: 'text',
      render: k => <span className="font-medium">{k.name}</span>,
    },
    {
      // A child names its issuing root key; a root has none (shows —).
      key: 'parent_id',
      header: t('keys.parentKey'),
      type: 'text',
      sortable: false,
      mono: true,
      render: k => (k.parent_id
        ? <span className="break-all text-xs">{k.parent_id}</span>
        : <span className="text-xs text-[color:var(--astra-text-muted)]">—</span>),
    },
    {
      key: 'created_at',
      header: t('drawer.created'),
      format: 'date',
    },
    {
      // Bounded lifetime of a delegated child; a root has none.
      key: 'expires_at',
      header: t('keys.expiresAt'),
      format: 'date',
    },
    {
      key: 'active',
      header: t('keys.status'),
      type: 'number',
      getSortValue: k => (k.active ? 1 : 0),
      render: k => (
        <span className="whitespace-nowrap text-xs">
          <span aria-hidden="true" style={{ color: k.active ? 'var(--astra-success)' : 'var(--astra-text-muted)' }}>
            {k.active ? '●' : '○'}
          </span>{' '}
          {k.active ? t('keys.activeStatus') : t('keys.revokedStatus')}
        </span>
      ),
    },
    {
      key: 'daily_budget_cents',
      header: t('budgets.colDailyLimit'),
      format: 'money',
      sortable: false,
      render: k => {
        const cents = budgets[k.id]
        if (cents == null) {
          // Unknown (not fetched / no row) — never folded into a zero amount.
          return <span className="text-xs text-[color:var(--astra-text-muted)]">—</span>
        }
        return <span className="whitespace-nowrap">{formatMoneyCell(cents / 100).text}</span>
      },
    },
  ], [t, budgets])

  const [agentPage, setAgentPage] = useState(1)

  return (
    <div className="flex flex-col gap-4">
      {revokeAction.ui}
      {budgetAction.ui}
      {removeBudgetAction.ui}

      <PanelError local={error} remote={keysQuery.error} />
      {keysStale && <StaleListNotice onRetry={reloadKeys} />}

      <IssuedKeyBanner issued={issuedSecret} onDismiss={clearIssuedSecret} />

      {/* Both delegation flows render here; the drawers overlay the page, and
          a delegated child's one-time secret is the panel banner above. */}
      <AgentDelegationFlows
        flow={delegationFlow}
        org={org}
        viewer={viewer}
        canManage={canManage}
        lifetime={lifetime}
        onClose={closeDelegationFlow}
        onKeysChanged={reloadKeys}
        onIssued={secret => setIssuedSecret({ title: t('keys.newDelegatedKeyTitle'), secret })}
      />

      <FormDrawer
        open={createOpen}
        kind={t('keys.agentKeys')}
        title={t('keys.createAgentKey')}
        submitLabel={t('common.save')}
        onClose={onCreateClosed}
        onSubmit={submitCreate}
      >
        <label className="flex flex-col gap-1 text-sm">
          <span className="text-[color:var(--astra-text-muted)]">{t('keys.agentName')}</span>
          <input
            value={agentName}
            onChange={e => setAgentName(e.target.value)}
            placeholder={t('keys.agentNamePlaceholder')}
            className="control"
            required
          />
        </label>
        <label className="flex flex-col gap-1 text-sm">
          <span className="text-[color:var(--astra-text-muted)]">{t('keys.issueOnProfile')}</span>
          <select
            value={issueProfileId}
            onChange={e => setIssueProfileId(e.target.value)}
            className="control"
          >
            <option value="">{t('keys.noProfile')}</option>
            {profiles.map(p => (
              <option key={p.id} value={p.id}>{p.name}</option>
            ))}
          </select>
          {profiles.length > 0 && (
            <span className="text-xs text-[color:var(--astra-text-muted)]">{t('keys.issueOnProfileNote')}</span>
          )}
        </label>
      </FormDrawer>

      {/* A stale list with no row on screen renders no table: its empty text
          would deny the key a mutation just created. The notice above carries
          what is known, and its Retry reloads the list. */}
      {!(keysStale && agentKeys.length === 0) && (
        <DataTable
          columns={columns}
          rows={agentKeys}
          getRowId={k => k.id}
          loading={keysQuery.loading && agentKeys.length === 0}
          empty={t('keys.agentKeysEmpty')}
          page={agentPage}
          pageSize={50}
          onPageChange={setAgentPage}
          caption={t('keys.agentKeys')}
          renderActions={k => (
            <RowActions
              label={t('common.actions')}
              items={[
                {
                  id: 'budget',
                  label: t('budgets.editLimit'),
                  disabled: !canManage || keysActionsPaused,
                  onSelect: () => handleSetBudget(k),
                },
                ...(budgets[k.id] != null
                  ? [{
                      id: 'budget-remove',
                      label: t('keys.remove'),
                      risk: 'high' as const,
                      disabled: !canManage || keysActionsPaused,
                      onSelect: () => handleRemoveBudget(k),
                    }]
                  : []),
                {
                  // Only an active root can delegate: the server enforces the
                  // same rule, so the disabled action is its honest preview.
                  id: 'delegate',
                  label: t('keys.delegateChild'),
                  disabled: !canManage || keysActionsPaused || !k.active || k.parent_id != null,
                  onSelect: () => setDelegationFlow({ kind: 'delegate', key: k }),
                },
                {
                  id: 'delegations',
                  label: t('keys.delegations'),
                  disabled: !canManage,
                  onSelect: () => setDelegationFlow({ kind: 'chain', key: k }),
                },
                {
                  id: 'revoke',
                  label: t('keys.revoke'),
                  risk: 'high',
                  disabled: !canManage || keysActionsPaused || !k.active,
                  onSelect: () => handleRevoke(k),
                },
              ]}
            />
          )}
        />
      )}
      <p className="text-xs text-[color:var(--astra-text-muted)]">
        {t('budgets.agentsNote')}
      </p>
    </div>
  )
}

// The committed lifetime of one instance's tree: `current` is aborted in
// the commit that unmounts it (an org switch, another tab or page) and
// replaced when React re-arms a StrictMode remount. A mutation carrying its
// signal cannot reach the wire after that; dropping an already-sent
// request's response is not a rollback of what the server may have accepted.
function useLifetime(): Lifetime {
  const live = useRef(new AbortController())
  useLayoutEffect(() => {
    const controller = new AbortController()
    live.current = controller
    return () => controller.abort()
  }, [])
  return live
}

type Lifetime = { current: AbortController }

// A failed mutation's message outranks the list's own error.
function PanelError({ local, remote }: { local: string; remote: string }) {
  const message = local !== '' ? local : remote
  if (message === '') return null
  return <StateNotice state="error" message={message} />
}

// A mutation succeeded but the list could not be reloaded: the rows on
// screen are the last verified ones, and stay unactionable until a retry lands.
function StaleListNotice({ onRetry }: { onRetry: () => void }) {
  const { t } = useTranslation()
  return (
    <StateNotice
      state="stale"
      message={t('keys.staleAfterChange')}
      action={{ label: t('common.retry'), onClick: onRetry }}
    />
  )
}

interface IssuedSecret {
  title: string
  secret: string
}

function IssuedKeyBanner({ issued, onDismiss }: { issued: IssuedSecret | null; onDismiss: () => void }) {
  const { t } = useTranslation()
  if (issued === null) return null
  return (
    <OneTimeSecretBanner
      title={issued.title}
      message={t('keys.newKeyMessageAgent')}
      secret={issued.secret}
      onDismiss={onDismiss}
    />
  )
}

// Delegation flows opened from a row's ⋯ menu. AgentDelegationFlows hosts
// them so the panel body itself gains no branches.
//
//   delegate — POST /api/agent-keys/delegate: issue a CHILD key under an
//     active ROOT parent. The plaintext key is shown once, in the panel's
//     banner; a rejection keeps the drawer open with the fields intact.
//   chain — /api/agent-keys/{id}/delegations: the principal delegation
//     chain of one key, with "issue" (FormDrawer) and "revoke" (ActionDialog).

type DelegationFlow =
  | { kind: 'delegate'; key: AgentKey }
  | { kind: 'chain'; key: AgentKey }

// Flow host: renders nothing until a row opens one of the two flows. Each
// opening is its own instance (keyed by kind and key), so a form never
// inherits state from the flow before it.
function AgentDelegationFlows({ flow, org, viewer, canManage, lifetime, onClose, onKeysChanged, onIssued }: {
  flow: DelegationFlow | null
  org: string
  viewer: DelegationViewer
  canManage: boolean
  lifetime: Lifetime
  onClose: () => void
  onKeysChanged: () => void
  onIssued: (secret: string) => void
}) {
  if (flow?.kind === 'delegate') {
    return (
      <DelegateChildKeyForm
        key={flow.key.id}
        parent={flow.key}
        org={org}
        lifetime={lifetime}
        onClose={onClose}
        onKeysChanged={onKeysChanged}
        onIssued={onIssued}
      />
    )
  }
  if (flow?.kind === 'chain') {
    return (
      <DelegationChainView
        key={flow.key.id}
        agentKey={flow.key}
        org={org}
        viewer={viewer}
        canManage={canManage}
        lifetime={lifetime}
        onClose={onClose}
      />
    )
  }
  return null
}

// FormDrawer contract: a rejection keeps the drawer open with the fields
// intact; resolving closes it. The issued secret is handed to the panel's
// banner before the drawer closes, so the banner never depends on the
// drawer's lifecycle.
function DelegateChildKeyForm({ parent, org, lifetime, onClose, onKeysChanged, onIssued }: {
  parent: AgentKey
  org: string
  lifetime: Lifetime
  onClose: () => void
  onKeysChanged: () => void
  onIssued: (secret: string) => void
}) {
  const { t } = useTranslation()
  const [name, setName] = useState('')
  const [ttl, setTtl] = useState<TtlDraft>({ amount: '30', unit: 'days' })
  const [budget, setBudget] = useState('')
  const [grants, setGrants] = useState('')

  const submit = async () => {
    const parsed = parseDelegateChildDraft({ name, ttl, budget, grants })
    if (!parsed.ok) {
      if (parsed.field === 'name') throw new Error(t('keys.delegateNameRequired'))
      if (parsed.field === 'budget') throw new Error(t('keys.delegateBudgetInvalid'))
      throw new Error(t('keys.delegateTtlInvalid'))
    }
    const resp = await delegateAgentKey(org, {
      parentAgent: parent.id,
      name: parsed.value.name,
      ttlSeconds: parsed.value.ttlSeconds,
      budgetCents: parsed.value.budgetCents,
      mcpGrants: parsed.value.mcpGrants,
    }, { signal: lifetime.current.signal })
    // The org switched while the request was in flight: this tree is
    // detached, so the secret is not shown and nothing is refreshed.
    if (lifetime.current.signal.aborted) return
    onIssued(resp.key)
    onKeysChanged()
  }

  return (
    <FormDrawer
      open
      kind={t('keys.agentKeys')}
      title={t('keys.delegateChild')}
      submitLabel={t('keys.delegateChild')}
      onClose={onClose}
      onSubmit={submit}
    >
      <dl className="grid gap-x-6 gap-y-2 text-sm sm:grid-cols-2">
        <div>
          <dt className="text-[color:var(--astra-text-muted)]">{t('keys.delegateParent')}</dt>
          <dd className="mt-0.5 break-all">{parent.name}</dd>
        </div>
        <div>
          <dt className="text-[color:var(--astra-text-muted)]">{t('keys.keyId')}</dt>
          <dd className="mt-0.5 break-all" style={{ fontFamily: 'var(--astra-font-code)' }}>{parent.id}</dd>
        </div>
      </dl>
      <label className="flex flex-col gap-1 text-sm">
        <span className="text-[color:var(--astra-text-muted)]">{t('keys.delegateChildName')}</span>
        <input
          value={name}
          onChange={e => setName(e.target.value)}
          placeholder={t('keys.delegateChildNamePlaceholder')}
          className="control"
          required
        />
      </label>
      <TtlField id="delegate-ttl" ttl={ttl} maxSeconds={MAX_DELEGATE_TTL_SECONDS} onChange={setTtl} />
      <label className="flex flex-col gap-1 text-sm">
        <span className="text-[color:var(--astra-text-muted)]">{t('keys.dailyLimitMoney')}</span>
        <input
          value={budget}
          onChange={e => setBudget(e.target.value)}
          placeholder="50.00"
          className="control"
        />
        <span className="text-xs text-[color:var(--astra-text-muted)]">{t('keys.dailyLimitMoneyHint')}</span>
      </label>
      <label className="flex flex-col gap-1 text-sm">
        <span className="text-[color:var(--astra-text-muted)]">{t('keys.profileGrants')}</span>
        <input
          value={grants}
          onChange={e => setGrants(e.target.value)}
          placeholder={t('keys.profileGrantsPlaceholder')}
          className="control"
        />
        <span className="text-xs text-[color:var(--astra-text-muted)]">{t('keys.delegateGrantsNote')}</span>
      </label>
    </FormDrawer>
  )
}

// "Valid for": a whole amount in one unit. The server takes seconds, so the
// unit only picks the step (a one-hour child key is a first-class choice);
// the bound stays the server's.
function TtlField({ id, ttl, maxSeconds, onChange }: {
  id: string
  ttl: TtlDraft
  maxSeconds: number
  onChange: (next: TtlDraft) => void
}) {
  const { t } = useTranslation()
  return (
    <div className="flex flex-col gap-1 text-sm">
      <label htmlFor={`${id}-amount`} className="text-[color:var(--astra-text-muted)]">
        {t('keys.ttlAmount')}
      </label>
      <div className="flex gap-2">
        <input
          id={`${id}-amount`}
          type="number"
          min={1}
          max={maxTtlAmount(ttl.unit, maxSeconds)}
          step={1}
          value={ttl.amount}
          onChange={e => onChange({ ...ttl, amount: e.target.value })}
          className="control"
          required
        />
        <select
          aria-label={t('keys.ttlUnit')}
          value={ttl.unit}
          onChange={e => onChange({ ...ttl, unit: e.target.value as TtlUnit })}
          className="control"
        >
          {TTL_UNITS.map(unit => (
            <option key={unit.value} value={unit.value}>{t(unit.labelKey)}</option>
          ))}
        </select>
      </div>
    </div>
  )
}

// The principal delegation chain of one key. Only one overlay exists at a
// time: the issue form and the revoke dialog each replace the drawer while
// they are up and hand the screen back when they close (two stacked overlays
// would both answer the same Escape keypress).
function DelegationChainView({ agentKey, org, viewer, canManage, lifetime, onClose }: {
  agentKey: AgentKey
  org: string
  viewer: DelegationViewer
  canManage: boolean
  lifetime: Lifetime
  onClose: () => void
}) {
  const { t } = useTranslation()
  const [issueOpen, setIssueOpen] = useState(false)

  const fetchDelegations = useCallback(
    (signal: AbortSignal) => listAgentKeyDelegations(agentKey.id, org, { signal }),
    [agentKey.id, org],
  )
  const delegationsQuery = useScopedQuery({
    key: `agent-delegations|${org}|${agentKey.id}`,
    org,
    fetcher: fetchDelegations,
  })
  const { load: loadDelegations } = delegationsQuery
  const delegations = delegationsQuery.data ?? []
  // A revoke or issue succeeded, so the chain is re-read as a refresh, only
  // while this tree is live. A failed reload raises `refreshStale` (never
  // `error`): the rows keep their last state, and nothing revokes or issues
  // on them until it lands.
  const stale = delegationsQuery.refreshStale
  const [unverified, markUnverified] = useDelegationVerification(delegationsQuery)
  const reloadChain = useCallback(() => {
    if (lifetime.current.signal.aborted) return
    loadDelegations({ refresh: true })
  }, [lifetime, loadDelegations])
  const retryChain = useCallback(() => {
    if (lifetime.current.signal.aborted) return
    loadDelegations({ refresh: delegationsQuery.data !== null })
  }, [delegationsQuery.data, lifetime, loadDelegations])

  const revokeDelegationAction = useAction({
    id: 'keys.agent.delegation.revoke',
    risk: 'high',
    permission: 'agent_keys.manage',
    reversible: false,
    impact: t('keys.delegationRevokeConfirm'),
  })
  const handleRevoke = (row: PrincipalDelegation) => {
    revokeDelegationAction.run({
      entity: agentKey.name,
      confirmLabel: t('keys.revoke'),
      reason: {},
      execute: async ({ reason }) => {
        if (/[^\x20-\x7E]/.test(reason)) throw new Error(t('keys.delegationReasonAsciiOnly'))
        await revokeAgentKeyDelegation(agentKey.id, row.id, org, { ...auditReasonOpts(reason), signal: lifetime.current.signal })
      },
      onDone: reloadChain,
    })
  }

  if (revokeDelegationAction.dialogOpen) return revokeDelegationAction.ui
  if (issueOpen) {
    return (
      <IssueDelegationForm
        agentKey={agentKey}
        org={org}
        viewer={viewer}
        lifetime={lifetime}
        onClose={() => setIssueOpen(false)}
        onIssued={() => { markUnverified(); setIssueOpen(false); reloadChain() }}
      />
    )
  }

  return (
    <EntityDrawer
      kind={t('keys.delegationChainTitle')}
      title={agentKey.name}
      onClose={onClose}
      ids={[{ label: t('keys.keyId'), value: agentKey.id }]}
    >
      <section aria-label={t('keys.delegations')} className="flex flex-col gap-3">
        <div className="flex items-center justify-between gap-2">
          <h3 className="text-xs font-medium uppercase tracking-wide text-[color:var(--astra-text-muted)]">{t('keys.delegations')}</h3>
          {/* The server refuses to issue on a revoked key (409). */}
          <button
            type="button"
            className="btn-secondary"
            disabled={!canManage || unverified || !agentKey.active}
            onClick={() => setIssueOpen(true)}
          >
            {t('keys.delegationIssue')}
          </button>
        </div>
        {delegationsQuery.error !== '' && (
          <StateNotice state="error" message={delegationsQuery.error} action={{ label: t('common.retry'), onClick: retryChain }} />
        )}
        {stale && <StaleListNotice onRetry={retryChain} />}
        <DelegationList
          rows={delegations}
          loading={delegationsQuery.loading}
          stale={unverified}
          error={delegationsQuery.error}
          viewer={viewer}
          canManage={canManage}
          onRevoke={handleRevoke}
        />
        <p className="text-xs text-[color:var(--astra-text-muted)]">
          {t('keys.delegationChainNote')}
        </p>
      </section>
    </EntityDrawer>
  )
}

// A loading text shows only while nothing is on screen yet, and "no
// delegations" only once that was verified: a failed first load is reported
// by the error notice above, and a stale list may be missing the grant that
// was just issued — both render no list at all. `stale` also pauses Revoke:
// the row's state is the last verified one, not the current one.
function DelegationList({ rows, loading, stale, error, viewer, canManage, onRevoke }: {
  rows: PrincipalDelegation[]
  loading: boolean
  stale: boolean
  error: string
  viewer: DelegationViewer
  canManage: boolean
  onRevoke: (row: PrincipalDelegation) => void
}) {
  const { t } = useTranslation()
  if (loading && rows.length === 0) {
    return <p className="text-sm text-[color:var(--astra-text-muted)]">{t('keys.delegationLoading')}</p>
  }
  if (rows.length === 0) {
    return stale || error !== '' ? null : <p className="text-sm text-[color:var(--astra-text-muted)]">{t('keys.delegationEmpty')}</p>
  }
  return (
    <ul className="flex flex-col gap-2">
      {rows.map(row => (
        <DelegationRow key={row.id} row={row} viewer={viewer} canManage={canManage} stale={stale} onRevoke={onRevoke} />
      ))}
    </ul>
  )
}

function useDelegationVerification(query: ScopedQueryApi<PrincipalDelegation[]>): [boolean, () => void] {
  const [awaitingReadback, setAwaitingReadback] = useState(false)
  useEffect(() => {
    if (awaitingReadback && !query.loading && !query.refreshStale && query.error === '' && query.data !== null) {
      setAwaitingReadback(false)
    }
  }, [awaitingReadback, query.data, query.error, query.loading, query.refreshStale])
  return [awaitingReadback || query.data === null || query.loading || query.refreshStale || query.error !== '', () => setAwaitingReadback(true)]
}

function DelegationRow({ row, viewer, canManage, stale, onRevoke }: {
  row: PrincipalDelegation
  viewer: DelegationViewer
  canManage: boolean
  stale: boolean
  onRevoke: (row: PrincipalDelegation) => void
}) {
  const { t, i18n } = useTranslation()
  const state = delegationState(row)
  return (
    <li className="flex flex-col gap-2 rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule)] p-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="min-w-0 break-all text-sm font-medium" style={{ fontFamily: 'var(--astra-font-code)' }}>
          {row.permissions.join(', ')}
        </span>
        <span className="whitespace-nowrap text-xs text-[color:var(--astra-text-muted)]">{t(DELEGATION_STATE_LABEL_KEY[state])}</span>
      </div>
      <dl className="grid gap-x-4 gap-y-1 text-xs sm:grid-cols-2">
        <div>
          <dt className="text-[color:var(--astra-text-muted)]">{t('keys.delegationGrantor')}</dt>
          <dd className="mt-0.5 break-all">
            {row.grantor_type === 'root' ? t('keys.delegationGrantorRoot') : t('keys.delegationGrantorAdmin')} · <span style={{ fontFamily: 'var(--astra-font-code)' }}>{row.grantor_id}</span>
          </dd>
        </div>
        <div>
          <dt className="text-[color:var(--astra-text-muted)]">{t('keys.delegationSubject')}</dt>
          <dd className="mt-0.5">{row.subject_type === 'ci' ? t('keys.delegationSubjectCI') : t('keys.delegationSubjectAgent')}</dd>
        </div>
        <div>
          <dt className="text-[color:var(--astra-text-muted)]">{t('drawer.created')}</dt>
          <dd className="mt-0.5">{formatDateTimeIn(i18n.language, row.created_at)}</dd>
        </div>
        <div>
          <dt className="text-[color:var(--astra-text-muted)]">{t('keys.expiresAt')}</dt>
          <dd className="mt-0.5">{formatDateTimeIn(i18n.language, row.expires_at)}</dd>
        </div>
      </dl>
      <div className="flex items-center justify-between gap-2">
        <span className="min-w-0 break-all text-xs text-[color:var(--astra-text-muted)]" style={{ fontFamily: 'var(--astra-font-code)' }}>{row.id}</span>
        <button
          type="button"
          className="btn-secondary"
          disabled={!canManage || stale || state !== 'live' || !canRevokeDelegation(row, viewer)}
          onClick={() => onRevoke(row)}
        >
          {t('keys.revoke')}
        </button>
      </div>
    </li>
  )
}

// The checklist renders from the server's closed permission vocabulary, so
// its label keys are dynamic. A permission the viewer does not hold is
// disabled: the server refuses to issue it.
function IssueDelegationForm({ agentKey, org, viewer, lifetime, onClose, onIssued }: {
  agentKey: AgentKey
  org: string
  viewer: DelegationViewer
  lifetime: Lifetime
  onClose: () => void
  onIssued: () => void
}) {
  const { t } = useTranslation()
  const [selected, setSelected] = useState<string[]>([])
  const [ttl, setTtl] = useState<TtlDraft>({ amount: '7', unit: 'days' })
  const [subjectType, setSubjectType] = useState<'agent' | 'ci'>('agent')

  const toggle = (value: string, checked: boolean) => {
    setSelected(prev => (checked ? [...prev, value] : prev.filter(p => p !== value)))
  }

  const submit = async () => {
    const parsed = parseDelegationIssueDraft({ permissions: selected, ttl, subjectType })
    if (!parsed.ok) {
      if (parsed.field === 'permissions') {
        const message = parsed.reason === 'required' ? t('keys.delegationPermissionsRequired') : t('keys.delegationPermissionsNote')
        throw new Error(message)
      }
      if (parsed.field === 'subjectType') throw new Error(t('keys.delegationSubjectInvalid'))
      throw new Error(t('keys.delegationTtlInvalid'))
    }
    await issueAgentKeyDelegation(agentKey.id, org, parsed.value, { signal: lifetime.current.signal })
    // The org switched while the request was in flight: this tree is
    // detached, so nothing is refreshed.
    if (lifetime.current.signal.aborted) return
    onIssued()
  }

  return (
    <FormDrawer
      open
      kind={t('keys.delegationChainTitle')}
      title={t('keys.delegationIssue')}
      submitLabel={t('keys.delegationIssue')}
      onClose={onClose}
      onSubmit={submit}
    >
      <fieldset className="flex flex-col gap-1 text-sm">
        <legend className="text-[color:var(--astra-text-muted)]">{t('keys.delegationPermissions')}</legend>
        {DELEGATION_PERMISSION_OPTIONS.map(opt => (
          <label key={opt.value} className="flex items-center gap-2">
            <input
              type="checkbox"
              checked={selected.includes(opt.value)}
              disabled={!canDelegatePermission(opt.value, viewer)}
              onChange={e => toggle(opt.value, e.target.checked)}
            />
            <span>{t(opt.labelKey)}</span>
          </label>
        ))}
        <span className="text-xs text-[color:var(--astra-text-muted)]">{t('keys.delegationPermissionsNote')}</span>
      </fieldset>
      <TtlField id="issue-ttl" ttl={ttl} maxSeconds={MAX_DELEGATION_TTL_SECONDS} onChange={setTtl} />
      <label className="flex flex-col gap-1 text-sm">
        <span className="text-[color:var(--astra-text-muted)]">{t('keys.delegationSubject')}</span>
        <select
          value={subjectType}
          onChange={e => setSubjectType(e.target.value === 'ci' ? 'ci' : 'agent')}
          className="control"
        >
          <option value="agent">{t('keys.delegationSubjectAgent')}</option>
          <option value="ci">{t('keys.delegationSubjectCI')}</option>
        </select>
      </label>
    </FormDrawer>
  )
}
