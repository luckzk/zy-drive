// SPDX-License-Identifier: MIT
// nameRules — 事前名称校验（v0.72.10）：Caps.illegalChars /
// reservedNames 后端早已按驱动填好（OneDrive 的 " / \ : * ? < > |
// 与 CON/PRN/… 保留名），此前前端没用，用户填了非法名要等
// 服务端报错才知道。这里只读 Caps，不写死任何一家规则；
// Caps 没值的盘只做通用的非空 / 不含 / 校验。
// 纯函数、无导入，Node 测试可直接加载。

export interface NameCaps {
  illegalChars?: string
  reservedNames?: string[]
}

/** validateName 返回人话错误，合法返回 null。name 应已 trim。 */
export function validateName(name: string, caps?: NameCaps | null): string | null {
  if (!name) return '名字不能为空。'
  if (name.includes('/')) return '名字不能含 /。'
  const illegal = caps?.illegalChars ?? ''
  for (const ch of name) {
    if (ch !== '/' && illegal.includes(ch)) {
      return `这个网盘的名字不能含 ${ch}（不能用的字符：${illegal}）。`
    }
  }
  const reserved = caps?.reservedNames ?? []
  if (reserved.length > 0) {
    // 保留名按扩展名前的主名判（CON.txt 也不行），大小写不敏感。
    const base = name.split('.')[0].toUpperCase()
    if (reserved.some((r) => r.toUpperCase() === base)) {
      return `“${name}”是这个网盘的保留名，不能用（${reserved.slice(0, 4).join('、')} 等）。`
    }
  }
  return null
}

/** nameRuleHint 是对话框里的事前提示行；Caps 没额外规则时返回 ''（不显示）。 */
export function nameRuleHint(caps?: NameCaps | null): string {
  const parts: string[] = []
  const illegal = (caps?.illegalChars ?? '').replace('/', '')
  if (illegal) parts.push(`不能含 ${illegal.split('').join(' ')}`)
  const reserved = caps?.reservedNames ?? []
  if (reserved.length > 0) parts.push(`不能用保留名（${reserved.slice(0, 4).join('、')} 等）`)
  return parts.length > 0 ? `这个网盘${parts.join('，')}。` : ''
}
