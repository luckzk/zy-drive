// Bottleneck verdict for the run panel's split-rate line
// (v0.73.3): which end is slow, from the recent download /
// upload rates and the backlog between them.
//
// The spool path breaks the naive rate comparison: a rerun
// reusing a complete spool (or the tail of a run, downloads
// done) has downloadBps = 0 while upload works through a
// large backlog — that is the TARGET end digesting the
// backlog, not a source bottleneck, however fast upload
// looks next to zero. Likewise the spool-download phase
// before any upload has happened (uploadBytes = 0) gets no
// verdict yet: upload has not started, it is not slow.

export interface BottleneckInput {
  running: boolean
  paused: boolean
  phase?: string
  hasSplit: boolean
  downBps: number
  upBps: number
  backlog: number
  uploadBytes: number
}

const BACKLOG_MIN = 1024 * 1024
const SLOW = 512 * 1024

export function bottleneckLabel(p: BottleneckInput): string {
  if (!p.hasSplit || !p.running || p.paused || p.phase !== 'transferring') return ''
  const { downBps: down, upBps: up, backlog } = p
  // Backlog waiting on upload: download outrunning upload, or
  // download already done (spool reuse / tail) while upload
  // digests what is left. Needs some upload to have happened,
  // else this is just the spool-download phase.
  if (backlog > BACKLOG_MIN && p.uploadBytes > 0 && (down > up * 1.5 || down === 0 || up < SLOW)) {
    return '目标端瓶颈：积压在等上传'
  }
  if (backlog > BACKLOG_MIN && p.uploadBytes === 0) return ''
  // Upload starved by download: faster than download with
  // nothing queued. down === 0 is the spool case above, not
  // a source verdict.
  if (down > 0 && up > down * 1.5 && backlog <= BACKLOG_MIN) {
    return '源端瓶颈：上传在等下载'
  }
  if (down < SLOW && up < SLOW) return '两端都慢（或网络受限）'
  return '两端均衡'
}
