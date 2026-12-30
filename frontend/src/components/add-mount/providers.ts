// SPDX-License-Identifier: MIT
import type { ProviderKind } from '../../lib/sharepoint'
import type { SearchableOption } from '../SearchableSelect'

// WizardStep — 向导步数。普通 OAuth 盘 3 步（选厂商 / 授权 /
// 测试并保存），key 与扫码盘 2 步；SharePoint 授权后还要选
// 站点、选文档库、命名，共 5 步。
export type WizardStep = 1 | 2 | 3 | 4 | 5

export type ProviderOption = {
  kind: ProviderKind
  name: string
  desc: string
  // One-line sub under the name (prototype Demo v8 .pick .pp):
  // S3 fills keys, OAuth providers use an authorization code,
  // local picks a folder on this machine.
  sub: string
  available: boolean
  note?: string
}

export const PROVIDERS: ProviderOption[] = [
  { kind: 's3', name: 'S3 / R2 / 兼容 S3', desc: 'Amazon S3、Cloudflare R2、MinIO 等，用 AccessKey + SecretKey 接入。', sub: '填 Access Key 添加', available: true },
  { kind: 'dropbox', name: 'Dropbox', desc: '用 OAuth 授权码换取 Token，或直接粘贴 Refresh Token。', sub: 'OAuth 授权码添加', available: true },
  { kind: 'drive', name: 'Google Drive', desc: '用 OAuth 授权码换取 Token，或直接粘贴 Refresh Token。', sub: 'OAuth 授权码添加', available: true },
  { kind: 'local', name: '本地文件夹', desc: '这台 Mac 上的一个文件夹，浏览和同步都能用。', sub: '选本机上的一个文件夹', available: true },
  { kind: 'onedrive', name: 'OneDrive', desc: '用 OAuth 授权码换取 Token（公开客户端，PKCE），或直接粘贴 Refresh Token。个人与工作 / 学校账号都能用。', sub: 'OAuth 授权码添加', available: true },
  // SharePoint 独立盘：只对它请求 Sites 权限，授权走
  // organizations 端点，只有工作 / 学校账号能用（个人
  // Microsoft 账号没有 SharePoint）。授权后选站点、再选
  // 文档库，一个文档库挂成一个网盘。
  { kind: 'sharepoint', name: 'SharePoint', desc: '组织站点的文档库：授权后选站点、再选文档库挂为网盘。需要工作 / 学校账号，个人 Microsoft 账号没有 SharePoint。', sub: 'OAuth 授权码添加 · 需工作 / 学校账号', available: true },
  { kind: 'drime', name: 'Drime', desc: '用个人访问令牌接入。', sub: '粘贴令牌添加', available: true },
  { kind: 'box', name: 'Box', desc: '用 OAuth 授权码换取 Token，或直接粘贴 Refresh Token。需要自己在 Box 开发者控制台建应用（换 Token 要 Client Secret，没有一键授权）。', sub: 'OAuth 授权码添加', available: true },
  { kind: 'pcloud', name: 'pCloud', desc: '用 OAuth 授权码换取 Token，或直接粘贴 Access Token。需要自己在 pCloud 控制台建应用（换 Token 要 Client Secret，没有一键授权）；账号分美区 / 欧区。', sub: 'OAuth 授权码添加', available: true },
  { kind: 'mega', name: 'MEGA', desc: '用邮箱 + 密码登录（可带两步验证）。文件在 MEGA 端自带加密。', sub: '邮箱 + 密码添加', available: true },
  // 天翼云盘 (Phase 5): 扫码登录为主、账号密码为备用；没有
  // 官方开放接口，走 PC 客户端登录方式（见计划 §4.6 披露）。
  { kind: 'cloud189', name: '天翼云盘', desc: '中国电信云盘：用天翼云盘 App 扫码登录，也支持账号密码登录（可能要短信验证码）。', sub: '扫码登录添加', available: true },
]

export const isOAuthProvider = (p: ProviderKind | null): p is 'dropbox' | 'drive' | 'onedrive' | 'sharepoint' | 'box' | 'pcloud' =>
  p === 'dropbox' || p === 'drive' || p === 'onedrive' || p === 'sharepoint' || p === 'box' || p === 'pcloud'
// Key-based providers (C): one-page form, no step 3.
export const isKeyProvider = (p: ProviderKind | null): p is 's3' | 'drime' | 'local' | 'mega' =>
  p === 's3' || p === 'drime' || p === 'local' || p === 'mega'
// QR providers (Phase 5): scan-to-login wizard, no separate
// in-component test — the probe runs inside the save call.
export const isQRProvider = (p: ProviderKind | null): p is 'cloud189' => p === 'cloud189'

// S3 区域（v0.41.0，可搜索选择框的选项）：常用 AWS 区域 + R2
// 的 auto。label 是中文名、value 是区域代码，模糊匹配按两者
// 都算（输“新加坡”或“ap-”都能筛到）。列表里没有的区域照样
// 能填——选择框允许自定义输入，不拦冷门区域与自建 S3 服务。
export const S3_REGIONS: SearchableOption[] = [
  { value: 'auto', label: 'Cloudflare R2（区域固定填 auto）', keywords: 'r2 cloudflare' },
  { value: 'us-east-1', label: '美国东部（弗吉尼亚北部）' },
  { value: 'us-east-2', label: '美国东部（俄亥俄）' },
  { value: 'us-west-1', label: '美国西部（加利福尼亚北部）' },
  { value: 'us-west-2', label: '美国西部（俄勒冈）' },
  { value: 'ca-central-1', label: '加拿大（中部）' },
  { value: 'eu-west-1', label: '欧洲（爱尔兰）' },
  { value: 'eu-west-2', label: '欧洲（伦敦）' },
  { value: 'eu-west-3', label: '欧洲（巴黎）' },
  { value: 'eu-central-1', label: '欧洲（法兰克福）' },
  { value: 'eu-north-1', label: '欧洲（斯德哥尔摩）' },
  { value: 'ap-northeast-1', label: '亚太（东京）', keywords: '日本' },
  { value: 'ap-northeast-2', label: '亚太（首尔）', keywords: '韩国' },
  { value: 'ap-northeast-3', label: '亚太（大阪）', keywords: '日本' },
  { value: 'ap-southeast-1', label: '亚太（新加坡）' },
  { value: 'ap-southeast-2', label: '亚太（悉尼）', keywords: '澳大利亚' },
  { value: 'ap-southeast-3', label: '亚太（雅加达）', keywords: '印度尼西亚' },
  { value: 'ap-south-1', label: '亚太（孟买）', keywords: '印度' },
  { value: 'sa-east-1', label: '南美洲（圣保罗）', keywords: '巴西' },
  { value: 'me-south-1', label: '中东（巴林）' },
  { value: 'af-south-1', label: '非洲（开普敦）', keywords: '南非' },
]

// The authorize-link jump-back works the same for all five OAuth
// providers, so it lives in one place instead of being pasted at
// the end of every guide: generate the link, allow in the browser,
// it jumps back and the code is exchanged automatically; if the
// browser does not jump back, paste the code manually.
