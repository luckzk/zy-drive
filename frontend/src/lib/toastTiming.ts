// SPDX-License-Identifier: MIT
// toastTiming — pure auto-dismiss rules for Toasts.tsx, split
// out so node:test can cover them without rendering React.
// Only an 'ok' toast counts down. 'error' stays until closed
// (failure reason must remain readable); 'loading' stays until
// its operation updates it in place to ok/error — hovering a
// loading toast must never start a countdown that dismisses
// it while the download is still running (v0.73.23 audit fix).
export type ToastToneLike = 'ok' | 'error' | 'loading' | undefined

export function toastAutoDismisses(tone: ToastToneLike): boolean {
  return tone !== 'error' && tone !== 'loading'
}

/** Hover pause/resume only applies to countdown toasts. */
export function toastHoverPauses(tone: ToastToneLike): boolean {
  return toastAutoDismisses(tone)
}
