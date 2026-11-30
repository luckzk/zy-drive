// SPDX-License-Identifier: MIT
// latestFetch — generation guard for overlapping async fetches.
//
// App.tsx loadMounts() is called from the startup effect, the 2s
// mountsLoading poll, and every manual refresh (retry button,
// add/remove mount, Settings onMountsChanged). Two calls in flight
// can resolve out of order, and a stale (smaller, older) snapshot
// would then overwrite the fresh list — the sidebar shows fewer
// mounts than the backend has, until the next manual refresh.
// The guard drops every outcome except the latest call's, so the
// UI can only ever move forward. (FileBrowser's loadQuiet keeps
// its own epoch ref for the same reason; this is the shared shape.)
export function createLatestFetcher<T>(
  fetch: () => Promise<T>,
  apply: (value: T) => void,
  onError?: (err: unknown) => void,
): () => Promise<boolean> {
  let seq = 0
  return async () => {
    const mine = ++seq
    try {
      const value = await fetch()
      if (mine !== seq) return false
      apply(value)
      return true
    } catch (err) {
      if (mine !== seq) return false
      onError?.(err)
      return false
    }
  }
}
