import { useTranslation } from 'react-i18next'
import type { SpendEfficiency, SpendRate, UnitSpendRollup } from '../../api/currencies'
import { formatNumber, uiLocale } from '../../i18n/format'
import { formatUnitAmount } from '../../lib/unitSpend'

const key = 'budgets.unitsSpend.efficiency'

export function SpendEfficiencyDetails({ rollup }: { rollup: UnitSpendRollup }) {
  const { t } = useTranslation()
  const efficiency = rollup.efficiency
  if (!efficiency) return null
  return (
    <section aria-label={t(`${key}.title`)} className="text-sm">
      <h3 className="font-semibold">{t(`${key}.title`)}</h3>
      <p>{t(`${key}.population`, {
        covered: formatNumber(efficiency.numerator_covered_request_rows), total: formatNumber(rollup.requests),
        failed: formatNumber(efficiency.failed_request_rows), retried: formatNumber(efficiency.retried_request_rows),
      })}</p>
      <ul className="list-disc ps-4">
        <EfficiencyRate rate={efficiency.per_request} efficiency={efficiency} population={rollup.requests} />
        <EfficiencyRate rate={efficiency.per_1000_tokens} efficiency={efficiency} population={rollup.requests} />
        <EfficiencyRate rate={efficiency.per_successful_task} efficiency={efficiency} population={rollup.requests} />
      </ul>
      <p>{t(`${key}.taskUnavailable`)}</p>
    </section>
  )
}

function EfficiencyRate({ rate, efficiency, population }: { rate: SpendRate; efficiency: SpendEfficiency; population: number }) {
  const { t } = useTranslation()
  const unknown = t('budgets.unitsSpend.unknownAmount')
  return (
    <li>{t(`${key}.rate`, {
      amount: formatUnitAmount(rate.amount, uiLocale()) ?? unknown,
      unit: efficiency.numerator_unit,
      denominator: t(`${key}.${rate.denominator_definition}`),
      fidelity: t(`budgets.unitsSpend.fidelity_${rate.fidelity}`),
      count: rate.denominator_count === null ? unknown : formatNumber(rate.denominator_count),
      covered: formatNumber(rate.denominator_covered_request_rows), total: formatNumber(population),
    })}</li>
  )
}
