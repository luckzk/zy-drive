// SPDX-License-Identifier: MIT
// TypePill — v0.73.62 彩色分类扩大：文件类型彩色 pill，
// 列表 / 网格 / Inspector / 收藏 / 最近共用同一套配色口径。
// 黑白灰打底 + 彩色分类点缀是用户拍板的核心识别，不中性化。
import { extOf } from './previewShared'

const IMAGE = new Set(['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'bmp', 'ico', 'avif', 'heic', 'heif', 'tif', 'tiff'])
const VIDEO = new Set(['mp4', 'mkv', 'mov', 'avi', 'webm', 'm4v', 'ts', 'flv', 'wmv', 'mpg', 'mpeg', '3gp'])
const AUDIO = new Set(['mp3', 'm4a', 'wav', 'ogg', 'flac', 'aac', 'opus', 'ape', 'alac', 'wma', 'dsf'])
const DOC = new Set(['pdf', 'doc', 'docx', 'xls', 'xlsx', 'ppt', 'pptx', 'odt', 'ods', 'odp', 'rtf', 'epub', 'pages', 'numbers', 'key'])
const ARCHIVE = new Set(['zip', 'rar', '7z', 'tar', 'gz', 'bz2', 'xz', 'zst', 'iso', 'dmg'])
const CODE = new Set([
  'go', 'js', 'ts', 'jsx', 'tsx', 'py', 'rb', 'rs', 'java', 'c', 'h', 'cpp', 'hpp', 'cs',
  'sh', 'bash', 'zsh', 'sql', 'html', 'css', 'scss', 'json', 'xml', 'yaml', 'yml', 'toml', 'ini', 'cfg', 'conf',
])
const TEXT = new Set(['txt', 'log', 'md', 'markdown', 'csv', 'tsv'])

export function fileTypeCategory(name: string, isDir: boolean): { label: string; tone: string } {
  if (isDir) return { label: '文件夹', tone: 'slate' }
  const ext = extOf(name)
  if (IMAGE.has(ext)) return { label: '图片', tone: 'purple' }
  if (VIDEO.has(ext)) return { label: '视频', tone: 'pink' }
  if (AUDIO.has(ext)) return { label: '音频', tone: 'rose' }
  if (DOC.has(ext)) return { label: '文档', tone: 'blue' }
  if (ARCHIVE.has(ext)) return { label: '压缩包', tone: 'orange' }
  if (CODE.has(ext)) return { label: '代码', tone: 'cyan' }
  if (TEXT.has(ext)) return { label: '文本', tone: 'teal' }
  return { label: ext ? ext.toUpperCase() : '文件', tone: 'gray' }
}

export default function TypePill({ name, isDir }: { name: string; isDir: boolean }) {
  const c = fileTypeCategory(name, isDir)
  return <span className={`type-pill meta-pill-${c.tone}`}>{c.label}</span>
}
