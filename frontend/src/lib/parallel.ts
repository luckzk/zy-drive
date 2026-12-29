// SPDX-License-Identifier: MIT
// Bounded fan-out for request batches (2026-12-29 user:
// 能并行就并行，不要都是串行）. Independent requests run
// bounded-parallel; results keep input order; one item's
// failure stays that item's failure (settled shape, like
// Promise.allSettled but capped).

export type Settled<T> =
  | { status: 'fulfilled'; value: T }
  | { status: 'rejected'; reason: unknown }

/**
 * mapLimit runs fn over items with at most `limit` in
 * flight and resolves with settled results in input order.
 * It never rejects: partial failure is data, not control
 * flow, so a batch UI can report exactly what failed.
 */
export async function mapLimit<T, R>(
  items: readonly T[],
  limit: number,
  fn: (item: T, index: number) => Promise<R>,
): Promise<Settled<R>[]> {
  const out: Settled<R>[] = new Array(items.length)
  let next = 0
  const workers = Math.max(1, Math.min(limit, items.length || 1))
  async function worker() {
    for (;;) {
      const i = next++
      if (i >= items.length) return
      try {
        out[i] = { status: 'fulfilled', value: await fn(items[i], i) }
      } catch (reason) {
        out[i] = { status: 'rejected', reason }
      }
    }
  }
  await Promise.all(Array.from({ length: workers }, worker))
  return out
}
