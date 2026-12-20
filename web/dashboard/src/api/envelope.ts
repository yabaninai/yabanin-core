// Fail-closed response envelopes. The transport returns parsed JSON without
// a type; a 2xx body only becomes data once it matches the envelope the
// endpoint documents. Anything else — a proxy page, a partial deploy, a
// drifted field — rejects here, so a screen shows its failure state instead
// of crashing on a missing field or rendering a wrong shape as "no data".

export class EnvelopeError extends Error {
  /** Where the envelope diverged, e.g. `routing/actual.edges[0].requests`. */
  readonly path: string

  constructor(path: string, expected: string, got: string) {
    super(`Unexpected API response at ${path}: expected ${expected}, got ${got}`)
    this.name = 'EnvelopeError'
    this.path = path
  }
}

/**
 * Wire kinds as the Go handlers encode them. `count` is a non-negative
 * integer aggregate, `integer` a signed one (a rule priority), `ratio` a
 * finite fraction within 0..1, `number` a finite float with no range (a
 * latency percentile) and `timestamp` a real RFC3339 UTC instant.
 * The optional kinds accept an omitted field (Go `omitempty`).
 * Nullable kinds accept a null pointer; `nullable-string` also accepts omission.
 */
export type Primitive =
  | 'string'
  | 'boolean'
  | 'count'
  | 'integer'
  | 'ratio'
  | 'number'
  | 'timestamp'
  | 'optional-instant'
  | 'optional-string'
  | 'nullable-string'
  | 'string-or-null'
  | 'count-or-null'
  | 'number-or-null'
  | 'ratio-or-null'

/** `[item]` is an array of `item`; an object lists its required fields. */
export type Schema = Primitive | readonly [Schema] | { readonly [field: string]: Schema }

type PrimitiveOf = {
  string: string
  boolean: boolean
  count: number
  integer: number
  ratio: number
  number: number
  timestamp: string
  'optional-instant': string | undefined
  'optional-string': string | undefined
  'nullable-string': string | null | undefined
  'string-or-null': string | null
  'count-or-null': number | null
  'number-or-null': number | null
  'ratio-or-null': number | null
}

/** The TypeScript shape a schema proves: this is what `parseEnvelope` returns. */
export type ShapeOf<S> = S extends Primitive ? PrimitiveOf[S]
  : S extends readonly [infer Item] ? Item extends Schema ? ShapeOf<Item>[] : never
  : S extends object ? { [F in keyof S]: S[F] extends Schema ? ShapeOf<S[F]> : never }
  : never

function described(value: unknown): string {
  if (value === undefined) return 'missing'
  if (value === null) return 'null'
  if (Array.isArray(value)) return 'array'
  return typeof value
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isTuple(schema: Schema): schema is readonly [Schema] {
  return Array.isArray(schema)
}

const isString = (value: unknown): value is string => typeof value === 'string'
const isBoolean = (value: unknown): value is boolean => typeof value === 'boolean'

// JSON `1e400` decodes to Infinity, which is why every numeric kind demands a finite value.
function isCount(value: unknown): boolean {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

function isInteger(value: unknown): boolean {
  return typeof value === 'number' && Number.isSafeInteger(value)
}

function isRatio(value: unknown): boolean {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= 1
}

// An interpolated percentile (p50_ms, p95_ms): fractional or whole, with no range to hold it to.
function isFiniteNumber(value: unknown): boolean {
  return typeof value === 'number' && Number.isFinite(value)
}

const RFC3339_UTC = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/

/**
 * RFC3339 in UTC — the form Go emits for these fields. The round trip
 * rejects an impossible date: `Date` rolls February 30 over to March
 * instead of failing, and bare numbers or `2026-11-30` do not match.
 */
function isTimestamp(value: unknown): boolean {
  if (!isString(value) || !RFC3339_UTC.test(value)) return false
  const ms = Date.parse(value)
  return Number.isFinite(ms) && new Date(ms).toISOString().startsWith(value.slice(0, 19))
}

function isInstant(value: unknown): boolean {
  if (!isString(value)) return false
  const match = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.\d{1,9})?(Z|[+-]\d{2}:\d{2})$/.exec(value)
  if (!match || !isTimestamp(`${match[1]}Z`)) return false
  const zone = match[2]!
  return zone === 'Z' || (Number(zone.slice(1, 3)) < 24 && Number(zone.slice(4, 6)) < 60)
}

const isKind: Record<Primitive, (value: unknown) => boolean> = {
  string: isString,
  boolean: isBoolean,
  count: isCount,
  integer: isInteger,
  ratio: isRatio,
  number: isFiniteNumber,
  timestamp: isTimestamp,
  'optional-instant': value => value === undefined || isInstant(value),
  'optional-string': value => value === undefined || isString(value),
  'nullable-string': value => value === undefined || value === null || isString(value),
  'string-or-null': value => value === null || isString(value),
  'count-or-null': value => value === null || isCount(value),
  'number-or-null': value => value === null || isFiniteNumber(value),
  'ratio-or-null': value => value === null || isRatio(value),
}

function checkPrimitive(kind: Primitive, value: unknown, path: string): void {
  if (!isKind[kind](value)) throw new EnvelopeError(path, kind, described(value))
}

function checkArray(schema: readonly [Schema], value: unknown, path: string): void {
  if (!Array.isArray(value)) throw new EnvelopeError(path, 'array', described(value))
  value.forEach((item, index) => check(schema[0], item, `${path}[${index}]`))
}

// A field the body leaves out reads as `undefined`, which no required type accepts —
// so every required schema field must be present; unlisted fields pass through.
function checkObject(schema: { readonly [field: string]: Schema }, value: unknown, path: string): void {
  if (!isRecord(value)) throw new EnvelopeError(path, 'object', described(value))
  for (const [field, shape] of Object.entries(schema)) check(shape, value[field], `${path}.${field}`)
}

function check(schema: Schema, value: unknown, path: string): void {
  if (typeof schema === 'string') checkPrimitive(schema, value, path)
  else if (isTuple(schema)) checkArray(schema, value, path)
  else checkObject(schema, value, path)
}

/** Every required schema field must be present with its wire kind; optional kinds also accept absence; unlisted fields pass through. */
export function parseEnvelope<S extends Schema>(schema: S, value: unknown, path: string): ShapeOf<S> {
  check(schema, value, path)
  return value as ShapeOf<S>
}
