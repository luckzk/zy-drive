// SPDX-License-Identifier: MIT
import type { Dispatch, SetStateAction } from 'react'
import type { ProviderKind } from '../../lib/sharepoint'
import type { WizardStep } from './providers'
import { BrandLogo, IconCheck } from '../icons'
import { PROVIDERS } from './providers'

export function ProviderGrid({
  provider,
  setProvider,
  step,
  setStep,
  requestClose,
}: {
  provider: ProviderKind | null
  setProvider: Dispatch<SetStateAction<ProviderKind | null>>
  step: WizardStep
  setStep: Dispatch<SetStateAction<WizardStep>>
  requestClose: () => void
}) {
  return (
          <>
            {/* The grid lives in .dialog-body: it scrolls on its
                own, the footer stays fixed below it, so the last
                row is never covered by the button bar. */}
            <div className="dialog-body">
            {/* Prototype Demo v8 .pickgrid: two-column grid of big-logo
                cards (32px brand logo + name + one-line sub), the
                whole card clickable; selected = brand-green border +
                pale green fill (.pick.on). Not the old small list
                rows with a "选择" button. No "推荐" badge and no
                grouping in the prototype, so none here either. */}
            <div className="provider-grid">
              {PROVIDERS.map((p) => (
                <button
                  key={p.kind}
                  type="button"
                  className={`provider-card${provider === p.kind ? ' selected' : ''}`}
                  aria-pressed={provider === p.kind}
                  onClick={() => p.available && setProvider(p.kind)}
                >
                  <BrandLogo provider={p.kind} size={32} />
                  <span style={{ flex: 1, minWidth: 0 }}>
                    <span className="provider-name">{p.name}</span>
                    <span className="provider-sub" style={{ display: 'block' }}>
                      {p.sub}
                    </span>
                    <span className="provider-sub" style={{ display: 'block' }}>
                      {p.desc}
                    </span>
                  </span>
                  {provider === p.kind && (
                    <span className="provider-check" aria-label="已选">
                      <IconCheck />
                    </span>
                  )}
                </button>
              ))}
            </div>
            </div>
            <div className="dialog-actions">
              <button className="btn" onClick={requestClose}>
                取消
              </button>
              <button className="btn-primary" disabled={!provider} onClick={() => setStep(2)}>
                下一步
              </button>
            </div>
          </>
  )
}
