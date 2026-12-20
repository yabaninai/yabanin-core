export interface RequestFlight {
  signal: AbortSignal
  current: () => boolean
}

export function createRequestFlight(inScope: () => boolean = () => true) {
  let active: AbortController | undefined

  function cancel() {
    active?.abort()
    active = undefined
  }

  return {
    cancel,
    start(): RequestFlight | null {
      if (!inScope()) return null
      cancel()
      const controller = new AbortController()
      active = controller
      const { signal } = controller
      // Body parsing or a transport that ignores abort can still complete.
      return { signal, current: () => !signal.aborted && inScope() }
    },
  }
}
