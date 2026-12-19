import type { RefModelEntry } from '../api/currencies'
import { ApiError } from '../api/transport.ts'

export function tokenRateState(rates: RefModelEntry['rates']): 'known' | 'free' | 'unknown' {
  const input = rates?.find(rate => rate.axis === 'input')?.amount
  const output = rates?.find(rate => rate.axis === 'output')?.amount
  if (!isRateAmount(input) || !isRateAmount(output)) return 'unknown'
  return input === 0 && output === 0 ? 'free' : 'known'
}

function isRateAmount(amount: unknown): amount is number {
  return typeof amount === 'number' && Number.isFinite(amount) && amount >= 0
}

export type RatesCatalogFailure =
  | { kind: 'unavailable' }
  | { kind: 'session' }
  | { kind: 'failed'; message?: string }

export function ratesCatalogFailure(error: unknown): RatesCatalogFailure {
  if (!(error instanceof ApiError)) return { kind: 'failed' }
  if (error.status === 501) return { kind: 'unavailable' }
  if (error.status === 401 || error.status === 403) return { kind: 'session' }
  return { kind: 'failed', message: error.message }
}
