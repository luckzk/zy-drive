// SPDX-License-Identifier: MIT
// Minimal i18n for the app shell (navigation, header, Settings
// page chrome). Only the shell is translated: the file browser,
// sync editor and dialogs stay in Chinese for now, and the Settings
// page says so instead of pretending everything is translated.
// Language is a persisted setting (zh | en); App owns the current
// value and applies it by re-rendering with the new strings.
export type Lang = 'zh' | 'en'

const DICT = {
  browse: { zh: '文件浏览', en: 'Browse' },
  sync: { zh: '同步任务', en: 'Sync Jobs' },
  shares: { zh: '分享', en: 'Shares' },
  favorites: { zh: '收藏', en: 'Favorites' },
  recents: { zh: '最近文件', en: 'Recents' },
  trash: { zh: '回收站', en: 'Trash' },
  imagehost: { zh: '图床', en: 'Image Host' },
  gallery: { zh: '画廊', en: 'Gallery' },
  agents: { zh: 'Agent 管理', en: 'Agents' },
  settings: { zh: '设置', en: 'Settings' },
  searchPlaceholder: { zh: '搜索全部网盘的文件名… (⌘K)', en: 'Search filenames across all drives… (⌘K)' },
  drives: { zh: '网盘', en: 'Drives' },
  general: { zh: '通用', en: 'General' },
  syncDefaults: { zh: '同步默认', en: 'Sync Defaults' },
  agent: { zh: 'Agent', en: 'Agents' },
  about: { zh: '关于', en: 'About' },
  save: { zh: '保存', en: 'Save' },
  saved: { zh: '已保存', en: 'Saved' },
  cancel: { zh: '取消', en: 'Cancel' },
  delete: { zh: '删除', en: 'Delete' },
  confirmDelete: { zh: '确认删除？', en: 'Delete?' },
  edit: { zh: '编辑', en: 'Edit' },
  retry: { zh: '重试', en: 'Retry' },
  close: { zh: '关闭', en: 'Close' },
} as const satisfies Record<string, Record<Lang, string>>

export type I18nKey = keyof typeof DICT

export function t(lang: Lang, key: I18nKey): string {
  return DICT[key][lang]
}
