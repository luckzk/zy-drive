// SPDX-License-Identifier: MIT
// friendlyError — backend/Bind error -> plain language. Split
// out of api/client.ts so the wording rules are unit-testable
// without the shell bridge (frontend/tests/friendlyError.test.mjs).
// api/client re-exports these names; callers keep importing
// from there.

// 内部错误前缀链：后端各包 fmt.Errorf("<pkg>: …") 的包名
// 前缀（扫全仓 internal/ 的 Errorf 前缀得出，含天翼
// cloud189、agentrun、netproxy、drime、agentapi 等）。
// 它们是给日志看的，绝不能上屏：透传/翻译前先整链剥掉，
// 剥不净（还有残留前缀/英文黑话/内部 ID）的中文句不许
// 通用透传，走专用翻译或 null（2026-12-31 审计：
// 「cloud189: 今日上传额度已用完…: storage: non-retryable」
// 曾原样上屏）。
const INTERNAL_PREFIXES =
  'app|cache|sync|transfer|storage|cloud189|agentrun|netproxy|drime|agentapi|mega|onedrive|box|auth|drive|vault|pcloud|preview|fp|sharepoint|gallery|probe|bencode|dropbox|http|share|s3|changes|player|imagehost|mint|event|upload|mounts|browse|trash|tokens|tail|menubar|trim|reconcile|oauth|move|mkdir|middle|download|delete|cleanup|visualizer|versions|tree|strict|fileops|local|fpapi|crashlog|counting|changefeed|scheduler|genrpc|contract|mem|gpg|error|rpc'
// 点号形态也要认：后端 ProviderError 是
// 「storage: cloud189.Upload: …」（provider.Op），只认
// 「词:」会剥掉 storage: 后留下 cloud189.Upload: 原样上屏。
// 天翼批量操作 Op 本身带点（cloud189.batch），拼出来是
// 三段「storage: cloud189.cloud189.batch: …」，点号段要
// 认任意多段，只认一段会剩「batch: …」上屏。
const INTERNAL_PREFIX_RE = new RegExp(`^(${INTERNAL_PREFIXES})(\\.[A-Za-z][A-Za-z0-9]*)*:\\s*`, 'i')
// 句中残留的内部前缀（「…失败：storage: non-retryable」
// 这类尾巴剥掉后若还有，说明没剥净）。
const INTERNAL_RESIDUE_RE = new RegExp(`(^|[:：]\\s*)(${INTERNAL_PREFIXES})(\\.[A-Za-z][A-Za-z0-9]*)*:\\s`, 'i')

// stripInternalWrapping 剥掉前缀链与尾部黑话标记
// （: storage: non-retryable / (non-retryable) / : retryable
// 等重试标记是给引擎看的，不是给用户看的）。
function stripInternalWrapping(s: string): string {
  let m = s.trim()
  while (INTERNAL_PREFIX_RE.test(m)) m = m.replace(INTERNAL_PREFIX_RE, '')
  // 未知包名的点号形态（somepkg.Upload: …）同样是内部
  // 包装，整链剥掉；不动 URL（http://）与盘符。
  while (/^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z][A-Za-z0-9]*)+:\s+(?!\/\/)/.test(m)) {
    m = m.replace(/^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z][A-Za-z0-9]*)+:\s+/, '')
    while (INTERNAL_PREFIX_RE.test(m)) m = m.replace(INTERNAL_PREFIX_RE, '')
  }
  let prev = ''
  while (prev !== m) {
    prev = m
    m = m
      .replace(/\s*[:：]\s*(storage:\s*)?(non-)?retryable\.?\s*$/i, '')
      .replace(/\s*\((non-)?retryable\)\s*$/i, '')
      .replace(/\s*[:：]\s*storage:\s*(non-)?retryable\.?\s*$/i, '')
      .replace(/\s*[:：(（]\s*(context canceled|cancelled by user|operation error)\s*[)）]?\s*$/i, '')
      .trim()
  }
  return m
}

// 原始错误标记：带这些的句子不是后端写给用户的人话，
// 不许透传（状态码、URL、英文错误短语、文件路径、内部
// 前缀残留、内部 ID、重试标记）。
const RAW_MARKER_RE =
  /StatusCode|operation error|https?:\/\/|invalid_|AccessDenied|unauthorized|non-retryable|(?<![0-9A-Za-z])(401|403|404|429|507)(?![0-9A-Za-z])|\/(Users|home|tmp|var)\/|\.go:\d|\b(failed|failure|exception|panic|denied|forbidden|expired|timeout|refused|broken pipe|unexpected eof|quota|throttl\w*|retryable)\b|\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b|\b[a-z]+_id\b|\bb![A-Za-z0-9_-]{10,}\b|\b[0-9a-f]{16,}\b/i

function hasRawMarkers(m: string): boolean {
  return (
    RAW_MARKER_RE.test(m) ||
    INTERNAL_RESIDUE_RE.test(m) ||
    // 句首还留着没剥掉的英文词+冒号前缀（未知内部包名）：
    // 不透传。中文人话句首是汉字或「网盘名」，不受影响；
    // 「SharePoint 站点列表没拉到：…」冒号前有汉字，不命中。
    /^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z][A-Za-z0-9]*)*\s*:/.test(m) ||
    /[A-Za-z]{3,}( [A-Za-z]{3,}){2,}/.test(m)
  )
}

function scrubMountIds(m: string): string {
  return m.replace(/mnt-[0-9a-f]+/gi, '这个网盘')
}

/** friendlyError turns a backend/Bind error into plain language.
    When no human wording applies it falls back to the raw message
    (existing call sites rely on that); callers that must never
    paste a raw engine error on screen use friendlyErrorOrNull
    instead and show a generic line + a details toggle. The raw
    fallback still strips internal prefix chains (known and
    unknown package prefixes) and retry markers — those never
    reach the screen even on the fallback path. */
export function friendlyError(e: unknown): string {
  const translated = friendlyErrorOrNull(e)
  if (translated !== null) return translated
  const raw = e instanceof Error ? e.message : String(e)
  let stripped = stripInternalWrapping(raw)
  // 未知内部包名前缀也剥（只剥句首英文词+冒号链，不动
  // URL 的 http:// 与盘符 C:\）。
  while (/^[A-Za-z][A-Za-z0-9_.-]+:\s+(?!\/\/)/.test(stripped)) {
    stripped = stripInternalWrapping(stripped.replace(/^[A-Za-z][A-Za-z0-9_.-]+:\s+/, ''))
  }
  stripped = scrubMountIds(stripped)
  return stripped || '操作失败，请重试。'
}

// friendlyErrorOrNull is friendlyError without the raw fallback:
// null means "no human translation applies" — the caller shows a
// generic line ("同步失败。" / "传输失败。") and keeps the raw
// error behind a "查看原始错误" toggle or in the console log,
// never pasted verbatim on screen (v0.52.0: run.error /
// transfer error).
//
// 顺序（2026-12-31 审计定）：先剥内部前缀链/尾部黑话，
// 专用翻译优先于通用中文透传——额度/会话/扫码/GPG/重启
// 中断/unknown mount/agent/网络等专用分支都在透传之前，
// 否则带内部前缀的中文句会被通用透传原样放行。白名单
// 人话与通用透传只放行剥净且无原始标记的句子。
export function friendlyErrorOrNull(e: unknown): string | null {
  const msg = e instanceof Error ? e.message : String(e)
  const m = stripInternalWrapping(msg)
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
    return scrubMountIds(stripInternalWrapping(inner))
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
  // it as an expired cloud-drive OAuth session. 顺序语义：
  // 必须排在 401/unauthorized 专用分支之前。
  if (/令牌不对/.test(m)) {
    // Drime 个人访问令牌错：后端句尾括号里带英文原文
    // （drime api 401: 令牌不对或已失效…（<raw>）），绝不
    // 整串上屏，给干净的专用文案。
    if (/个人访问令牌/.test(m)) {
      return '令牌不对或已失效，请检查粘贴的个人访问令牌。'
    }
    if (hasRawMarkers(m)) {
      return 'Agent 令牌不对：检查设置 → Agent 里的 API Token 是否与服务器上的一致。'
    }
    return scrubMountIds(m.replace(/\s*[（(](401|403)[）)]/g, ''))
  }
  // 后端已是完整人话、专用分支原样返回的几类（重启中断 /
  // 删除安全闸 / 找不到这个网盘… / 「x」的授权已过期）：
  // 排在英文信号翻译之前，免得句中偶带信号词被改写丢信
  // 息；带原始标记的仍落到下面的翻译或 null。
  if (!hasRawMarkers(m)) {
    // 重启中断（v0.72.38）：后端启动清理写的就是人话。
    if (/重启中断/.test(m)) return scrubMountIds(m)
    // 同步删除开关/安全闸/冲突选择：后端人话原样。
    if (/删除未开启|删除安全闸|不能选“保留较新的”/.test(m)) return scrubMountIds(m)
    if (/找不到这个(网盘|Agent|同步任务|代理|传输)/.test(m)) return scrubMountIds(m)
    if (/的授权已过期|未能加载（可能是网络问题）/.test(m)) return scrubMountIds(m)
  }
  // —— 专用翻译（优先于下面的白名单/通用透传）——
  // 189 天翼云盘（Phase 5，G7）：额度错与会话过期都只有
  // 189 一家用这句中文（grep "会话已过期" 只有 cloud189
  // 驱动），扫码过期同理。额度句常带 cloud189: 前缀与
  // : storage: non-retryable 尾巴，已在上面剥掉，这里给
  // 专用文案，绝不原样透传黑话。
  if (/每日.*额度|流量已用完|上传额度已用完/.test(m)) return '今日上传额度已用完，明天再试或换账号/会员。'
  // 会话过期先判：天翼的后端文案里也有“重新扫码”四个
  // 字，放扫码过期后面会被误判成二维码过期。但只有天翼
  // 是扫码登录；MEGA 等「保存的会话已过期，请重新填写
  // 凭证」被改写成重新扫码会把正确动作吞掉，按盘区分。
  if (/保存的会话已过期/.test(m)) return '保存的会话已过期，请重新填写凭证后再保存。'
  if (/会话已过期/.test(m)) {
    if (/扫码/.test(m) || /cloud189/i.test(msg)) return '会话已过期，请重新扫码登录。'
    if (!hasRawMarkers(m)) return scrubMountIds(m)
    return '会话已过期，请重新填写凭证后再保存。'
  }
  if (/扫码.*过期|二维码.*过期|重新扫码/.test(m)) return '扫码已过期，请重新获取二维码。'
  // GPG 解密（v0.69.0）：密码错 / 没钥匙是用户能自己解决的，
  // 给人话，别把 OpenPGP 的英文原样糊到对话框里。中文
  // 「密码不对」只在带 GPG/私钥/解密上下文时才归这里，
  // 否则可能是别的密码，留给下面的人话透传原样显示。
  if (
    /bad passphrase|incorrect passphrase|passphrase.*(wrong|incorrect|invalid)/i.test(m) ||
    /(gpg|私钥|解密).{0,20}密码(错误|不对)|密码(错误|不对).{0,20}(gpg|私钥|解密)/i.test(m)
  ) {
    return '私钥密码不对，请重新输入。'
  }
  if (/no secret key|secret key not found|no private key/i.test(m)) return '没有找到对应的私钥：先在设置 → GPG 私钥里导入，再回来解密。'
  if (/auth_expired|unauthorized|401|token expired|session expired|reauthor/i.test(m)) return '授权已过期，请重新授权后再试。'
  if (/unknown mount/i.test(m)) return '找不到这个网盘，它可能已被移除。'
  if (/unknown agent/i.test(m)) return '找不到这个 Agent，它可能已被删除。'
  if (/connection refused/i.test(m)) return '连接被拒绝：对方服务没在运行，或地址/端口不对。'
  if (/i\/o timeout|timeout|deadline exceeded/i.test(m)) return '连接超时：网络不通或对方没有响应。'
  if (/no such host/i.test(m)) return '找不到这个主机：检查地址是否写对。'
  if (/context canceled|cancelled by user/i.test(m)) return '已取消（已传完的文件保留，下次同步接着来）。'
  if (/429|rate.?limit|too many requests|throttl/i.test(m)) return '被网盘限流了（429）：请求太频繁，等一会儿再同步，或把设置里的扫描并行数调小。'
  if (/quota|storage full|insufficient.*(space|storage)|no space left|disk full/i.test(m)) return '空间不够：目标盘配额已满或本地磁盘没空间了，清理后再同步。'
  if (/too large|file size.*exceed|exceeds.*(limit|size)|413/i.test(m)) return '文件超过这个网盘的单文件大小上限，传不上去。'
  if (/invalid.*name|illegal.*name|name.*not allowed|invalid character/i.test(m)) return '文件名不被目标盘接受（有它不允许的字符或太长），改名后再同步。'
  if (/403|forbidden|permission denied|access denied/i.test(m)) return '没权限（403）：账号对这个文件夹没有写入/删除权限，或分享链接是只读的。'
  if (/already exists|name conflict/i.test(m)) return '目标端已有同名文件/文件夹，冲突了。'
  if (/connection reset|broken pipe|unexpected eof/i.test(m)) return '连接中途断了：网络不稳或对方提前关了连接，重试一次通常能接着传。'
  if (/404|not found|no such file/i.test(m)) return '找不到文件或文件夹（404）：它可能已被删除或移走，刷新后重新同步。'
  // Backend already-translated human sentences (humanCloudError
  // and friends: 「上传失败：对方限流了…」「下载失败：授权已过期
  // 或无效…」「网盘空间已满…」) pass through as-is. Whitelist
  // of known human phrases only, and only when no raw-error
  // markers ride along — those fall through to null, never to
  // the screen. Internal mount IDs are scrubbed either way.
  if (
    /授权已过期|对方限流了|限流了|网盘空间已满|空间已满|本地磁盘空间不足|没有权限|找不到这个位置|网盘没能加载|网络不通|已经有同名文件|目标位置是个文件夹|目标路径不对|文件名太长|不能跨磁盘移动|S3 归档存储|S3 拒绝访问|账号不支持|文档库不支持|失败，请重试/.test(m) &&
    !hasRawMarkers(m)
  ) {
    return scrubMountIds(m)
  }
  // Backend plain-language Chinese sentences in general
  // (跨云移动「已复制到目标，但删除源文件失败…」、GPG「文件
  // 损坏或不是 GPG 文件」「没有对应的私钥…」等): a sentence
  // that is mostly Chinese and carries no raw-error markers
  // (internal prefix residue, English error phrases, status
  // codes, URLs, file paths, internal IDs) is the backend
  // talking to the user: pass it through. Anything with raw
  // markers falls through to null.
  if (/[\u4e00-\u9fff]/.test(m) && !hasRawMarkers(m)) {
    return scrubMountIds(m)
  }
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
