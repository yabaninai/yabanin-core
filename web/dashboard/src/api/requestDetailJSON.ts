// Keep only capture values as wire text; parsing a JSON number first can round it.
const captures = new Set(['response', 'upstream_request', 'upstream_response'])
const tokens = /"(?:\\.|[^"\\])*"|[{}[\],:]|[^\s{}[\],:]+/g

type Capture = { start: number; end: number; text: string }
type Scan = { depth: number; key: string; start: number; raw: Map<string, Capture> }
const originalCaptures = new WeakMap<object, Map<string, Capture>>()

function recordValue(scan: Scan, text: string, value: string, at: number): void {
  if (scan.start < 0 || (value !== ',' && value !== '}')) return
  if (captures.has(scan.key)) scan.raw.set(scan.key, { start: scan.start, end: at, text: text.slice(scan.start, at).trim() })
  scan.start = -1
}

function recordToken(scan: Scan, text: string, value: string, at: number): void {
  if (scan.depth === 1) {
    recordValue(scan, text, value, at)
    if (scan.start < 0 && value.startsWith('"')) scan.key = JSON.parse(value) as string
    if (value === ':') scan.start = at + 1
  }
  if (value === '{' || value === '[') scan.depth++
  if (value === '}' || value === ']') scan.depth--
}

function captureValues(text: string): Map<string, Capture> {
  const scan: Scan = { depth: 0, key: '', start: -1, raw: new Map() }
  for (const token of text.matchAll(tokens)) {
    recordToken(scan, text, token[0], token.index)
  }
  return scan.raw
}

export function parseDetailJSON(text: string): unknown {
  let row: unknown
  try { row = JSON.parse(text) } catch { throw new SyntaxError('invalid request detail JSON') }
  if (!row || typeof row !== 'object' || Array.isArray(row)) return row
  const fields = row as Record<string, unknown>
  const raw = captureValues(text)
  originalCaptures.set(row, raw)
  for (const [name, value] of raw) {
    if (fields[name] !== null && typeof fields[name] !== 'string') fields[name] = value.text
  }
  return row
}

export function detailRecordJSON(row: unknown): string | undefined {
  const text = JSON.stringify(row, null, 2)
  if (!text || !row || typeof row !== 'object') return text
  const original = originalCaptures.get(row)
  if (!original) return text
  const replacements = [...captureValues(text)].filter(([name]) => original.has(name))
  let result = text
  for (const [name, value] of replacements.reverse()) {
    result = result.slice(0, value.start) + ' ' + original.get(name)!.text + result.slice(value.end)
  }
  return result
}
