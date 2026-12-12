// A stored sample, shown as the fact it is: text (a truncated sample can be
// plain text), or any JSON value — a scalar included — as its JSON text.
// Absent and null are "nothing was captured"; strings are verbatim.
export function requestBodyText(body: unknown): string | undefined {
  if (body == null) return undefined
  return typeof body === 'string' ? body : JSON.stringify(body, null, 2)
}
