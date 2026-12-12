export function costReportForScope<T>(input: {
  key: string
  appliedKey: string | null
  errorKey: string | null
  report: T | null
  error: string
  enabled: boolean
}): { report: T | null; error: string } {
  if (!input.enabled) return { report: null, error: '' }
  return {
    report: input.appliedKey === input.key ? input.report : null,
    error: input.errorKey === input.key ? input.error : '',
  }
}
