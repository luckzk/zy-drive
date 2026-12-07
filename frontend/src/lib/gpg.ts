// SPDX-License-Identifier: MIT
// gpg — GPG 私钥解密（v0.69.0）的前端纯辅助：文件名识别、
// 钥匙显示名、自动选钥的优先顺序、导入结果的人话汇总。
// 选钥原则（模拟人类操作）：能自动对上的绝不让用户选；
// 多把都对得上时，默认钥匙优先，其次最近用过的，最后第一把。
import type { GPGImportResult, GPGKeyInfo } from '../mygo'

const GPG_EXTS = ['.gpg', '.pgp', '.asc']

/** isGPGFileName — .gpg / .pgp / .asc（不分大小写）才算加密文件。 */
export function isGPGFileName(name: string): boolean {
  const lower = name.toLowerCase()
  return GPG_EXTS.some((ext) => lower.endsWith(ext) && lower.length > ext.length)
}

/** decryptedName — 解密后的文件名预览：去掉 .gpg/.pgp/.asc 后缀。 */
export function decryptedName(name: string): string {
  const lower = name.toLowerCase()
  for (const ext of GPG_EXTS) {
    if (lower.endsWith(ext) && lower.length > ext.length) return name.slice(0, -ext.length)
  }
  return name
}

/** gpgKeyTail — 指纹 / KeyID 的尾 8 位（去空格、大写），人对钥匙就看这个。 */
export function gpgKeyTail(fingerprintOrId: string): string {
  const compact = (fingerprintOrId ?? '').replace(/\s+/g, '').toUpperCase()
  return compact.length > 8 ? compact.slice(-8) : compact
}

/** gpgKeyDisplay — 一把钥匙的人话名字：Label 优先，其次 UserID，最后尾号。 */
export function gpgKeyDisplay(key: GPGKeyInfo): string {
  if (key.label?.trim()) return key.label.trim()
  if (key.userId?.trim()) return key.userId.trim()
  return `尾号 ${gpgKeyTail(key.fingerprint || key.id)} 的钥匙`
}

/** gpgKeyOptionLabel — 下拉选项文案：名字 + 尾号 + 默认标记。 */
export function gpgKeyOptionLabel(key: GPGKeyInfo): string {
  const parts = [gpgKeyDisplay(key), `尾号 ${gpgKeyTail(key.fingerprint || key.id)}`]
  if (key.isDefault) parts.push('默认')
  if (key.expired) parts.push('已过期')
  if (key.revoked) parts.push('已吊销')
  return parts.join(' · ')
}

/**
 * preferredGPGKeyId — 在候选钥匙里挑一把预选的：默认钥匙 >
 * 最近用过（lastUsedAt 最新）> 候选里的第一把。候选为空返回 ''。
 * 已吊销的钥匙不参与预选（除非候选里只有它——那也得让用户
 * 看见并自己决定，所以不剔除，只排到最后）。
 */
export function preferredGPGKeyId(keys: GPGKeyInfo[], candidateIds: string[]): string {
  const byId = new Map(keys.map((k) => [k.id, k]))
  const candidates = candidateIds.map((id) => byId.get(id)).filter((k): k is GPGKeyInfo => !!k)
  if (candidates.length === 0) return ''
  const usable = candidates.filter((k) => !k.revoked)
  const pool = usable.length > 0 ? usable : candidates
  const def = pool.find((k) => k.isDefault)
  if (def) return def.id
  const recent = [...pool]
    .filter((k) => k.lastUsedAt)
    .sort((a, b) => String(b.lastUsedAt).localeCompare(String(a.lastUsedAt)))[0]
  if (recent) return recent.id
  return pool[0].id
}

/** REMEMBER_OPTIONS — 解锁记住时长：0=本次 / 15 / 60 分钟 / -1=直到退出。 */
export const REMEMBER_OPTIONS: { value: string; label: string }[] = [
  { value: '0', label: '本次' },
  { value: '15', label: '15 分钟' },
  { value: '60', label: '1 小时' },
  { value: '-1', label: '直到退出' },
]

/**
 * describeGPGImport — 导入结果汇总成 Toast 文案：成功一句，
 * 跳过原因逐条（调用方逐条发 error Toast，不自动消失，
 * 免得用户没看清为什么没导进去）。
 */
export function describeGPGImport(results: GPGImportResult[]): { ok: string | null; skipped: string[] } {
  const imported = results.reduce((n, r) => n + (r.imported?.length ?? 0), 0)
  const skipped = results.flatMap((r) => r.skipped ?? [])
  return {
    ok: imported > 0 ? `已导入 ${imported} 把 GPG 私钥。` : null,
    skipped,
  }
}
