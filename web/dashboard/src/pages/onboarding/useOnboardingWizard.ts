import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { applyToolPolicyPreset, listToolPolicies, listToolPolicyPresets, type ToolPolicyPreset } from '../../api/toolPolicy'
import { createPolicyPack, getOrgResidency, listPolicyPacks, updateOrgResidency } from '../../api/orgSettings'
import { ApiError } from '../../api/transport'
import type { ResidencyRegion } from '../../lib/orgSettings'
import {
  DEFAULT_WIZARD_SELECTION, REGION_PACK_IDS, wizardAppliedPackRegions, wizardPlan, wizardPlanDone,
  wizardPackState, wizardPlanItemKey, wizardPresetFromRegion,
  type WizardApplyOutcome, type WizardPlanItem, type WizardResidencyPreset, type WizardSelection, type WizardSignals,
} from '../../lib/onboarding'

type Translate = ReturnType<typeof useTranslation>['t']

// The honest per-item failure classification: which write failed and the
// server's status class (never a silent skip; never success). A network
// failure is classified as such.
export function errorStatusClass(err: unknown): string {
  return typeof err === 'object' && err !== null && 'status' in err
    ? String((err as { status?: unknown }).status)
    : 'network'
}

async function saveWizardPack(org: string, region: ResidencyRegion, t: Translate, signal: AbortSignal): Promise<WizardApplyOutcome> {
  const read = async () => wizardPackState(await listPolicyPacks(org, { signal }), org, region)
  const existing = { ok: true, detail: t('welcome.wizardPackKept') }
  const conflict = { ok: false, detail: t('welcome.wizardPackConflict') }
  const state = await read()
  if (state === 'matching') return existing
  if (state === 'conflict') return conflict
  try {
    const saved = await createPolicyPack(org, region, { pack_id: REGION_PACK_IDS[region], config: {} }, { signal })
    return wizardPackState([saved], org, region) === 'matching' ? { ok: true } : conflict
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 412) throw error
    return await read() === 'matching' ? existing : conflict
  }
}

async function applyOneWizardItem(org: string, item: WizardPlanItem, t: Translate, signal: AbortSignal): Promise<WizardApplyOutcome> {
  if (item.kind === 'residency') {
    await updateOrgResidency(org, item.id, { signal })
    return { ok: true }
  }
  if (item.kind === 'pack') return saveWizardPack(org, item.id, t, signal)
  const res = await applyToolPolicyPreset(org, item.id, { signal })
  return {
    ok: true,
    detail: t('welcome.wizardAppliedCounts', { created: res.created, skipped: res.skipped_existing }),
  }
}

export function useOnboardingWizard(org: string, isRoot: boolean): {
  wizard: WizardSelection
  setWizard: (updater: (w: WizardSelection) => WizardSelection) => void
  onResidencyChange: (v: WizardResidencyPreset) => void
  wizardSignals: WizardSignals
  presets: ToolPolicyPreset[] | null
  applyOutcomes: Record<string, WizardApplyOutcome>
  applyingWizard: boolean
  wizardPlanItems: WizardPlanItem[]
  reviewDone: boolean | null
  profilesDone: boolean | null
  presetHint: (id: 'network-readonly' | 'network-off' | 'internal-only') => string
  applyWizardPlan: () => void
} {
  const { t } = useTranslation()
  const [wizard, setWizardState] = useState<WizardSelection>(DEFAULT_WIZARD_SELECTION)
  const [wizardSignals, setWizardSignals] = useState<WizardSignals>({ residencyRegion: null, toolPolicyCount: null, packRegions: null })
  const [presets, setPresets] = useState<ToolPolicyPreset[] | null>(null)
  const [applyOutcomes, setApplyOutcomes] = useState<Record<string, WizardApplyOutcome>>({})
  const [applyingWizard, setApplyingWizard] = useState(false)
  // Residency radio follows the live region until the operator touches it
  // (re-open resumes to the derived state, not a stale local choice).
  const wizardTouchedResidency = useRef(false)
  const running = useRef<AbortController | null>(null)
  useEffect(() => () => running.current?.abort(), [org, isRoot])

  const setWizard = useCallback((updater: (w: WizardSelection) => WizardSelection) => setWizardState(updater), [])
  const onResidencyChange = useCallback((v: WizardResidencyPreset) => {
    wizardTouchedResidency.current = true
    setWizardState(w => ({ ...w, residency: v }))
  }, [])

  // A matching residency region does not prove that the policy pack was applied.
  const refreshWizardSignals = useCallback(async (orgId: string) => {
    const [residency, policies, packs] = await Promise.allSettled([
      getOrgResidency(orgId),
      listToolPolicies(orgId),
      listPolicyPacks(orgId),
    ])
    setWizardSignals({
      residencyRegion: residency.status === 'fulfilled' && residency.value?.org_id === orgId ? residency.value.residency_region : null,
      toolPolicyCount: policies.status === 'fulfilled' ? policies.value.length : null,
      packRegions: packs.status === 'fulfilled' ? wizardAppliedPackRegions(packs.value, orgId) : null,
    })
  }, [])

  useEffect(() => {
    if (!org || !isRoot) return
    let cancelled = false
    setWizardSignals({ residencyRegion: null, toolPolicyCount: null, packRegions: null })
    setPresets(null)
    setApplyOutcomes({})
    wizardTouchedResidency.current = false
    void (async () => {
      const [residency, presetList, policies, packs] = await Promise.allSettled([
        getOrgResidency(org),
        listToolPolicyPresets(org),
        listToolPolicies(org),
        listPolicyPacks(org),
      ])
      if (cancelled) return
      setWizardSignals({
        residencyRegion: residency.status === 'fulfilled' && residency.value?.org_id === org ? residency.value.residency_region : null,
        toolPolicyCount: policies.status === 'fulfilled' ? policies.value.length : null,
        packRegions: packs.status === 'fulfilled' ? wizardAppliedPackRegions(packs.value, org) : null,
      })
      if (presetList.status === 'fulfilled') setPresets(presetList.value)
    })()
    return () => { cancelled = true }
  }, [org, isRoot])

  // Sync the privacy radio to the live region once per org (before touch).
  useEffect(() => {
    if (wizardTouchedResidency.current) return
    if (wizardSignals.residencyRegion === null) return
    setWizardState(w => ({ ...w, residency: wizardPresetFromRegion(wizardSignals.residencyRegion as string) }))
  }, [wizardSignals.residencyRegion])

  const wizardPlanItems = wizardPlan(wizard)
  const reviewDone = wizardPlanDone(wizardPlanItems, wizardSignals)

  // Security radio hints: the server preset description when the presets
  // endpoint answered, the short local fallback otherwise (the ids are the
  // server's; only the fallback prose is ours).
  const presetHint = useCallback((id: 'network-readonly' | 'network-off' | 'internal-only'): string => {
    const fromServer = (presets ?? []).find(p => p.ID === id)?.Description
    if (fromServer) return fromServer
    return id === 'network-readonly' ? t('welcome.wizardSecurityReadonlyHint')
      : id === 'network-off' ? t('welcome.wizardSecurityOffHint')
      : t('welcome.wizardSecurityInternalHint')
  }, [presets, t])

  const profilesDone = (() => {
    if (wizardSignals.residencyRegion === null) return null
    const residencyMatches = wizardSignals.residencyRegion === (wizard.residency === 'none' ? '' : wizard.residency)
    if (wizard.security === 'open') return residencyMatches
    if (wizardSignals.toolPolicyCount === null) return null
    return residencyMatches && wizardSignals.toolPolicyCount > 0
  })()

  // A failed item leaves earlier results visible. Only the refreshed live checks can mark setup complete.
  const applyWizardPlan = useCallback(() => {
    if (!org || !isRoot || running.current) return
    const request = new AbortController()
    running.current = request
    setApplyingWizard(true)
    void (async () => {
      const next = { ...applyOutcomes }
      for (const item of wizardPlan(wizard)) {
        const key = wizardPlanItemKey(item)
        if (next[key]?.ok) continue
        try {
          next[key] = await applyOneWizardItem(org, item, t, request.signal)
        } catch (err) {
          const status = errorStatusClass(err)
          next[key] = { ok: false, detail: status }
        }
        if (request.signal.aborted) return
        setApplyOutcomes({ ...next })
      }
      running.current = null
      setApplyingWizard(false)
      void refreshWizardSignals(org)
    })()
  }, [org, isRoot, wizard, applyOutcomes, refreshWizardSignals, t])

  return {
    wizard, setWizard, onResidencyChange, wizardSignals, presets, applyOutcomes, applyingWizard,
    wizardPlanItems, reviewDone, profilesDone, presetHint, applyWizardPlan,
  }
}
