export type DecisionPreviewState<T> =
  | { status: 'loading' }
  | { status: 'failed' }
  | { status: 'ready'; rows: T[] }

export function createDecisionPreviewLoader<T>(fetchRows: () => Promise<T[]>, publish: (state: DecisionPreviewState<T>) => void) {
  let generation = 0
  return {
    load() {
      const current = ++generation
      publish({ status: 'loading' })
      void Promise.resolve().then(fetchRows).then(
        rows => { if (generation === current) publish({ status: 'ready', rows }) },
        () => { if (generation === current) publish({ status: 'failed' }) },
      )
    },
    dispose() { ++generation },
  }
}
