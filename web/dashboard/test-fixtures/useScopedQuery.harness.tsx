// Real-Chromium harness for useScopedQuery.test.ts: the real hook driven
// across an IN-PLACE org switch (the prop changes, the instance stays).
// A held read ignores its abort signal on purpose (worse than a real
// network), so the client alone has to discard it.

import { createElement, useCallback } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { useScopedQuery } from '../src/hooks/useScopedQuery.ts'
import { fetchJSON } from '../src/api/http.ts'

type Load = (opts?: { refresh?: boolean }) => void
type Call = { url: string; method: string }

interface Probe {
  org: string
  data: string | null
  loading: boolean
  error: string
  load: Load
}

interface State {
  calls: Array<Call & { signal: AbortSignal | null | undefined }>
  gates: Record<string, Promise<void> | undefined>
  releases: Record<string, (() => void) | undefined>
}

const g = globalThis as unknown as Record<string, unknown>
const s: State = { calls: [], gates: {}, releases: {} }

globalThis.fetch = async (url: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
  const parsed = new URL(String(url), 'http://harness')
  const org = parsed.searchParams.get('org_id') ?? ''
  s.calls.push({ url: parsed.pathname + parsed.search, method: init?.method ?? 'GET', signal: init?.signal })
  await s.gates[org]
  return new Response(JSON.stringify({ org }), { status: 200, headers: { 'Content-Type': 'application/json' } })
}

function Probe({ org }: { org: string }) {
  const fetcher = useCallback(async (signal: AbortSignal): Promise<string> => {
    const result = await fetchJSON<{ org: string }>(`/probe?org_id=${encodeURIComponent(org)}`, { signal })
    return result.org
  }, [org])
  const query = useScopedQuery<string>({ key: `probe|${org}`, org, fetcher })
  g.__probe = { org, data: query.data, loading: query.loading, error: query.error, load: query.load }
  return null
}

// ── Mount and controls (the test reaches them through globalThis) ─────────

let org = ''
let root: Root | null = null
// A `load` closure the test captured earlier, kept across re-renders.
let captured: Load | null = null

function render(): void {
  root?.render(createElement(Probe, { org }))
}

g.__start = (first: string): void => {
  org = first
  root = createRoot(document.getElementById('root') as HTMLElement)
  render()
}

g.__switch = (next: string): void => {
  org = next
  render()
}

g.__unmount = (): void => {
  root?.unmount()
  root = null
}

g.__capture = (): void => {
  captured = (g.__probe as Probe).load
}

g.__refreshCaptured = (): void => {
  captured?.({ refresh: true })
}

g.__refresh = (): void => {
  (g.__probe as Probe).load({ refresh: true })
}

const snapshot = (): Omit<Probe, 'load'> => {
  const { org: current, data, loading, error } = g.__probe as Probe
  return { org: current, data, loading, error }
}

g.__probeSnapshot = (): Omit<Probe, 'load'> => snapshot()

g.__hold = (key: string): void => {
  s.gates[key] = new Promise<void>(resolve => { s.releases[key] = resolve })
}

g.__release = (key: string): void => {
  const release = s.releases[key]
  delete s.releases[key]
  delete s.gates[key]
  release?.()
}

const urls = (): string[] => s.calls.map(call => call.url)

g.__calls = (): string[] => urls()

g.__aborted = (): string[] => s.calls.filter(call => call.signal?.aborted === true).map(call => call.url)
