// SPDX-License-Identifier: MIT
// friendlyError — backend/Bind error -> plain language. Split
// out of api/client.ts so the wording rules are unit-testable
// without the shell bridge (frontend/tests/friendlyError.test.mjs).
// api/client re-exports these names; callers keep importing
// from there.

/** friendlyError turns a backend/Bind error into plain language.
    When no human wording applies it falls back to the raw message
    (existing call sites rely on that); callers that must never
    paste a raw engine error on screen use friendlyErrorOrNull
    instead and show a generic line + a details toggle. */
export function friendlyError(e: unknown): string {
  const translated = friendlyErrorOrNull(e)
  if (translated !== null) return translated
  const raw = e instanceof Error ? e.message : String(e)
  // Internal mount IDs (mnt-…) must never reach the screen,
  // even if a backend sentence slips one through.
  const stripped = raw.replace(/^(app|cache|sync|transfer|storage):\s*/g, '').replace(/mnt-[0-9a-f]+/gi, '这个网盘')
  return stripped || '操作失败，请重试。'
}

// friendlyErrorOrNull is friendlyError without the raw fallback:
// null means "no human translation applies" — the caller shows a
// generic line ("同步失败。" / "传输失败。") and keeps the raw
// error behind a "查看原始错误" toggle or in the console log,
// never pasted verbatim on screen (v0.52.0: run.error /
// transfer error). The prefix strip runs first so a wrapped
// human sentence ("sync: 授权已过期…") still matches.
export function friendlyErrorOrNull(e: unknown): string | null {
  const msg = e instanceof Error ? e.message : String(e)
  // Strip stacked internal prefixes ("app: sync: …"), not just one.
  let m = msg
  while (/^(app|cache|sync|transfer|storage):\s*/.test(m)) {
    m = m.replace(/^(app|cache|sync|transfer|storage):\s*/, '')
  }
  // One-click push (and the other agentapi calls) wrap the Agent's
  // own reply inside the error string, e.g.
  // `agentapi: POST /api/bundles: status 400: {"error":"..."}` —
  // the inner {"error": ...} is already plain language from the
  // Agent, so show it, never the JSON shell or the status code.
  // The Agent's auth middleware answers 401 with exactly
  // "unauthorized": that is a wrong Agent API token, not an
  // expired cloud OAuth session, so it gets its own wording
  // (the generic 401 branch below would mislabel it).
  const inner = extractAgentError(m)
  if (inner !== null) {
    if (inner === 'unauthorized') return 'Agent 令牌不对：检查设置 → Agent 里的 API Token 是否与服务器上 ZY_DRIVE_AGENT_TOKEN 一致。'
    return inner
  }
  // Two different failures used to share one sentence: (1) no
  // desktop backend at all (plain browser / dev shell — the
  // shell bridge is absent), (2) a request to a live backend
  // that was interrupted or timed out mid-flight (WKWebView
  // "Load failed" after ~1 minute — the old synchronous
  // open-with download hit exactly this and was misreported
  // as "not connected"). They need different words: (1) is a
  // wrong-window problem, (2) is a retry problem.
  if (/桌面壳桥未注入|runtime not found/i.test(msg)) {
    return '未能连接到桌面后端。请在 ZyDrive 桌面窗口中打开，不要用浏览器直接访问。'
  }
  if (/Failed to fetch|NetworkError|Load failed/i.test(msg)) {
    return '请求中断了：桌面后端可能正忙或操作超时，请重试一次。'
  }
  // Backend already-humanized Agent token errors (v0.72.71):
  // "Agent「x」拒绝了请求：令牌不对，去设置里核对" is a complete
  // sentence — never let the generic 401 branch below relabel
  // it as an expired cloud-drive OAuth session.
  if (/令牌不对/.test(m)) return m
  // Backend already-translated human sentences (humanCloudError
  // and friends: 「上传失败：对方限流了…」「下载失败：授权已过期
  // 或无效…」「网盘空间已满…」) pass through as-is. The branches
  // below only recognise the English raw signals, so these used
  // to fall to null and the transfer row showed bare「失败」
  // (2026-12-30 audit). Whitelist of known human phrases only,
  // and only when no raw-error markers ride along (status codes,
  // storage:/operation error tails, URLs) — those fall through
  // to the translations below or null, never to the screen.
  // Internal mount IDs are scrubbed either way.
  if (
    /授权已过期|对方限流了|限流了|网盘空间已满|空间已满|本地磁盘空间不足|没有权限|找不到这个位置|网盘没能加载|网络不通|已经有同名文件|目标位置是个文件夹|目标路径不对|文件名太长|不能跨磁盘移动|S3 归档存储|S3 拒绝访问|账号不支持|文档库不支持|失败，请重试/.test(m) &&
    !/StatusCode|operation error|https?:\/\/|invalid_|AccessDenied|unauthorized|(?<![0-9A-Za-z])(401|403|404|429|507)(?![0-9A-Za-z])/i.test(m)
  ) {
    return m.replace(/mnt-[0-9a-f]+/gi, '这个网盘')
  }
  // Backend plain-language Chinese sentences in general
  // (跨云移动「已复制到目标，但删除源文件失败…」、GPG「文件
  // 损坏或不是 GPG 文件」「没有对应的私钥…」等): the phrase
  // whitelist above kept missing new ones and the transfer row
  // showed bare「失败」— for the move case that reads as
  // "nothing transferred" when the copy actually landed
  // (2026-12-31 audit). A sentence that is mostly Chinese and
  // carries no raw-error markers (status codes, URLs, English
  // error phrases, file paths) is the backend talking to the
  // user: pass it through. Anything with raw markers falls
  // through to the translations below or null.
  if (
    /[\u4e00-\u9fff]/.test(m) &&
    !/StatusCode|operation error|https?:\/\/|invalid_|AccessDenied|unauthorized|(?<![0-9A-Za-z])(401|403|404|429|507)(?![0-9A-Za-z])|\/(Users|home|tmp|var)\/|\.go:\d/i.test(m) &&
    !/[A-Za-z]{3,}( [A-Za-z]{3,}){2,}/.test(m)
  ) {
    return m.replace(/mnt-[0-9a-f]+/gi, '这个网盘')
  }
  if (/auth_expired|unauthorized|401|token expired|session expired|reauthor/i.test(m)) return '授权已过期，请重新授权后再试。'
  // 189 天翼云盘（Phase 5，G7）：驱动直接出中文人话错误（源头
  // 翻译），这里只认它的中文形态——额度错与会话过期都只有 189
  // 一家用这句中文（grep "会话已过期" 只有 cloud189 驱动），
  // 扫码过期同理；匹配到就返回后端自己的那句话，不硬凑通用文案。
  if (/每日.*额度|流量已用完|上传额度已用完/.test(m)) return '今日上传额度已用完，明天再试或换账号/会员。'
  // 会话过期先判：它的后端文案里也有“重新扫码”四个字，
  // 放扫码过期后面会被误判成二维码过期。
  if (/会话已过期/.test(m)) return '会话已过期，请重新扫码登录。'
  if (/扫码.*过期|二维码.*过期|重新扫码/.test(m)) return '扫码已过期，请重新获取二维码。'
  // GPG 解密（v0.69.0）：密码错 / 没钥匙是用户能自己解决的，
  // 给人话，别把 OpenPGP 的英文原样糊到对话框里。
  if (/bad passphrase|incorrect passphrase|passphrase.*(wrong|incorrect|invalid)|密码(错误|不对)/i.test(m)) return '私钥密码不对，请重新输入。'
  if (/no secret key|secret key not found|no private key/i.test(m)) return '没有找到对应的私钥：先在设置 → GPG 私钥里导入，再回来解密。'
  // 重启中断（v0.72.38）：后端启动清理写的就是人话，原样显示，
  // 别落到“同步失败。+原始错误”那条路。
  if (/重启中断/.test(m)) return m
  if (/unknown mount/i.test(m)) return '找不到这个网盘，它可能已被移除。'
  // Backend already-human sentences naming the drive/agent/job
  // (「zk-dropbox」的授权已过期… / 找不到这个网盘…): show as-is
  // instead of collapsing to the caller's generic line.
  if (/找不到这个(网盘|Agent|同步任务|代理|传输)/.test(m)) return m.replace(/mnt-[0-9a-f]+/gi, '这个网盘')
  if (/的授权已过期|未能加载（可能是网络问题）/.test(m)) return m.replace(/mnt-[0-9a-f]+/gi, '这个网盘')
  if (/unknown agent/i.test(m)) return '找不到这个 Agent，它可能已被删除。'
  if (/connection refused/i.test(m)) return '连接被拒绝：对方服务没在运行，或地址/端口不对。'
  if (/i\/o timeout|timeout|deadline exceeded/i.test(m)) return '连接超时：网络不通或对方没有响应。'
  if (/no such host/i.test(m)) return '找不到这个主机：检查地址是否写对。'
  // 同步失败具体化（v0.72.38）：运行记录只写“同步失败”太笼统，
  // 常见引擎/网盘错误在这里翻成人话具体原因。后端已是中文人话
  // 的（删除开关/安全闸/冲突选择）原样透传。
  if (/删除未开启|删除安全闸|不能选“保留较新的”/.test(m)) return m
  if (/context canceled|cancelled by user/i.test(m)) return '已取消（已传完的文件保留，下次同步接着来）。'
  if (/429|rate.?limit|too many requests|throttl/i.test(m)) return '被网盘限流了（429）：请求太频繁，等一会儿再同步，或把设置里的扫描并行数调小。'
  if (/quota|storage full|insufficient.*(space|storage)|no space left|disk full/i.test(m)) return '空间不够：目标盘配额已满或本地磁盘没空间了，清理后再同步。'
  if (/too large|file size.*exceed|exceeds.*(limit|size)|413/i.test(m)) return '文件超过这个网盘的单文件大小上限，传不上去。'
  if (/invalid.*name|illegal.*name|name.*not allowed|invalid character/i.test(m)) return '文件名不被目标盘接受（有它不允许的字符或太长），改名后再同步。'
  if (/403|forbidden|permission denied|access denied/i.test(m)) return '没权限（403）：账号对这个文件夹没有写入/删除权限，或分享链接是只读的。'
  if (/already exists|name conflict/i.test(m)) return '目标端已有同名文件/文件夹，冲突了。'
  if (/connection reset|broken pipe|unexpected eof/i.test(m)) return '连接中途断了：网络不稳或对方提前关了连接，重试一次通常能接着传。'
  if (/404|not found|no such file/i.test(m)) return '找不到文件或文件夹（404）：它可能已被删除或移走，刷新后重新同步。'
  return null
}

// extractAgentError pulls the inner {"error": "..."} out of an
// agentapi error string (`... status 400: {"error":"..."}`) and
// returns the human sentence, or null when there is no such
// payload. Takes the LAST match: the innermost reply is the one
// that describes the failure. The captured value is a JSON
// string literal, so JSON.parse unescapes it (a server sentence
// may itself contain quotes).
function extractAgentError(m: string): string | null {
  const re = /\{"error"\s*:\s*"((?:[^"\\]|\\.)*)"\}/g
  let last: RegExpExecArray | null = null
  let cur: RegExpExecArray | null
  while ((cur = re.exec(m)) !== null) last = cur
  if (!last) return null
  try {
    const s = JSON.parse(`"${last[1]}"`) as unknown
    return typeof s === 'string' && s.length > 0 ? s : null
  } catch {
    return null
  }
}

// isMpvMissingError recognises a PlayerPlay failure that means
// "mpv is not installed / not found" (v0.60.0): the caller then
// shows the one-line install guidance instead of the raw engine
// error. Matches on the raw message (before friendlyError
// translation), in either language the backend may use.
export function isMpvMissingError(e: unknown): boolean {
  const msg = e instanceof Error ? e.message : String(e)
  return /mpv/i.test(msg) && /not found|找不到|未找到|没有找到|未安装|no such|lookpath/i.test(msg)
}

// isPlayerCrashExit recognises a PlayerState.exitReason that
// means mpv died on its own (v0.61.0, Phase 3): the backend
// words a normal window close as "播放器窗口已关闭" and a crash
// as "mpv 意外退出（退出码 N）…" — only the latter is shown as
// an error Toast.
export function isPlayerCrashExit(exitReason: string): boolean {
  return /意外退出/.test(exitReason)
}

