// Provenance for page-hash writes: an in-app writer (navigate/replace/
// scope commit) announces the hash it is about to install, so a later
// render can tell that URL from one arrived by traversal (Back/Forward,
// a pasted link, or a hand edit). Traversal-arrived selections keep
// deep-link rights; carried ones stay subject to missing-selection
// cleanup. The announcement holds a single entry, so an unannounced
// write (e.g. the browser moving history) expires it.

let announced: string | null = null

/** Record the hash an in-app writer installs; call immediately before the write. */
export function announceHashWrite(hash: string): void {
  announced = hash
}

/** True when `hash` matches the pending announcement (i.e. this app wrote it). */
export function currentHashIsAppWrite(hash: string): boolean {
  if (announced === null) return false
  if (announced !== hash) {
    // History moved since the last write, so the announcement is stale.
    announced = null
    return false
  }
  return true
}
