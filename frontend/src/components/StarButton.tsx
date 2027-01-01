// SPDX-License-Identifier: MIT
// StarButton — the favorite star (v0.32.0, demo page starBtn).
// One component for all three places that toggle a favorite with
// the same meaning: the file-table star column, the Inspector
// header actions, and the favorites page's cancel star. The
// filled star is currentColor at --ink (批3: hardcoded #111
// vanished in dark theme), never brand green — #56E16C on
// white is under 3:1, the icon minimum. The hollow
// star is currentColor (secondary text). The button stops its
// own click from selecting the row; callers in a table pass the
// row's stopPropagation through onClick if they need more.
import { IconStarFill, IconStarLine } from './icons'

export default function StarButton({
  faved,
  onToggle,
  size = 18,
}: {
  faved: boolean
  onToggle: () => void
  size?: number
}) {
  return (
    <button
      type="button"
      className={`star-btn${faved ? ' faved' : ''}`}
      aria-label={faved ? '取消收藏' : '收藏'}
      title={faved ? '取消收藏' : '收藏'}
      onClick={(e) => {
        e.stopPropagation()
        onToggle()
      }}
    >
      <IconStarLine size={size} />
      <IconStarFill size={size} />
    </button>
  )
}
