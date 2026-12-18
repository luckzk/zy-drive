// SPDX-License-Identifier: MIT
// vault — 端到端加密保险库的前端类型与合成挂载（v0.70.0，
// 设计见 docs/e2e-vault-design.md）。类型来自 mygo.ts 生成绑定。
import type { Mount } from '../mygo'

export type { AddExistingVaultInput, CreateVaultInput, VaultInfo } from '../mygo'
import type { VaultInfo } from '../mygo'

/** CreateVaultResult 是 createVault 的返回（vault 已解包非空）。 */
export interface CreateVaultResult {
  vault: VaultInfo
  recoveryCode: string
}

/** 保险库在文件浏览里的合成 mountID： "vault:<id>"。 */
export function vaultMountId(vaultId: string): string {
  return `vault:${vaultId}`
}

export function isVaultMountId(mountId: string): boolean {
  return mountId.startsWith('vault:')
}

// vaultMount 把一个已解锁保险库装成 FileBrowser 能直接吃的
// 合成 Mount：id 是 "vault:<id>"（后端 ProviderFor/MountByID
// 认这个前缀），rootRef 为空（保险库根目录），caps 仿普通
// 可写挂载，但分享 / 预签名直链 / 回收站 / 历史版本一律关
// 掉——保险库里只有密文，分享链接 v1 不做（设计 §4），
// Inspector 的分享区按 caps.supportsShare 显隐，关掉即隐藏。
// provider 用 'local'：它是路径型（面包屑按路径段走），且不
// 触发任何厂商专属分支（家庭云转存、Google Drive 的 ID 型
// 面包屑等）；真实厂商只出现在侧栏小字里，不进浏览层。
export function vaultMount(vault: VaultInfo): Mount {
  return {
    id: vaultMountId(vault.id),
    displayName: vault.name,
    provider: 'local',
    accountId: '',
    rootRef: '',
    rootLabel: vault.path,
    group: '',
    sortOrder: 0,
    caps: {
      canMkdir: true,
      canRename: true,
      canDelete: true,
      // 保险库内删除直接删密文对象，不进真实挂载的回收站
      // （回收站里躺着密文只会让人困惑）；删除确认框的文案
      // 按这个值走“永久删除”一侧。
      deleteToTrash: false,
      supportsServerSideCopy: false,
      supportsVersions: false,
      supportsShare: false,
      supportsRevokeShare: false,
      supportsShareList: false,
      supportsImageHost: false,
      supportsTrashList: false,
      supportsSearch: false,
      supportsDelta: false,
      supportsThumbnail: false,
      supportsResumableUpload: false,
      supportsEncryption: true,
      supportsStorageClass: false,
      supportsPresignedUrl: false,
      supportsMount: false,
      supportsFileProvider: false,
      supportsConditionalWrite: false,
      supportsPreserveModTime: false,
      supportsRecursiveList: false,
      idBased: false,
      maxFileSize: 0,
      minPartSize: 0,
      maxPathLen: 0,
      illegalChars: '/',
    },
    status: 'ok',
    proxyRef: '',
    mountEnabled: false,
    fpEnabled: false,
    searchLive: false,
    verified: true,
    createdAt: new Date(vault.createdAt * 1000).toISOString(),
    updatedAt: new Date(vault.createdAt * 1000).toISOString(),
  }
}

/** normalizeVaultPath 把用户手填的路径收成后端认的形态：
    去首尾空白与斜杠、合并连续斜杠。空串 = 根目录。 */
export function normalizeVaultPath(p: string): string {
  return p
    .trim()
    .split('/')
    .map((seg) => seg.trim())
    .filter((seg) => seg !== '' && seg !== '.')
    .join('/')
}

/** vaultFolderNameOf 取路径的最后一段（添加已有保险库时
    名称留空的预览用）。 */
export function vaultFolderNameOf(path: string): string {
  const parts = normalizeVaultPath(path).split('/').filter(Boolean)
  return parts.length > 0 ? parts[parts.length - 1] : ''
}

/** groupRecoveryCode 把恢复码按 4 字符分组展示；后端已经
    分组（带连字符）时原样返回，不二次分组。 */
export function groupRecoveryCode(code: string): string {
  const trimmed = code.trim()
  if (trimmed.includes('-') || trimmed.includes(' ')) return trimmed
  return trimmed.replace(/(.{4})(?=.)/g, '$1-')
}
