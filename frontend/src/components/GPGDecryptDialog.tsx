// SPDX-License-Identifier: MIT
// GPGDecryptDialog — 解密对话框（v0.69.0），远程解密下载与
// 本地文件解密共用。流程按人类操作模拟：打开先逐个识别文件
// 是加密给谁的（inspectGPG 只读文件头），自动对上钥匙——
// 正常情况下用户什么都不用选，只输一次密码、确认保存位置。
// 多把钥匙都对得上才给下拉（预选默认/最近用过的）；对不上
// 就地导入私钥再重新识别，不用关对话框去设置页；匿名收件人
// 让用户从全部钥匙里选（预选默认钥匙）；对称加密输文件密码。
// 同一把钥匙多个文件只输一次密码。密码错留在对话框内重试。
// 本地模式同样 inspect（mountID 传空、ref 是本地路径），
// 自动匹配与远程一致；已解好的文件重试时不会重复解。
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import type { GPGInspectResult, GPGKeyInfo } from '../rpc'
import { api, friendlyError } from '../api/client'
import {
  REMEMBER_OPTIONS,
  decryptedName,
  describeGPGImport,
  gpgKeyDisplay,
  gpgKeyOptionLabel,
  gpgKeyTail,
  preferredGPGKeyId,
} from '../lib/gpg'
import SearchableSelect from './SearchableSelect'
import Segmented from './Segmented'
import { useClosing } from './motion'
import { IconKey, IconLock, IconUnlock } from './icons'
import Dialog from './Dialog'

export interface GPGDecryptFile {
  /** 远程：nodeKey(ref)；本地：绝对路径 */
  ref: string
  name: string
}

const SYMMETRIC = '__symmetric__'

interface Row {
  file: GPGDecryptFile
  inspect: GPGInspectResult | null
  inspectError: string | null
  /** 选中的钥匙 id，或 SYMMETRIC，或 ''（没对上） */
  keyId: string
}

export default function GPGDecryptDialog({
  mode,
  mountId,
  files,
  defaultDestDir,
  onClose,
  onToast,
  onDone,
}: {
  mode: 'remote' | 'local'
  mountId?: string
  files: GPGDecryptFile[]
  defaultDestDir?: string
  onClose: () => void
  onToast?: (message: string, tone?: 'ok' | 'error') => void
  /** 远程解密已入队后回调（清掉文件列表的已选集合） */
  onDone?: () => void
}) {
  const [keys, setKeys] = useState<GPGKeyInfo[]>([])
  const [rows, setRows] = useState<Row[]>(() =>
    files.map((file) => ({ file, inspect: null, inspectError: null, keyId: '' })),
  )
  const [loading, setLoading] = useState(true)
  const [inspectingAt, setInspectingAt] = useState(0)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [destDir, setDestDir] = useState(defaultDestDir ?? '')
  // 自动带出的默认保存文件夹不算草稿（74：远程解密没填任
  // 何东西取消也误报 dirty，就是自动填充与空串比对的锅）。
  const [initialDestDir, setInitialDestDir] = useState(defaultDestDir ?? '')
  const [passphrases, setPassphrases] = useState<Record<string, string>>({})
  const [remember, setRemember] = useState<Record<string, string>>({})
  const [symPass, setSymPass] = useState<Record<string, string>>({})
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [importBusy, setImportBusy] = useState(false)
  const [pasteOpen, setPasteOpen] = useState(false)
  const [pasteText, setPasteText] = useState('')
  // 本地模式已解好的文件（ref 集合）：密码错重试时不重复解。
  const [localDone, setLocalDone] = useState<Set<string>>(new Set())
  const [closing, requestClose] = useClosing(onClose)
  const aliveRef = useRef(true)
  useEffect(() => {
    aliveRef.current = true
    return () => {
      aliveRef.current = false
    }
  }, [])

  const keyById = useMemo(() => new Map(keys.map((k) => [k.id, k])), [keys])

  // 识别 + 自动选钥。远程逐个 inspect（每个要读一次文件头，
  // 串行不 hammer 网盘，进度写在对话框里）；本地只拉钥匙表。
  const loadAll = useCallback(async () => {
    setLoading(true)
    setLoadError(null)
    try {
      const ks = await api.listGPGKeys()
      if (!aliveRef.current) return
      setKeys(ks)
      const next: Row[] = []
      for (let i = 0; i < files.length; i++) {
        setInspectingAt(i + 1)
        const file = files[i]
        try {
          const inspect = await api.inspectGPG(mountId ?? '', file.ref)
          const matched = (inspect.matchedKeyIds ?? []).filter((id) => ks.some((k) => k.id === id))
          let keyId = ''
          if (inspect.symmetric) keyId = SYMMETRIC
          else if (matched.length > 0) keyId = preferredGPGKeyId(ks, matched)
          else if (inspect.anonymous) keyId = preferredGPGKeyId(ks, ks.map((k) => k.id))
          next.push({ file, inspect, inspectError: null, keyId })
        } catch (e) {
          next.push({ file, inspect: null, inspectError: friendlyError(e), keyId: '' })
        }
        if (!aliveRef.current) return
        // 识别一个显示一个，不等全部识别完才出界面。
        setRows([...next, ...files.slice(i + 1).map((f) => ({ file: f, inspect: null, inspectError: null, keyId: '' }))])
      }
    } catch (e) {
      if (aliveRef.current) setLoadError(friendlyError(e))
    } finally {
      if (aliveRef.current) setLoading(false)
    }
    // files/mountId 打开对话框时就定死，不随渲染变。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mode])

  useEffect(() => {
    void loadAll()
  }, [loadAll])

  // 目标文件夹默认 settings.downloadDir（调用方没传时自己读）。
  useEffect(() => {
    if (defaultDestDir) return
    let alive = true
    api
      .getSettings()
      .then((s) => {
        if (alive && s?.downloadDir) {
          setDestDir((cur) => cur || s.downloadDir)
          setInitialDestDir((cur) => cur || s.downloadDir)
        }
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [defaultDestDir])

  const pickDestDir = async () => {
    try {
      const picked = await api.pickFolders()
      if (picked.length > 0) {
        setDestDir(picked[0])
        setError(null)
      }
    } catch (e) {
      setError(friendlyError(e))
    }
  }

  // 就地导入私钥（文件或粘贴）：导完重新识别，用户不用离开
  // 这个对话框。跳过原因逐条 error Toast（不自动消失）。
  const reportImport = async (run: () => Promise<{ ok: string | null; skipped: string[] }>) => {
    setImportBusy(true)
    setError(null)
    try {
      const { ok, skipped } = await run()
      if (ok) onToast?.(ok)
      skipped.forEach((reason) => onToast?.(`有一把钥匙没导入：${reason}`, 'error'))
      if (!ok && skipped.length === 0) onToast?.('没有导入任何私钥：文件里可能没有私钥。', 'error')
      setPasteOpen(false)
      setPasteText('')
      await loadAll()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setImportBusy(false)
    }
  }

  const importFromFile = async () => {
    let paths: string[] = []
    try {
      paths = await api.pickFiles()
    } catch (e) {
      setError(friendlyError(e))
      return
    }
    if (paths.length === 0) return
    await reportImport(async () => {
      const results = []
      for (const path of paths) results.push(await api.importGPGKeyFile(path))
      return describeGPGImport(results)
    })
  }

  const importFromText = async () => {
    if (!pasteText.trim()) {
      setError('先把私钥文本粘贴进来（-----BEGIN PGP PRIVATE KEY BLOCK----- 开头的那段）。')
      return
    }
    await reportImport(async () => describeGPGImport([await api.importGPGKeyText(pasteText)]))
  }

  const setRowKey = (idx: number, keyId: string) =>
    setRows((prev) => prev.map((r, i) => (i === idx ? { ...r, keyId } : r)))

  // 需要输密码的钥匙（选中了、未解锁、带密码）：一把钥匙一处，
  // 多个文件共用只输一次。
  const keysNeedingPass = useMemo(() => {
    const ids = new Set<string>()
    rows.forEach((r) => {
      if (r.keyId && r.keyId !== SYMMETRIC) {
        const k = keyById.get(r.keyId)
        if (k && k.hasPassphrase && !k.unlocked) ids.add(k.id)
      }
    })
    return [...ids].map((id) => keyById.get(id)).filter((k): k is GPGKeyInfo => !!k)
  }, [rows, keyById])

  const readyRows = rows.filter((r) => r.keyId !== '' && !localDone.has(r.file.ref))
  const unmatchedRows = rows.filter((r) => r.keyId === '' && !r.inspectError)
  const inspectFailedRows = rows.filter((r) => r.inspectError)

  const validate = (): string | null => {
    if (!destDir.trim()) return '先选一个保存文件夹：解密后的文件放那里。'
    if (readyRows.length === 0) return '还没有能解密的文件：先导入对应的私钥，或给文件选一把钥匙。'
    for (const k of keysNeedingPass) {
      if (!(passphrases[k.id] ?? '')) return `请输入「${gpgKeyDisplay(k)}」的私钥密码。`
    }
    for (const r of readyRows) {
      if (r.keyId === SYMMETRIC && !(symPass[r.file.ref] ?? '')) {
        return `「${r.file.name}」是对称加密的，请输入这个文件的密码。`
      }
    }
    return null
  }

  const passphraseFor = (keyId: string): { passphrase: string; rememberMinutes: number } => {
    const k = keyById.get(keyId)
    if (!k || !k.hasPassphrase || k.unlocked) return { passphrase: '', rememberMinutes: 0 }
    return {
      passphrase: passphrases[keyId] ?? '',
      rememberMinutes: parseInt(remember[keyId] ?? '15', 10),
    }
  }

  const submitRemote = async () => {
    const items = readyRows.map((r) => {
      if (r.keyId === SYMMETRIC) {
        return { ref: r.file.ref, keyId: '', passphrase: symPass[r.file.ref] ?? '', rememberMinutes: 0 }
      }
      const { passphrase, rememberMinutes } = passphraseFor(r.keyId)
      return { ref: r.file.ref, keyId: r.keyId, passphrase, rememberMinutes }
    })
    const res = await api.decryptDownload(mountId ?? '', items, destDir.trim())
    if (!res) throw new Error('解密下载没有返回结果。')
    const queued = res.transfers?.length ?? 0
    onToast?.(`已把 ${queued} 个文件加入解密下载队列，进度见右下角传输胶囊。`)
    ;(res.skipped ?? []).forEach((s) => onToast?.(`「${s.path}」没解密：${s.reason}`, 'error'))
    unmatchedRows.forEach((r) =>
      onToast?.(`「${r.file.name}」没解密：还没有导入它对应的私钥。`, 'error'),
    )
    inspectFailedRows.forEach((r) =>
      onToast?.(`「${r.file.name}」没解密：识别失败（${r.inspectError}）。`, 'error'),
    )
    onDone?.()
    requestClose()
  }

  const submitLocal = async () => {
    const done = new Set(localDone)
    const failures: string[] = []
    for (const r of readyRows) {
      try {
        const { passphrase, rememberMinutes } =
          r.keyId === SYMMETRIC
            ? { passphrase: symPass[r.file.ref] ?? '', rememberMinutes: 0 }
            : passphraseFor(r.keyId)
        const out = await api.decryptLocalFile(
          r.file.ref,
          destDir.trim(),
          r.keyId === SYMMETRIC ? '' : r.keyId,
          passphrase,
          rememberMinutes,
        )
        done.add(r.file.ref)
        onToast?.(`已解密到 ${out}。`)
      } catch (e) {
        failures.push(`「${r.file.name}」：${friendlyError(e)}`)
      }
    }
    setLocalDone(done)
    if (failures.length > 0) {
      // 错误留在对话框内：换钥匙/改密码后重试，已解好的不重复解。
      setError(failures.join('\n'))
      return
    }
    requestClose()
  }

  const submit = async () => {
    const problem = validate()
    if (problem) {
      setError(problem)
      return
    }
    setBusy(true)
    setError(null)
    try {
      if (mode === 'remote') await submitRemote()
      else await submitLocal()
    } catch (e) {
      // 密码错等错误留在对话框内可重试，不关对话框。
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  const keyOptions = (candidateIds: string[] | null) => {
    const pool = candidateIds ? keys.filter((k) => candidateIds.includes(k.id)) : keys
    return pool.map((k) => ({ value: k.id, label: gpgKeyOptionLabel(k) }))
  }

  const renderRow = (r: Row, idx: number) => {
    const inspect = r.inspect
    const matched = (inspect?.matchedKeyIds ?? []).filter((id) => keyById.has(id))
    const selected = r.keyId && r.keyId !== SYMMETRIC ? keyById.get(r.keyId) : undefined
    const done = localDone.has(r.file.ref)
    return (
      <div key={r.file.ref} className="agent-row" style={{ alignItems: 'flex-start' }}>
        <div className="agent-main">
          <div className="agent-name">
            <IconKey size={16} /> {r.file.name}
            {done && (
              <span className="badge badge-green" style={{ marginLeft: 8 }}>
                已解密
              </span>
            )}
          </div>
          <div className="agent-meta">解密后：{decryptedName(r.file.name)}</div>
          {r.inspectError ? (
            <div className="error-box" style={{ marginTop: 8, marginBottom: 0 }}>
              没能识别这个文件是加密给谁的：{r.inspectError}
            </div>
          ) : !inspect ? (
            <div className="agent-meta">正在识别收件人…</div>
          ) : inspect?.symmetric ? (
            <div style={{ marginTop: 8 }}>
              <div className="agent-meta" style={{ marginBottom: 6 }}>
                这个文件是对称加密的（只用密码，不用钥匙），输入它的密码：
              </div>
              <input
                className="input"
                type="password"
                autoComplete="off"
                aria-label={`「${r.file.name}」的文件密码`}
                placeholder="文件密码"
                value={symPass[r.file.ref] ?? ''}
                onChange={(e) => {
                  setSymPass((prev) => ({ ...prev, [r.file.ref]: e.target.value }))
                  setError(null)
                }}
              />
            </div>
          ) : matched.length === 1 && selected ? (
            <div className="agent-meta" style={{ marginTop: 4 }}>
              将用「{gpgKeyDisplay(selected)}」（尾号 {gpgKeyTail(selected.fingerprint || selected.id)}）解密
              {selected.unlocked ? '，这把钥匙已解锁。' : selected.hasPassphrase ? '，下面输一次密码就行。' : '，这把钥匙没有密码。'}
            </div>
          ) : matched.length > 1 ? (
            <div style={{ marginTop: 8 }}>
              <div className="agent-meta" style={{ marginBottom: 6 }}>
                有 {matched.length} 把钥匙都能解这个文件，已预选一把，可以改：
              </div>
              <SearchableSelect
                value={r.keyId}
                showLabel
                ariaLabel={`「${r.file.name}」用哪把钥匙`}
                options={keyOptions(matched)}
                onChange={(v) => {
                  if (matched.includes(v)) setRowKey(idx, v)
                }}
              />
            </div>
          ) : inspect?.anonymous ? (
            <div style={{ marginTop: 8 }}>
              <div className="agent-meta" style={{ marginBottom: 6 }}>
                '这个文件没写收件人（匿名收件人），看不出该用哪把钥匙，已预选默认钥匙，可以改：'
              </div>
              {keys.length === 0 ? (
                <div className="error-box" style={{ marginBottom: 0 }}>
                  还没有导入任何 GPG 私钥。导入后就能在这里选钥匙解密。
                </div>
              ) : (
                <SearchableSelect
                  value={r.keyId}
                  showLabel
                  ariaLabel={`「${r.file.name}」用哪把钥匙`}
                  options={keyOptions(null)}
                  onChange={(v) => {
                    if (v === SYMMETRIC || keyById.has(v)) setRowKey(idx, v)
                  }}
                />
              )}
            </div>
          ) : (
            <div className="error-box" style={{ marginTop: 8, marginBottom: 0 }}>
              这个文件是加密给尾号{' '}
              {(inspect?.recipientKeyIds ?? []).map((id) => gpgKeyTail(id)).join('、') || '未知'}{' '}
              的钥匙的，你还没导入这把私钥。导入后会自动对上，不用关这个窗口。
            </div>
          )}
        </div>
      </div>
    )
  }

  const needsImport = unmatchedRows.length > 0 || (keys.length === 0 && !loading)

  // 草稿护：已输私钥/文件密码、已粘贴私钥文本、改了保存
  // 文件夹或记住时长、本地已解好一部分等重试时，Esc/背景/
  // 取消先确认；自动选钥不算。导入/解密进行中不关。
  const dirty =
    Object.values(passphrases).some((v) => v !== '') ||
    Object.values(symPass).some((v) => v !== '') ||
    pasteText !== '' ||
    destDir !== initialDestDir ||
    Object.values(remember).some((v) => v !== '15') ||
    localDone.size > 0
  return createPortal(
    <Dialog
      closing={closing}
      busy={busy || importBusy}
      dirty={dirty}
      dirtyMessage="还没解密完，已输入的密码/已粘贴的私钥文本关掉就会清掉，要重新输入。"
      onClose={requestClose}
    >
      {(guardedClose) => (
      <div
        className={`dialog dialog-flex${closing ? ' closing' : ''}`}
        role="dialog"
        aria-label={mode === 'remote' ? '解密下载' : '解密本地文件'}
        onClick={(e) => e.stopPropagation()}
      >
        <h1>{mode === 'remote' ? '解密下载' : '解密本地文件'}</h1>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          {mode === 'remote'
            ? '下载时在本机解密，落到保存文件夹的就是明文，网盘上的密文不动。'
            : '在本机解密，解密后的文件放到保存文件夹，原文件不动。'}
        </p>
        <div className="dialog-body">
          {loadError && <div className="error-box">{loadError}</div>}
          {loading && mode === 'remote' && (
            <p className="muted" style={{ margin: '0 0 12px' }}>
              正在识别文件是加密给谁的（{inspectingAt}/{files.length}）…
            </p>
          )}
          {rows.map(renderRow)}

          {needsImport && !loading && (
            <div style={{ display: 'flex', gap: 8, marginTop: 12, flexWrap: 'wrap' }}>
              <button className="btn-primary" disabled={importBusy || busy} onClick={() => void importFromFile()}>
                {importBusy ? '导入中…' : '导入私钥文件'}
              </button>
              <button className="btn" disabled={importBusy || busy} onClick={() => setPasteOpen((v) => !v)}>
                粘贴导入
              </button>
            </div>
          )}
          {pasteOpen && (
            <div className="field" style={{ marginTop: 12 }}>
              <label>私钥文本</label>
              <textarea
                className="textarea"
                rows={6}
                autoComplete="off"
                placeholder="-----BEGIN PGP PRIVATE KEY BLOCK-----"
                value={pasteText}
                onChange={(e) => setPasteText(e.target.value)}
              />
              <div style={{ display: 'flex', gap: 8, marginTop: 8 }}>
                <button className="btn-primary" disabled={importBusy} onClick={() => void importFromText()}>
                  {importBusy ? '导入中…' : '导入这把私钥'}
                </button>
                <button className="btn" disabled={importBusy} onClick={() => setPasteOpen(false)}>
                  取消
                </button>
              </div>
            </div>
          )}

          {keysNeedingPass.map((k) => (
            <div key={k.id} className="field" style={{ marginTop: 16 }}>
              <label>
                <IconLock size={14} /> 「{gpgKeyDisplay(k)}」（尾号 {gpgKeyTail(k.fingerprint || k.id)}）的私钥密码
              </label>
              <input
                className="input"
                type="password"
                autoComplete="off"
                placeholder="私钥密码"
                value={passphrases[k.id] ?? ''}
                onChange={(e) => {
                  setPassphrases((prev) => ({ ...prev, [k.id]: e.target.value }))
                  setError(null)
                }}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') void submit()
                }}
              />
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginTop: 8 }}>
                <span className="muted" style={{ fontSize: 13 }}>
                  解锁后记住
                </span>
                <Segmented
                  ariaLabel={`「${gpgKeyDisplay(k)}」解锁记住时长`}
                  value={remember[k.id] ?? '15'}
                  onChange={(v) => setRemember((prev) => ({ ...prev, [k.id]: v }))}
                  options={REMEMBER_OPTIONS}
                />
              </div>
            </div>
          ))}
          {keysNeedingPass.length === 0 &&
            readyRows.some((r) => r.keyId !== SYMMETRIC && keyById.get(r.keyId)?.unlocked) && (
              <p className="muted" style={{ margin: '12px 0 0', fontSize: 13 }}>
                <IconUnlock size={14} /> 要用的钥匙已解锁，不用输密码。
              </p>
            )}

          <div className="field" style={{ marginTop: 16 }}>
            <label>保存到</label>
            <div style={{ display: 'flex', gap: 8 }}>
              <input
                className="input"
                value={destDir}
                onChange={(e) => {
                  setDestDir(e.target.value)
                  setError(null)
                }}
                placeholder="解密后的文件放这个文件夹"
              />
              <button className="btn" disabled={busy} onClick={() => void pickDestDir()}>
                选择…
              </button>
            </div>
          </div>

          {unmatchedRows.length > 0 && readyRows.length > 0 && (
            <p className="muted" style={{ margin: '0 0 12px', fontSize: 13 }}>
              有 {unmatchedRows.length} 个文件还没有对应钥匙，这次会跳过它们，先解其余 {readyRows.length} 个。
            </p>
          )}
          {error && (
            <div className="error-box" style={{ whiteSpace: 'pre-line' }}>
              {error}
            </div>
          )}
        </div>
        <div className="dialog-actions">
          <button className="btn" disabled={busy || importBusy} onClick={guardedClose}>
            取消
          </button>
          <button className="btn-primary" disabled={busy || loading} onClick={() => void submit()}>
            {busy
              ? mode === 'remote'
                ? '加入队列中…'
                : '解密中…'
              : mode === 'remote'
                ? `解密下载 ${readyRows.length} 个文件`
                : `解密 ${readyRows.length} 个文件`}
          </button>
        </div>
      </div>
      )}
    </Dialog>
    , document.body)
}
