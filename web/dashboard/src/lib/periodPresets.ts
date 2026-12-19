export type PeriodPreset = '24h' | '7d' | '30d' | '90d' | 'custom'

export const PERIOD_PRESETS: Array<Exclude<PeriodPreset, 'custom'>> = ['24h', '7d', '30d', '90d']

export function isPeriodPreset(v: string | null | undefined): v is Exclude<PeriodPreset, 'custom'> {
  return !!v && (PERIOD_PRESETS as readonly string[]).includes(v)
}

const PRESET_SPAN_MS: Record<Exclude<PeriodPreset, 'custom'>, number> = {
  '24h': 86_400_000,
  '7d': 7 * 86_400_000,
  '30d': 30 * 86_400_000,
  '90d': 90 * 86_400_000,
}

export function presetRange(preset: Exclude<PeriodPreset, 'custom'>, now: Date): { from: string; to: string } {
  return {
    from: new Date(now.getTime() - PRESET_SPAN_MS[preset]).toISOString().replace(/\.\d{3}Z$/, 'Z'),
    to: now.toISOString().replace(/\.\d{3}Z$/, 'Z'),
  }
}

// The tolerance absorbs second-level rounding in date inputs.
export function presetFromRange(from: string, to: string, toleranceMs = 90_000): PeriodPreset {
  const span = Date.parse(to) - Date.parse(from)
  if (!Number.isFinite(span) || span <= 0) return 'custom'
  for (const p of PERIOD_PRESETS) {
    if (Math.abs(span - PRESET_SPAN_MS[p]) <= toleranceMs) return p
  }
  return 'custom'
}
