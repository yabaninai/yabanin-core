import { createRequestFlight } from '../lib/requestFlight.ts'

export type DecisionPreviewState<T> =
  | { status: 'loading' }
  | { status: 'failed' }
  | { status: 'ready'; rows: T[] }

export function createDecisionPreviewLoader<T>(fetchRows: (signal: AbortSignal) => Promise<T[]>,
  publish: (state: DecisionPreviewState<T>) => void, inScope?: () => boolean) {
  const flight = createRequestFlight(inScope)
  return {
    load() {
      const read = flight.start()
      if (!read) return
      publish({ status: 'loading' })
      void Promise.resolve().then(() => {
        read.signal.throwIfAborted()
        return fetchRows(read.signal)
      }).then(
        rows => { if (read.current()) publish({ status: 'ready', rows }) },
        () => { if (read.current()) publish({ status: 'failed' }) },
      )
    },
    dispose: flight.cancel,
  }
}
