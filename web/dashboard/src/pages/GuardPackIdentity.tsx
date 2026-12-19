import { useTranslation } from 'react-i18next'

export function SigningIdentity({ source }: { source: { key_id: string; digest: string } }) {
  const { t } = useTranslation()
  return (
    <dl className="grid grid-cols-[auto_minmax(0,1fr)] items-baseline gap-x-3 gap-y-1 text-xs font-normal">
      <dt className="text-[color:var(--astra-text-muted)]">{t('guardPacks.coverage.signer')}</dt>
      <dd><code dir="ltr" className="break-all">{source.key_id}</code></dd>
      <dt className="text-[color:var(--astra-text-muted)]">{t('guardPacks.coverage.digest')}</dt>
      <dd><code dir="ltr" className="break-all">{source.digest}</code></dd>
    </dl>
  )
}
