// SPDX-License-Identifier: MIT
// flowBatch — v0.73.72 UI 审计批4「流程」的纯判定逻辑，抽出来
// 给 node:test 覆盖：Agent 地址校验、拖拽移动落点判定、传输
// 行源→目标文案、批量创建同步任务的幂等键、设置长描述是否
// 收进 ? HelpTip。组件只负责渲染与调用，不在这里碰 DOM。

/** Agent 地址校验：返回人话错误，null = 可以保存。
 * 接受 host、host:port、http(s)://host[:port][/path]。
 * 拒绝：空、带空格、非 http(s) 协议、缺主机、端口越界、
 * 把令牌/查询串粘进地址。 */
export function validateAgentAddress(raw: string): string | null {
  const addr = raw.trim()
  if (!addr) return '地址要填：填 Agent 的域名或 IP，例如 agent.example.com 或 192.168.1.10:8080。'
  if (/\s/.test(addr)) return '地址里不能有空格：只填域名或 IP 加端口，例如 agent.example.com，不要把整句命令粘进来。'
  if (addr.includes('?') || addr.includes('#')) return '地址不要带 ? 后面的参数：只填域名或 IP 加端口，例如 agent.example.com。'
  if (addr.includes('@')) return '地址里不要带账号密码：只填域名或 IP 加端口，令牌填在下面的令牌框里。'
  let rest = addr
  const scheme = rest.match(/^([a-zA-Z][a-zA-Z0-9+.-]*):\/\//)
  if (scheme) {
    if (scheme[1].toLowerCase() !== 'http' && scheme[1].toLowerCase() !== 'https') {
      return '地址只支持 http:// 或 https:// 开头，也可以不写开头直接填域名。'
    }
    rest = rest.slice(scheme[0].length)
  }
  const hostPort = rest.split('/')[0]
  if (!hostPort) return '地址缺少主机：填 Agent 的域名或 IP，例如 agent.example.com。'
  // IPv6 字面量 [::1]:8080
  const v6 = hostPort.match(/^\[([0-9a-fA-F:]+)\](?::(\d+))?$/)
  if (hostPort.startsWith('[')) {
    if (!v6) return '这个 IPv6 地址写得不对：形如 [::1]:8080，或改填域名。'
    return checkPort(v6[2])
  }
  const parts = hostPort.split(':')
  if (parts.length > 2) return '地址里的冒号太多了：形如 agent.example.com:8080，IPv6 请写成 [::1]:8080。'
  const host = parts[0]
  if (!host) return '地址缺少主机：填 Agent 的域名或 IP，例如 agent.example.com。'
  if (!/^[a-zA-Z0-9._-]+$/.test(host)) return '地址里的主机名有不对的字符：只填域名或 IP，例如 agent.example.com 或 192.168.1.10。'
  if (host.startsWith('.') || host.endsWith('.') || host.includes('..')) {
    return '这个域名写得不对：检查一下点的位置，例如 agent.example.com。'
  }
  return checkPort(parts[1])
}

function checkPort(port: string | undefined): string | null {
  if (port === undefined) return null
  if (!/^\d+$/.test(port)) return '端口要填数字，例如 agent.example.com:8080。'
  const n = Number(port)
  if (n < 1 || n > 65535) return '端口要在 1–65535 之间，检查一下是不是填错了。'
  return null
}

/** 拖拽移动落点判定（同盘）。路径用展示路径（/a/b），不依赖
 * 各盘 ref 形态（ID 型盘 ref 不是路径）。返回 null = 可以放，
 * 否则人话拒绝原因（拖拽中明示、松手不静默）。 */
export function dragMoveRejectReason(opts: {
  dragged: { name: string; path: string; isDir: boolean }[]
  targetName: string
  targetPath: string
  currentPath: string
  vault: boolean
  canMove: boolean
  mountName: string
}): string | null {
  const { dragged, targetName, targetPath, currentPath, vault, canMove, mountName } = opts
  if (vault) return '保险库里不能拖拽移动：请用右键「移动到…」，避免误拖把加密文件挪错地方。'
  if (!canMove) return `「${mountName}」不支持移动，拖过去也不会动。`
  if (dragged.length === 0) return '没有可移动的文件。'
  const norm = (p: string) => (p === '/' ? '/' : p.replace(/\/+$/, ''))
  const target = norm(targetPath)
  if (target === norm(currentPath)) return `已经在「${targetName}」里了，不用移动。`
  for (const d of dragged) {
    const dp = norm(d.path)
    if (dp === target) return `不能把「${d.name}」移到它自己里面。`
    if (d.isDir && target.startsWith(dp + '/')) return `不能把文件夹「${d.name}」移到它自己的子文件夹里。`
  }
  return null
}

/** 路径缩写：保留最后两段，前面用 …；根目录显示「根目录」。 */
export function abbrevPath(path: string): string {
  const parts = path.split('/').filter(Boolean)
  if (parts.length === 0) return '根目录'
  if (parts.length <= 2) return parts.join('/')
  return `…/${parts.slice(-2).join('/')}`
}

/** 传输行源→目标：盘名/路径缩写，悬停全文由调用方拼 title。
 * 本机侧（mount 为空或 'local'）写「本机」。盘名查不到时写
 * 「未知网盘」，不露内部 mount id。 */
export function transferRouteLabel(opts: {
  kind: string
  srcMountName: string | null
  dstMountName: string | null
  srcRef: string
  dstRef: string
}): string {
  const src = opts.srcMountName ?? '本机'
  const dst = opts.dstMountName ?? '本机'
  if (opts.kind === 'upload') return `${src} → ${dst} / ${abbrevPath(opts.dstRef)}`
  if (opts.kind === 'download') return `${src} / ${abbrevPath(opts.srcRef)} → ${dst}`
  return `${src} → ${dst} / ${abbrevPath(opts.dstRef)}`
}

/** 批量创建同步任务的幂等键：同一编辑会话里同一（源,目标）
 * 对只对应一个任务 id，部分失败重试复用已建 id/跳过已建项，
 * 不产生重复任务。 */
export function batchPairKey(srcRef: string, dstRef: string): string {
  return `${srcRef}\n${dstRef}`
}

/** 设置长描述收进 ? HelpTip 的阈值（字数）。短状态/校验/
 * 门控文案不走这里（调用方 descInline 保留行内）。 */
export const SETTINGS_DESC_HELP_MIN = 44
export function settingsDescGoesToHelp(desc: string | undefined): boolean {
  return !!desc && desc.length > SETTINGS_DESC_HELP_MIN
}
