import { useCallback, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { activateVerifiedChat, disableVerifiedChat, listVerifiedChat, type VerifiedRoute } from '../../api/verifiedChat'
import { useAction, auditReasonOpts } from '../../components/astra/ActionDialog'
import { StateNotice } from '../../components/astra/StateNotice'
import { useScopedQuery } from '../../hooks/useScopedQuery'

const control = 'rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule-strong)] bg-[color:var(--astra-surface)] px-3 py-2 text-sm disabled:opacity-50'
const adapters = ['zai-coding', 'openai', 'openai-compat', 'anthropic']

export function VerifiedChatSection({ org }: { org: string }) {
  const { t } = useTranslation()
  const fetcher = useCallback((signal: AbortSignal) => listVerifiedChat(org, { signal }), [org])
  const query = useScopedQuery({ key: `verified-chat|${org}`, org, fetcher })
  if (query.error) {
    return <StateNotice state="error" message={t('verifiedChat.loadFailed')} action={{ label: t('common.retry'), onClick: () => query.load() }} />
  }
  if (!query.data?.available) return null
  return <ChatRoutes org={org} rows={query.data.data ?? []} reload={() => query.load()} />
}

interface RoutesProps {
  org: string
  rows: VerifiedRoute[]
  reload: () => void
}

function ChatRoutes({ org, rows, reload }: RoutesProps) {
  const { t } = useTranslation()
  const [name, setName] = useState('')
  const current = rows.find(row => row.model_name === name)
  const draftKey = JSON.stringify([name, current?.key_version, current?.provider, current?.upstream_url])
  const action = useAction({ id: 'verifiedChat.change', risk: 'high', reversible: false })

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const form = event.currentTarget
    const provider = form.querySelector('select')!.value
    const endpoint = form.querySelector<HTMLInputElement>('input[type=url]')!.value
    const secret = form.querySelector<HTMLInputElement>('input[type=password]')!
    action.run({
      entity: name,
      confirmLabel: t('verifiedChat.activate'),
      impact: t('verifiedChat.probe', { provider, endpoint, org }),
      reason: {},
      execute: async ({ reason }) => {
        const key = secret.value
        secret.value = ''
        if (!key) throw new Error(t('providerKeys.errKeyRequired'))
        await activateVerifiedChat(org, {
          model_name: name, provider, upstream_url: endpoint, upstream_api_key: key,
          revision: current?.key_version ?? 0,
        }, auditReasonOpts(reason))
      },
      onDone: reload,
    })
  }

  function disable(row: VerifiedRoute) {
    action.run({
      entity: row.model_name, confirmLabel: t('models.disable'), reason: {},
      impact: t('verifiedChat.stop', { org }),
      execute: ({ reason }) => disableVerifiedChat(org, row, auditReasonOpts(reason)),
      onDone: reload,
    })
  }

  return (
    <section aria-labelledby="verified-chat-title" className="space-y-3">
      <h2 id="verified-chat-title" className="text-lg font-semibold">{t('verifiedChat.title')}</h2>
      <p className="text-sm text-[color:var(--astra-text-muted)]">{t('verifiedChat.help')}</p>
      <ul className="divide-y divide-[color:var(--astra-rule)] text-sm">
        {rows.map(row => (
          <li key={row.model_name} className="flex flex-wrap items-center gap-3 py-2">
            <strong className="break-all">{row.model_name}</strong>
            <span>{row.provider}</span>
            <span className="break-all">{row.upstream_url}</span>
            <span>{t('verifiedChat.version', { revision: row.key_version })}</span>
            <button className={control} type="button" onClick={() => setName(row.model_name)}>{t('common.edit')}</button>
            {row.enabled && row.chat_verified_at ? (
              <button className={control} type="button" onClick={() => disable(row)}>{t('models.disable')}</button>
            ) : <span>{t('verifiedChat.unverified')}</span>}
          </li>
        ))}
      </ul>
      <form className="flex flex-wrap items-end gap-3 text-sm" onSubmit={submit}>
        <label className="grid gap-1">{t('models.model')}
          <input className={control} value={name} onChange={event => setName(event.target.value)} maxLength={128} required />
        </label>
        <fieldset key={draftKey} className="flex flex-wrap items-end gap-3">
          <label className="grid gap-1">{t('providerKeys.provider')}
            <select className={control} defaultValue={current?.provider} required>
              {adapters.map(adapter => <option key={adapter} value={adapter}>{adapter}</option>)}
            </select>
          </label>
          <label className="grid gap-1">{t('providerKeys.baseUrl')}
            <input className={control} type="url" defaultValue={current?.upstream_url} required />
          </label>
          <label className="grid gap-1">{t('providerKeys.key')}
            <input className={control} type="password" autoComplete="new-password" minLength={8} required />
          </label>
        </fieldset>
        <button className={control} type="submit" disabled={action.busy}>{t('verifiedChat.activate')}</button>
        <button className={control} type="button" onClick={reload}>{t('common.load')}</button>
      </form>
      {action.ui}
    </section>
  )
}
