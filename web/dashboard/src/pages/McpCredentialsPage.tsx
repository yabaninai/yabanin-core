import { useCallback, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  deleteMcpGrant, deleteMcpServerCredential, deleteMcpUserCredential,
  getMcpServerCredential, listMcpGrants, listMcpServers, listMcpUserCredentials,
  putMcpServerCredential,
  type McpCredKind, type McpGrant, type McpServer, type McpServerCredential,
  type McpUserCredential, type McpUserCredStatus,
} from '../api/mcpCredentials.ts'
import { ApiError } from '../api/transport.ts'
import { OrgSelect } from '../components/OrgSelect'
import { DataTable, type DataTableColumn } from '../components/astra/DataTable'
import { PageHeader } from '../components/astra/PageHeader'
import { StateNotice } from '../components/astra/StateNotice'
import { useAction, auditReasonOpts } from '../components/astra/ActionDialog'
import { useFocusTrap } from '../components/astra/useFocusTrap'
import { usePermissions } from '../hooks/usePermissions'
import { useHashParam } from '../hooks/useHashParam'
import { useScopedQuery } from '../hooks/useScopedQuery'
import { formatDateTime } from '../i18n/format'
import {
  buildHeadersPayload, buildOauthPayload, maskSecretLast4, statusLabelKey, statusTone,
  type HeaderPairDraft, type OauthDraft,
} from './mcpcreds/mcpCredsHelpers'

// Keep credential drafts in the open dialog only. Submit once and discard the draft.

type T = ReturnType<typeof useTranslation>['t']

function errorOf(e: unknown): string {
  if (e instanceof ApiError) return e.message
  return e instanceof Error ? e.message : String(e)
}

function CredStatusChip({ status, t }: { status: McpUserCredStatus; t: T }) {
  const tone = statusTone(status)
  const color = tone === 'success' ? 'var(--astra-success)'
    : tone === 'warning' ? 'var(--astra-warning)'
    : tone === 'danger' ? 'var(--astra-danger)'
    : 'var(--astra-text-muted)'
  const glyph = tone === 'success' ? '●' : tone === 'muted' ? '○' : '△'
  return (
    <span className="inline-flex items-center gap-1 text-sm" style={{ color }}>
      <span aria-hidden="true">{glyph}</span>
      {t(statusLabelKey(status))}
    </span>
  )
}

function EnabledChip({ enabled, t }: { enabled: boolean; t: T }) {
  const color = enabled ? 'var(--astra-success)' : 'var(--astra-text-muted)'
  return (
    <span className="inline-flex items-center gap-1 text-sm" style={{ color }}>
      <span aria-hidden="true">{enabled ? '●' : '○'}</span>
      {t(enabled ? 'mcpCreds.on' : 'mcpCreds.off')}
    </span>
  )
}

// -----
// The one-time values dialog: password inputs for every secret field, drafts
// live only while mounted, the payload leaves exactly once via onSubmit.
// -----

const EMPTY_OAUTH: OauthDraft = { clientId: '', clientSecret: '', authUrl: '', tokenUrl: '', scopes: '' }

function CredValuesDialog({
  heading, impact, busy, error, onSubmit, onCancel,
}: {
  heading: string
  impact: string
  busy: boolean
  error: string
  onSubmit: (kind: McpCredKind, payload: Record<string, string>) => void
  onCancel: () => void
}) {
  const { t } = useTranslation()
  const panelRef = useRef<HTMLDivElement | null>(null)
  useFocusTrap(panelRef, onCancel)
  const [kind, setKind] = useState<McpCredKind>('headers')
  const [pairs, setPairs] = useState<HeaderPairDraft[]>([{ name: '', value: '' }])
  const [oauth, setOauth] = useState<OauthDraft>(EMPTY_OAUTH)
  const [problem, setProblem] = useState('')

  const setPair = (idx: number, patch: Partial<HeaderPairDraft>) => {
    setPairs(prev => prev.map((p, i) => (i === idx ? { ...p, ...patch } : p)))
  }

  const submit = () => {
    if (kind === 'headers') {
      const result = buildHeadersPayload(pairs)
      if (!result.ok) {
        setProblem(t(`mcpCreds.problem.${result.problem}`))
        return
      }
      onSubmit('headers', result.payload)
      return
    }
    const result = buildOauthPayload(oauth)
    if (!result.ok) {
      setProblem(t(`mcpCreds.problem.${result.problem}`))
      return
    }
    onSubmit('oauth', result.payload)
  }

  const inputCls = 'control w-full'
  const labelCls = 'mb-1 block text-sm text-[color:var(--astra-text-muted)]'

  return (
    <div className="astra-overlay">
      <div
        ref={panelRef}
        role="dialog"
        aria-modal="true"
        aria-label={heading}
        className="card astra-dialog"
      >
        <h2 className="text-lg font-medium">{heading}</h2>
        <p className="mt-2 text-sm text-[color:var(--astra-text-muted)]">{impact}</p>

        <fieldset className="mt-3">
          <legend className={labelCls}>{t('mcpCreds.kindLabel')}</legend>
          <div className="flex gap-4 text-sm">
            <label className="inline-flex items-center gap-1">
              <input type="radio" name="mcp-cred-kind" checked={kind === 'headers'} onChange={() => setKind('headers')} />
              {t('mcpCreds.kindHeaders')}
            </label>
            <label className="inline-flex items-center gap-1">
              <input type="radio" name="mcp-cred-kind" checked={kind === 'oauth'} onChange={() => setKind('oauth')} />
              {t('mcpCreds.kindOauth')}
            </label>
          </div>
        </fieldset>

        {kind === 'headers' ? (
          <div className="mt-3 flex flex-col gap-2">
            <span className={labelCls}>{t('mcpCreds.headersHint')}</span>
            {pairs.map((pair, idx) => (
              <div key={idx} className="grid grid-cols-1 gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)]">
                <div>
                  <label className={labelCls} htmlFor={`mcp-hdr-name-${idx}`}>{t('mcpCreds.headerName')}</label>
                  <input
                    id={`mcp-hdr-name-${idx}`}
                    className={inputCls}
                    value={pair.name}
                    onChange={e => setPair(idx, { name: e.target.value })}
                    autoComplete="off"
                    spellCheck={false}
                  />
                </div>
                <div>
                  <label className={labelCls} htmlFor={`mcp-hdr-value-${idx}`}>{t('mcpCreds.headerValue')}</label>
                  <input
                    id={`mcp-hdr-value-${idx}`}
                    type="password"
                    className={inputCls}
                    value={pair.value}
                    onChange={e => setPair(idx, { value: e.target.value })}
                    autoComplete="new-password"
                    spellCheck={false}
                  />
                </div>
              </div>
            ))}
            <button type="button" className="btn-secondary w-fit" onClick={() => setPairs(prev => [...prev, { name: '', value: '' }])}>
              {t('mcpCreds.addHeader')}
            </button>
          </div>
        ) : (
          <div className="mt-3 grid grid-cols-1 gap-2 sm:grid-cols-2">
            <div>
              <label className={labelCls} htmlFor="mcp-oauth-client-id">{t('mcpCreds.oauthClientId')}</label>
              <input id="mcp-oauth-client-id" className={inputCls} value={oauth.clientId} onChange={e => setOauth({ ...oauth, clientId: e.target.value })} autoComplete="off" spellCheck={false} />
            </div>
            <div>
              <label className={labelCls} htmlFor="mcp-oauth-client-secret">{t('mcpCreds.oauthClientSecret')}</label>
              <input id="mcp-oauth-client-secret" type="password" className={inputCls} value={oauth.clientSecret} onChange={e => setOauth({ ...oauth, clientSecret: e.target.value })} autoComplete="new-password" spellCheck={false} />
            </div>
            <div>
              <label className={labelCls} htmlFor="mcp-oauth-auth-url">{t('mcpCreds.oauthAuthUrl')}</label>
              <input id="mcp-oauth-auth-url" className={inputCls} value={oauth.authUrl} onChange={e => setOauth({ ...oauth, authUrl: e.target.value })} autoComplete="off" spellCheck={false} placeholder="https://…" />
            </div>
            <div>
              <label className={labelCls} htmlFor="mcp-oauth-token-url">{t('mcpCreds.oauthTokenUrl')}</label>
              <input id="mcp-oauth-token-url" className={inputCls} value={oauth.tokenUrl} onChange={e => setOauth({ ...oauth, tokenUrl: e.target.value })} autoComplete="off" spellCheck={false} placeholder="https://…" />
            </div>
            <div className="sm:col-span-2">
              <label className={labelCls} htmlFor="mcp-oauth-scopes">{t('mcpCreds.oauthScopes')}</label>
              <input id="mcp-oauth-scopes" className={inputCls} value={oauth.scopes} onChange={e => setOauth({ ...oauth, scopes: e.target.value })} autoComplete="off" spellCheck={false} />
            </div>
          </div>
        )}

        {(problem || error) && (
          <p role="alert" className="mt-3 text-sm" style={{ color: 'var(--astra-danger)' }}>
            {t('actions.errorLabel')}: {problem || error}
          </p>
        )}
        <div className="mt-4 flex justify-end gap-2">
          <button type="button" className="btn-secondary" onClick={onCancel} disabled={busy}>{t('common.cancel')}</button>
          <button type="button" className="btn-primary" onClick={submit} disabled={busy}>{t('mcpCreds.submitOnce')}</button>
        </div>
      </div>
    </div>
  )
}

/** Server-level connect/rotate dialog wrapper — keeps the rotate/connect
 * heading choice on a plain identifier so the i18n keys gate can verify both
 * branches statically. */
function ServerCredDialog({
  server, cred, busy, error, onSubmit, onCancel,
}: {
  server: McpServer
  cred: McpServerCredential | null
  busy: boolean
  error: string
  onSubmit: (kind: McpCredKind, payload: Record<string, string>) => void
  onCancel: () => void
}) {
  const { t } = useTranslation()
  const rotating = cred !== null
  return (
    <CredValuesDialog
      heading={t(rotating ? 'mcpCreds.rotateTitle' : 'mcpCreds.connectTitle', { name: server.name })}
      impact={t('mcpCreds.valuesImpact')}
      busy={busy}
      error={error}
      onSubmit={onSubmit}
      onCancel={onCancel}
    />
  )
}

export function McpCredentialsPage() {
  const { t } = useTranslation()
  const [orgId, setOrgId] = useHashParam('org')
  const org = orgId.trim()
  const { loading, isRoot } = usePermissions()

  return (
    <div className="space-y-6">
      <PageHeader title={t('mcpCreds.title')} purpose={t('mcpCreds.purpose')} appliedScope={org || undefined} />
      <div className="flex flex-wrap gap-3 items-end">
        <label className="flex flex-col gap-1 text-sm">
          <span className="text-[color:var(--astra-text-muted)]">{t('mcpCreds.orgId')}</span>
          <OrgSelect value={orgId} onChange={setOrgId} autoSelect className="sm:w-72" manualAriaLabel={t('mcpCreds.orgUuid')} />
        </label>
      </div>
      <McpCredentialScope key={org} org={org} checkingRights={loading} isRoot={isRoot} />
    </div>
  )
}

function McpCredentialScope({ org, checkingRights, isRoot }: { org: string; checkingRights: boolean; isRoot: boolean }) {
  const { t } = useTranslation()
  if (!org) return <StateNotice state="not-loaded" message={t('mcpCreds.notLoaded')} />
  if (checkingRights) return <StateNotice state="loading" message={t('mcpCreds.checkingRights')} />
  if (!isRoot) return <StateNotice state="empty" message={t('mcpCreds.noAccess')} />
  return <McpCredentialRegistries org={org} />
}

async function readMcpServerRegistry(org: string, signal: AbortSignal) {
  const opts = { signal }
  const servers = await listMcpServers(org, opts)
  const [creds, grants] = await Promise.all([
    Promise.all(servers.map(async s => [s.name, await getMcpServerCredential(org, s.name, opts)] as const)),
    Promise.all(servers.map(async s => [s.name, await listMcpGrants(org, s.name, opts)] as const)),
  ])
  return { servers, creds: Object.fromEntries(creds), grants: Object.fromEntries(grants) }
}

function McpCredentialRegistries({ org }: { org: string }) {
  const { t } = useTranslation()
  const fetcher = useCallback((signal: AbortSignal) => readMcpServerRegistry(org, signal), [org])
  const { data, loading, error, load } = useScopedQuery({ key: org, org, fetcher })
  const waitingForRegistry = loading || data === null

  const [credDialog, setCredDialog] = useState<{ server: McpServer } | null>(null)
  const [credBusy, setCredBusy] = useState(false)
  const [credError, setCredError] = useState('')
  const [grantRevision, setGrantRevision] = useState(0)

  const openConnect = useCallback((server: McpServer) => {
    setCredError('')
    setCredDialog({ server })
  }, [])

  const submitCred = useCallback(async (kind: McpCredKind, payload: Record<string, string>) => {
    if (!credDialog) return
    const server = credDialog.server
    setCredBusy(true)
    setCredError('')
    try {
      await putMcpServerCredential(org, server.name, { kind, secret: payload })
      setCredDialog(null)
      load()
    } catch (e: unknown) {
      setCredError(errorOf(e))
    } finally {
      setCredBusy(false)
    }
  }, [credDialog, load, org])

  const deleteCredAction = useAction({ id: 'mcpCreds.serverCred.delete', risk: 'high', reversible: false })
  const confirmDeleteCred = useCallback((server: McpServer) => {
    deleteCredAction.run({
      entity: server.name,
      confirmLabel: t('mcpCreds.deleteCredConfirm', { name: server.name }),
      impact: <span>{t('mcpCreds.deleteCredImpact')}</span>,
      execute: () => deleteMcpServerCredential(org, server.name),
      onDone: () => load(),
    })
  }, [deleteCredAction, load, org, t])

  const revokeGrantAction = useAction({ id: 'mcpCreds.grant.revoke', risk: 'high', reversible: false })
  const confirmRevokeGrant = useCallback((server: McpServer, grant: McpGrant) => {
    revokeGrantAction.run({
      entity: grant.agent_id,
      confirmLabel: t('mcpCreds.revokeGrantConfirm', { agent: grant.agent_id, name: server.name }),
      impact: <span>{t('mcpCreds.revokeGrantImpact')}</span>,
      reason: {},
      execute: ({ reason }) => deleteMcpGrant(org, server.name, grant.agent_id, auditReasonOpts(reason)),
      onDone: () => { load(); setGrantRevision(revision => revision + 1) },
    })
  }, [org, revokeGrantAction, load, t])

  const serverRows = useMemo(() => (data?.servers ?? []).map(server => ({ server, cred: data?.creds[server.name] ?? null })), [data])

  const serverColumns: DataTableColumn<{ server: McpServer; cred: McpServerCredential | null }>[] = [
    {
      key: 'name', header: t('mcpCreds.colServer'), type: 'text', getSortValue: r => r.server.name,
      render: r => (
        <span className="flex flex-col">
          <span style={{ fontFamily: 'var(--astra-font-code)' }}>{r.server.name}</span>
          {r.server.display_name && r.server.display_name !== r.server.name && (
            <span className="text-xs text-[color:var(--astra-text-muted)]">{r.server.display_name}</span>
          )}
        </span>
      ),
    },
    { key: 'kind', header: t('mcpCreds.colKind'), type: 'text', getSortValue: r => r.cred?.kind ?? '', render: r => r.cred?.kind ?? '—' },
    {
      key: 'secret', header: t('mcpCreds.colSecret'), type: 'text', getSortValue: r => r.cred?.secret_last4 ?? '',
      render: r => (r.cred?.has_secret
        ? <span style={{ fontFamily: 'var(--astra-font-code)' }}>{maskSecretLast4(r.cred.secret_last4)}</span>
        : <span className="text-[color:var(--astra-text-muted)]">{t('mcpCreds.noSecret')}</span>),
    },
    {
      key: 'enabled', header: t('mcpCreds.colEnabled'), type: 'text', getSortValue: r => (r.cred?.enabled ? '1' : '0'),
      render: r => (r.cred ? <EnabledChip enabled={r.cred.enabled} t={t} /> : '—'),
    },
    {
      key: 'updated_at', header: t('mcpCreds.colUpdated'), type: 'text', getSortValue: r => r.cred?.updated_at ?? '',
      render: r => (r.cred
        ? <span style={{ fontVariantNumeric: 'tabular-nums' }}>{formatDateTime(r.cred.updated_at)}</span>
        : '—'),
    },
  ]

  const grantRows = useMemo(() => (data?.servers ?? []).flatMap(server => (data?.grants[server.name] ?? []).map(grant => ({ server, grant }))), [data])

  const grantColumns: DataTableColumn<{ server: McpServer; grant: McpGrant }>[] = [
    { key: 'server', header: t('mcpCreds.colServer'), type: 'text', getSortValue: r => r.server.name, render: r => <span style={{ fontFamily: 'var(--astra-font-code)' }}>{r.server.name}</span> },
    { key: 'agent', header: t('mcpCreds.colAgent'), type: 'text', getSortValue: r => r.grant.agent_id, render: r => <span style={{ fontFamily: 'var(--astra-font-code)' }}>{r.grant.agent_id}</span> },
    { key: 'enabled', header: t('mcpCreds.colEnabled'), type: 'text', getSortValue: r => (r.grant.enabled ? '1' : '0'), render: r => <EnabledChip enabled={r.grant.enabled} t={t} /> },
    { key: 'tools', header: t('mcpCreds.colTools'), type: 'number', align: 'right', getSortValue: r => r.grant.allowed_tools.length, render: r => <span style={{ fontVariantNumeric: 'tabular-nums' }}>{r.grant.allowed_tools.length}</span> },
    { key: 'updated', header: t('mcpCreds.colUpdated'), type: 'text', getSortValue: r => r.grant.updated_at, render: r => <span style={{ fontVariantNumeric: 'tabular-nums' }}>{formatDateTime(r.grant.updated_at)}</span> },
  ]

  const rowBtnCls = 'btn-secondary text-xs'

  return (
    <div className="space-y-6">
      {error ? (
        <StateNotice state="error" message={error} action={{ label: t('common.retry'), onClick: () => load() }} />
      ) : (
        <>
          <section aria-labelledby="mcp-creds-servers-title" className="flex flex-col gap-3">
            <h2 id="mcp-creds-servers-title" className="text-lg font-semibold text-[color:var(--astra-ink)]">{t('mcpCreds.serversTitle')}</h2>
            <p className="text-sm text-[color:var(--astra-text-muted)]">{t('mcpCreds.serversAbout')}</p>
            <DataTable
              columns={serverColumns} rows={serverRows} getRowId={r => r.server.id || r.server.name}
              loading={waitingForRegistry} empty={t('mcpCreds.serversEmpty')}
              page={1} pageSize={50} onPageChange={() => {}} caption={t('mcpCreds.serversCaption')}
              renderActions={r => r.cred ? (
                <span className="flex gap-2">
                  <button type="button" className={rowBtnCls} onClick={() => openConnect(r.server)}>{t('mcpCreds.rotate')}</button>
                  <button type="button" className={rowBtnCls} onClick={() => confirmDeleteCred(r.server)}>{t('common.delete')}</button>
                </span>
              ) : (
                <button type="button" className="btn-primary text-xs" onClick={() => openConnect(r.server)}>{t('mcpCreds.connect')}</button>
              )}
            />
          </section>
          <section aria-labelledby="mcp-creds-grants-title" className="flex flex-col gap-3">
            <h2 id="mcp-creds-grants-title" className="text-lg font-semibold text-[color:var(--astra-ink)]">{t('mcpCreds.grantsTitle')}</h2>
            <p className="text-sm text-[color:var(--astra-text-muted)]">{t('mcpCreds.grantsAbout')}</p>
            <DataTable
              columns={grantColumns} rows={grantRows} getRowId={r => r.grant.id}
              loading={waitingForRegistry} empty={t('mcpCreds.grantsEmpty')}
              page={1} pageSize={50} onPageChange={() => {}} caption={t('mcpCreds.grantsCaption')}
              renderActions={r => (
                <button type="button" className={rowBtnCls} onClick={() => confirmRevokeGrant(r.server, r.grant)}>{t('mcpCreds.revoke')}</button>
              )}
            />
          </section>
        </>
      )}
      <McpUserCredentialRegistry key={grantRevision} org={org} />

      {credDialog && (
        <ServerCredDialog
          server={credDialog.server}
          cred={data?.creds[credDialog.server.name] ?? null}
          busy={credBusy}
          error={credError}
          onSubmit={(kind, payload) => { void submitCred(kind, payload) }}
          onCancel={() => setCredDialog(null)}
        />
      )}

      {deleteCredAction.ui}
      {revokeGrantAction.ui}
    </div>
  )
}

function McpUserCredentialRegistry({ org }: { org: string }) {
  const { t } = useTranslation()
  const fetcher = useCallback((signal: AbortSignal) => listMcpUserCredentials(org, { signal }), [org])
  const { data, loading, error, load } = useScopedQuery({ key: org, org, fetcher })
  const [page, setPage] = useState(1)
  const revoke = useAction({ id: 'mcpCreds.userCred.revoke', risk: 'high', reversible: false })

  const confirmRevoke = (row: McpUserCredential) => {
    const entity = `${row.server_name}/${row.agent_key_id}`
    revoke.run({
      entity,
      confirmLabel: t('mcpCreds.revokeUserConfirm', { entity }),
      impact: <span>{t('mcpCreds.revokeUserImpact')}</span>,
      execute: ({ value }) => deleteMcpUserCredential(org, row.server_name, row.agent_key_id, value),
      onDone: () => { setPage(1); load() },
    })
  }

  const userColumns: DataTableColumn<McpUserCredential>[] = [
    { key: 'server', header: t('mcpCreds.colServer'), type: 'text', getSortValue: r => r.server_name, render: r => <span style={{ fontFamily: 'var(--astra-font-code)' }}>{r.server_name}</span> },
    { key: 'agent', header: t('mcpCreds.colAgent'), type: 'text', getSortValue: r => r.agent_key_id, render: r => <span style={{ fontFamily: 'var(--astra-font-code)' }}>{r.agent_key_id}</span> },
    { key: 'status', header: t('mcpCreds.colStatus'), type: 'text', getSortValue: r => r.status, render: r => <CredStatusChip status={r.status} t={t} /> },
    { key: 'kind', header: t('mcpCreds.colKind'), type: 'text', getSortValue: r => r.kind },
    {
      key: 'secret', header: t('mcpCreds.colSecret'), type: 'text', getSortValue: r => r.secret_last4,
      render: r => (r.has_secret
        ? <span style={{ fontFamily: 'var(--astra-font-code)' }}>{maskSecretLast4(r.secret_last4)}</span>
        : <span className="text-[color:var(--astra-text-muted)]">{t('mcpCreds.noSecret')}</span>),
    },
    { key: 'updated', header: t('mcpCreds.colUpdated'), type: 'text', getSortValue: r => r.updated_at, render: r => <span style={{ fontVariantNumeric: 'tabular-nums' }}>{formatDateTime(r.updated_at)}</span> },
  ]

  return (
    <section aria-labelledby="mcp-creds-user-title" className="flex flex-col gap-3">
      <h2 id="mcp-creds-user-title" className="text-lg font-semibold text-[color:var(--astra-ink)]">{t('mcpCreds.userTitle')}</h2>
      <p className="text-sm text-[color:var(--astra-text-muted)]">{t('mcpCreds.userAbout')}</p>
      {error ? (
        <StateNotice state="error" message={error} action={{ label: t('common.retry'), onClick: () => load() }} />
      ) : (
        <DataTable
          columns={userColumns} rows={data ?? []} getRowId={r => r.id}
          loading={data === null || loading} empty={t('mcpCreds.userEmpty')}
          page={page} pageSize={50} onPageChange={setPage} caption={t('mcpCreds.userCaption')}
          renderActions={r => (
            <button type="button" className="btn-secondary text-xs" onClick={() => confirmRevoke(r)}>{t('mcpCreds.revoke')}</button>
          )}
        />
      )}
      {revoke.ui}
    </section>
  )
}
