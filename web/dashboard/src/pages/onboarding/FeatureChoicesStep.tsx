import type { ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { StateNotice } from '../../components/astra/StateNotice'
import { wizardItemDisplayState } from '../../lib/onboarding'
import {
  featureDone, featureFresh, featureItemKey,
  type FeatureAccess, type FeatureApplyOutcome, type FeatureCacheSaved, type FeatureItem, type FeatureKind,
  type FeatureRetentionSaved,
} from '../../lib/onboardingFeatures'
import { StepHeader } from './StepHeader'
import { useFeatureChoices } from './useFeatureChoices'

type Translate = ReturnType<typeof useTranslation>['t']
type FeatureModel = ReturnType<typeof useFeatureChoices>

// The saved state words: each t() call keeps a literal key (keys.test.ts).
function retentionWord(t: Translate, saved: FeatureRetentionSaved | null, access: FeatureAccess): string {
  if (!access.canRetain) return t('welcome.featuresNeedsOrgUpdate')
  if (saved === null) return t('welcome.wizardStateUnknown')
  if (saved.enabled === null) return t('welcome.featuresStateInherited')
  return saved.enabled ? t('orgSettings.on') : t('orgSettings.off')
}

function cacheWord(t: Translate, saved: FeatureCacheSaved | null, access: FeatureAccess): string {
  if (!access.canCache) return t('welcome.featuresNeedsRoot')
  if (saved === null) return t('welcome.wizardStateUnknown')
  const state = saved.cache_enabled ? t('orgSettings.on') : t('orgSettings.off')
  return `${state} · ${t('orgSettings.cacheModeLabel')}: ${saved.cache_mode}`
}

function savedWord(t: Translate, loading: boolean, word: string): string {
  return loading ? t('welcome.stateChecking') : word
}

function SavedLine({ kind, label, word }: { kind: FeatureKind; label: string; word: string }): ReactNode {
  return (
    <div className="flex flex-col gap-0.5">
      <dt className="font-medium text-[color:var(--astra-ink)]">{label}</dt>
      <dd data-testid={`welcome-feature-saved-${kind}`} className="text-[color:var(--astra-text-muted)]">{word}</dd>
    </div>
  )
}

// One choice box. Disabled = the role cannot write it, no write could be
// planned for it now (its saved state is unknown, and for the cache so is
// the setup's freshness, exactly as featureChanges decides), or an apply is
// in flight. A submitted choice stays visible but is not offered against an
// unread state.
function boxDisabled(model: FeatureModel, access: FeatureAccess, kind: FeatureKind): boolean {
  const writable = kind === 'retention' ? access.canRetain : access.canCache
  const plannable = model.saved[kind] !== null && (kind === 'retention' || model.saved.retention !== null)
  return !writable || !plannable || model.applying
}
function FeatureBox({ kind, label, hint, checked, disabled, reason, onChange }: {
  kind: FeatureKind
  label: string
  hint: string
  checked: boolean
  disabled: boolean
  reason?: string
  onChange: (next: boolean) => void
}): ReactNode {
  return (
    <div className="flex flex-col gap-1">
      <label htmlFor={`welcome-feature-${kind}`} className="flex min-h-[44px] cursor-pointer items-start gap-2">
        <input
          id={`welcome-feature-${kind}`}
          data-testid={`welcome-feature-${kind}-box`}
          type="checkbox"
          className="mt-1 accent-[color:var(--astra-action)]"
          checked={checked}
          disabled={disabled}
          onChange={e => onChange(e.target.checked)}
        />
        <span className="flex flex-col gap-0.5">
          <span className="text-sm font-medium text-[color:var(--astra-ink)]">{label}</span>
          <span className="text-xs text-[color:var(--astra-text-muted)]">{hint}</span>
          {reason && <span className="text-xs text-[color:var(--astra-text-muted)]">{reason}</span>}
        </span>
      </label>
    </div>
  )
}

// One pending write. Its own outcome stands until a read-back of the saved
// state reconciles it.
function PendingRow({ item, outcome }: { item: FeatureItem; outcome: FeatureApplyOutcome | undefined }): ReactNode {
  const { t } = useTranslation()
  const { ok, failed } = wizardItemDisplayState(outcome, null)
  const state = item.next ? t('orgSettings.on') : t('orgSettings.off')
  const text = item.kind === 'retention' ? t('welcome.featuresItemRetention', { state }) : t('welcome.featuresItemCache', { state })
  return (
    <li
      data-testid={`welcome-feature-pending-${item.kind}`}
      className="flex flex-wrap items-center gap-2 rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule)] px-3 py-2 text-sm"
    >
      <span
        aria-hidden="true"
        style={{ color: ok ? 'var(--astra-success)' : failed ? 'var(--astra-danger)' : 'var(--astra-text-muted)' }}
      >
        {ok ? '✓' : failed ? '✕' : '○'}
      </span>
      <span>{text}</span>
      {failed && (
        <span className="text-xs" role="alert" style={{ color: 'var(--astra-danger)' }} data-testid={`welcome-feature-failed-${item.kind}`}>
          {t('welcome.wizardItemFailed')}{outcome?.detail ? ` (${outcome.detail})` : ''}
        </span>
      )}
    </li>
  )
}

// Pending writes, their explicit outcomes and the saved confirmation. Only
// the read-back-backed claim decides what is stated: an empty list alone
// just means "nothing to change", never "saved" or "matches".
function ApplyArea({ model }: { model: FeatureModel }): ReactNode {
  const { t } = useTranslation()
  const todo = model.changes.filter(item => model.outcomes[featureItemKey(item)]?.ok !== true)
  const anyFailed = model.changes.some(item => model.outcomes[featureItemKey(item)]?.ok === false)
  const pending = model.changes.length > 0
  return (
    <div className="flex flex-col gap-2">
      {model.claim.match && (
        <p className="text-sm text-[color:var(--astra-text-muted)]" data-testid="welcome-feature-no-changes">{t('welcome.featuresNoChanges')}</p>
      )}
      {pending && (
        <ul className="flex flex-col gap-1" data-testid="welcome-feature-apply-list">
          {model.changes.map(item => (
            <PendingRow key={featureItemKey(item)} item={item} outcome={model.outcomes[featureItemKey(item)]} />
          ))}
        </ul>
      )}
      {pending && (
        <div>
          <button
            type="button"
            onClick={model.apply}
            disabled={model.applying || todo.length === 0}
            className="btn-primary min-h-[44px] w-fit"
            data-testid="welcome-feature-apply"
          >
            {model.applying ? t('welcome.wizardApplying') : t('welcome.featuresApply')}
          </button>
        </div>
      )}
      {anyFailed && (
        <StateNotice
          state="error"
          message={t('welcome.wizardApplyPartial')}
          action={{ label: t('common.retry'), onClick: model.apply }}
        />
      )}
      {model.conflict && !anyFailed && (
        <StateNotice state="warning" message={t('welcome.featuresConflict')} />
      )}
      {model.claim.saved && (
        <p className="flex items-center gap-2 text-sm" role="status" data-testid="welcome-feature-saved-ok">
          <span aria-hidden="true" style={{ color: 'var(--astra-success)' }}>✓</span>
          {t('welcome.featuresSaved')}
        </p>
      )}
    </div>
  )
}

// The saved state could not be read. Once a write of this scope went out,
// that is an unconfirmed result; before any write it denies nothing that
// was sent.
function UnreadNotice({ model }: { model: FeatureModel }): ReactNode {
  const { t } = useTranslation()
  return (
    <StateNotice
      state="error"
      message={t(model.afterWrite ? 'welcome.featuresConfirmFailed' : 'welcome.featuresLoadFailed')}
      action={{ label: t('common.retry'), onClick: model.reload }}
    />
  )
}

// Step 4 — the first-run feature choices. The saved state is always shown
// next to the boxes; the deployment note keeps an organization setting from
// reading as a runtime guarantee (the console cannot see the deployment's
// cache capability or logging profile).
function FeatureChoicesBody({ model, access }: { model: FeatureModel; access: FeatureAccess }): ReactNode {
  const { t } = useTranslation()
  const loading = model.status === 'loading'
  const readFailed = model.status === 'settled' && model.failedReads.length > 0
  const cacheModeOff = access.canCache && model.saved.cache?.cache_mode === 'off'
  return (
    <div className="flex flex-col gap-3">
      {readFailed && <UnreadNotice model={model} />}
      <dl className="grid gap-2 text-sm md:grid-cols-2" data-testid="welcome-feature-saved">
        <SavedLine kind="retention" label={t('welcome.featuresRetentionName')} word={savedWord(t, loading, retentionWord(t, model.saved.retention, access))} />
        <SavedLine kind="cache" label={t('welcome.featuresCacheName')} word={savedWord(t, loading, cacheWord(t, model.saved.cache, access))} />
      </dl>
      {featureFresh(model.saved) === true && (
        <p className="text-xs text-[color:var(--astra-text-muted)]" data-testid="welcome-feature-fresh-note">{t('welcome.featuresFreshNote')}</p>
      )}
      <FeatureBox
        kind="retention"
        label={t('welcome.featuresRetentionLabel')}
        hint={t('welcome.featuresRetentionHint')}
        checked={model.draft.retention === true}
        disabled={boxDisabled(model, access, 'retention')}
        reason={access.canRetain ? undefined : t('welcome.featuresNeedsOrgUpdate')}
        onChange={next => model.setChoice('retention', next)}
      />
      <FeatureBox
        kind="cache"
        label={t('welcome.featuresCacheLabel')}
        hint={t('welcome.featuresCacheHint')}
        checked={model.draft.cache === true}
        disabled={boxDisabled(model, access, 'cache')}
        reason={access.canCache ? undefined : t('welcome.featuresNeedsRoot')}
        onChange={next => model.setChoice('cache', next)}
      />
      {cacheModeOff && <p className="text-xs text-[color:var(--astra-text-muted)]">{t('welcome.featuresCacheModeOffNote')}</p>}
      <p className="text-xs text-[color:var(--astra-text-muted)]" data-testid="welcome-feature-deploy-note">{t('welcome.featuresDeploymentNote')}</p>
      <ApplyArea model={model} />
    </div>
  )
}

// The step over an existing model (the hook owner below and the browser
// harness share exactly this view). `revisit` drops the step number: a
// completed organization reopens the settings without the ordered flow.
export function FeatureChoicesStepView({ model, access, revisit = false }: {
  model: FeatureModel; access: FeatureAccess; revisit?: boolean
}): ReactNode {
  const { t } = useTranslation()
  return (
    <li className="card space-y-3 p-4" data-testid="welcome-step-features">
      <StepHeader
        testid="welcome-step-features-title"
        doneState={featureDone(model.draft, model.saved, access, model.changes, model.applying)}
        index={revisit ? null : 4}
        title={t('welcome.featuresStepTitle')}
      />
      <p className="text-sm text-[color:var(--astra-text-muted)]">{t('welcome.featuresStepDesc')}</p>
      {!access.canRetain && !access.canCache
        ? <StateNotice state="partial" message={t('welcome.featuresNoAccess')} />
        : <FeatureChoicesBody model={model} access={access} />}
    </li>
  )
}

export function FeatureChoicesStep({ org, access, revisit = false }: {
  org: string; access: FeatureAccess; revisit?: boolean
}): ReactNode {
  const model = useFeatureChoices(org, access)
  // Rights unknown yet: render nothing rather than flash a wrong-role note.
  if (!access.ready) return null
  return <FeatureChoicesStepView model={model} access={access} revisit={revisit} />
}
