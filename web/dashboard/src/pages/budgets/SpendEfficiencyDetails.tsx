import { useTranslation } from 'react-i18next'
import type { SpendRate, UnitSpendRollup } from '../../api/currencies'
import { formatNumber, uiLocale } from '../../i18n/format'
import { formatUnitAmount } from '../../lib/unitSpend'

export function SpendEfficiencyDetails({ rollup }: { rollup: UnitSpendRollup }) {
  const { t } = useTranslation()
  const efficiency = rollup.efficiency
  if (!efficiency) return null
  return (
    <section aria-label={t('budgets.unitsSpend.efficiency.title')} className="text-sm">
      <h3 className="font-semibold">{t('budgets.unitsSpend.efficiency.title')}</h3>
      <p>{t('budgets.unitsSpend.efficiency.population', {
        covered: formatNumber(efficiency.numerator_covered_request_rows), total: formatNumber(rollup.requests),
        failed: formatNumber(efficiency.failed_request_rows), retried: formatNumber(efficiency.retried_request_rows),
      })}</p>
      <ul className="list-disc ps-4">
        <EfficiencyRate rate={efficiency.per_request} unit={efficiency.numerator_unit} population={rollup.requests}
          denominator={t('budgets.unitsSpend.efficiency.request_log_rows')} />
        <EfficiencyRate rate={efficiency.per_1000_tokens} unit={efficiency.numerator_unit} population={rollup.requests}
          denominator={t('budgets.unitsSpend.efficiency.input_plus_output_tokens')} />
        <EfficiencyRate rate={efficiency.per_successful_task} unit={efficiency.numerator_unit} population={rollup.requests}
          denominator={t('budgets.unitsSpend.efficiency.successful_tasks')} />
      </ul>
      <p>{t('budgets.unitsSpend.efficiency.taskUnavailable')}</p>
    </section>
  )
}

function EfficiencyRate({ rate, unit, population, denominator }: { rate: SpendRate; unit: string; population: number; denominator: string }) {
  const { t } = useTranslation()
  const unknown = t('budgets.unitsSpend.unknownAmount')
  const fidelity = {
    exact: t('budgets.unitsSpend.fidelity_exact'),
    estimated: t('budgets.unitsSpend.fidelity_estimated'),
    unknown: t('budgets.unitsSpend.fidelity_unknown'),
  }
  return (
    <li>{t('budgets.unitsSpend.efficiency.rate', {
      amount: formatUnitAmount(rate.amount, uiLocale()) ?? unknown,
      unit,
      denominator,
      fidelity: fidelity[rate.fidelity],
      count: rate.denominator_count === null ? unknown : formatNumber(rate.denominator_count),
      covered: formatNumber(rate.denominator_covered_request_rows), total: formatNumber(population),
    })}</li>
  )
}
