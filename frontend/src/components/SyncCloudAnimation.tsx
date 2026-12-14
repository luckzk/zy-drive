// SPDX-License-Identifier: MIT
// SyncCloudAnimation (v0.72.45): user-supplied Dribbble reference
// redrawn as pure SVG + CSS (no video asset in the repo), refined
// to the reference's isometric look — black outlines everywhere,
// purple cloud with a white thickness rim and highlight, flat
// bottom; green badge as an isometric block (pale top, dark side)
// with black sync arrows spinning in its skewed front plane;
// folders with tab, white paper lining, side thickness, standing
// in a tray (pale-blue front face, purple side face, black
// interior) and flipping through front-to-back with a big lift
// and tilt; finally one file rises into the cloud, which squashes
// as it absorbs it. 4s loop: 3s of folder flipping, last 1s the
// file flies up. Keyframes live in tokens.css (.sca-*).
// Decorative only (aria-hidden); prefers-reduced-motion freezes
// it on the static scene, `paused` freezes it mid-cycle (task
// paused / waiting for delete confirmation).
const INK = '#141414'

// One isometric folder in local coords: front face is the
// parallelogram (0,0)-(38,-11)-(38,45)-(0,56); tab on the top
// edge, white paper peeking between back and front panels, and a
// darker thickness strip down the right edge.
function Folder({
  x,
  y,
  cls,
  back,
  front,
  side,
}: {
  x: number
  y: number
  cls: string
  back: string
  front: string
  side: string
}) {
  return (
    <g transform={`translate(${x} ${y})`}>
      <g className={`sca-folder ${cls}`} stroke={INK} strokeWidth="2" strokeLinejoin="round">
        {/* side thickness */}
        <polygon points="38,-11 45,-15 45,41 38,45" fill={side} />
        {/* back panel + tab */}
        <path d="M0,0 L3,-8 L21,-13 L26,-7 L38,-11 L38,45 L0,56 Z" fill={back} />
        {/* white paper lining */}
        <polygon points="6,-6 34,-14 34,16 6,24" fill="#ffffff" />
        <path d="M11,0 L29,-5 M11,7 L24,3" stroke="#cbd5e1" strokeWidth="2.5" strokeLinecap="round" fill="none" />
        {/* front panel */}
        <polygon points="0,13 38,2 38,45 0,56" fill={front} />
        <path d="M0,13 L38,2 L38,9 L0,20 Z" fill="#ffffff" opacity="0.25" stroke="none" />
      </g>
    </g>
  )
}

const CLOUD =
  'M182,88 C164,88 155,73 164,60 C170,50 182,45 191,49 C197,33 214,25 228,31 C240,21 258,25 265,39 C281,39 291,51 287,65 C284,79 275,88 262,88 Z'

export default function SyncCloudAnimation({
  size = 280,
  paused = false,
  className,
}: {
  size?: number
  paused?: boolean
  className?: string
}) {
  return (
    <svg
      className={`sca${paused ? ' sca-paused' : ''}${className ? ` ${className}` : ''}`}
      style={{ width: size, maxWidth: '100%', height: 'auto', display: 'block' }}
      viewBox="0 0 320 240"
      aria-hidden="true"
      focusable="false"
    >
      {/* light-blue ground */}
      <rect x="4" y="4" width="312" height="232" rx="28" fill="#dbeafe" />

      {/* purple cloud, upper right: white thickness rim behind,
          flat bottom, white highlight along the top bumps */}
      <g className="sca-cloud">
        <path d={CLOUD} transform="translate(7 5)" fill="#ffffff" stroke={INK} strokeWidth="2.5" strokeLinejoin="round" />
        <path d={CLOUD} fill="#7c4dff" stroke={INK} strokeWidth="2.5" strokeLinejoin="round" />
        <path
          d="M198,47 C207,34 223,29 235,35"
          fill="none"
          stroke="#ffffff"
          strokeWidth="5"
          strokeLinecap="round"
        />
        <path d="M248,38 C256,34 264,38 267,45" fill="none" stroke="#ffffff" strokeWidth="4" strokeLinecap="round" />
      </g>

      {/* green isometric badge, upper left: pale top face, dark
          side face, lime front plane skewed like the reference;
          black sync arrows spin inside that plane */}
      <g transform="translate(64 66)">
        <g className="sca-tile">
          <g transform="skewY(-10)">
            {/* side + top faces of the block */}
            <polygon points="29,-29 38,-36 38,22 29,29" fill="#3f9e2c" stroke={INK} strokeWidth="2.5" strokeLinejoin="round" />
            <polygon points="-29,-29 -20,-36 38,-36 29,-29" fill="#c6f59b" stroke={INK} strokeWidth="2.5" strokeLinejoin="round" />
            <rect x="-29" y="-29" width="58" height="58" rx="13" fill="#8ee63a" stroke={INK} strokeWidth="2.5" />
            <g className="sca-arrows">
              <g stroke={INK} strokeWidth="4.5" strokeLinecap="round" fill="none">
                <path d="M-15,-7 A16.5,16.5 0 0,1 15,-7" />
                <path d="M15,7 A16.5,16.5 0 0,1 -15,7" />
              </g>
              <g fill={INK}>
                <path d="M15,-17 L24,-5 L11,-2 Z" />
                <path d="M-15,17 L-24,5 L-11,2 Z" />
              </g>
            </g>
          </g>
        </g>
      </g>

      {/* ground shadow */}
      <ellipse cx="152" cy="222" rx="100" ry="9" fill="#bcd6f7" />

      {/* tray interior (black) behind the folders */}
      <polygon
        points="70,186 150,162 228,124 148,148"
        fill="#1f2937"
        stroke={INK}
        strokeWidth="2.5"
        strokeLinejoin="round"
      />
      <polygon points="84,182 150,163 212,133 146,152" fill="#111827" />

      {/* folders back-to-front: mint / pink / blue / green */}
      <Folder x={158} y={102} cls="sca-folder-d" back="#34d399" front="#6ee7b7" side="#059669" />
      <Folder x={134} y={114} cls="sca-folder-c" back="#fb7185" front="#fda4af" side="#e11d48" />
      <Folder x={110} y={126} cls="sca-folder-b" back="#60a5fa" front="#93c5fd" side="#2563eb" />
      <Folder x={86} y={138} cls="sca-folder-a" back="#4ade80" front="#86efac" side="#16a34a" />

      {/* the file that finally rises into the cloud */}
      <g transform="translate(198 126)">
        <g className="sca-file" stroke={INK} strokeWidth="2" strokeLinejoin="round">
          <path d="M-15,-21 L6,-21 L16,-11 L16,22 L-15,22 Z" fill="#ffffff" />
          <path d="M6,-21 L6,-11 L16,-11" fill="#e2e8f0" />
          <path d="M-9,-4 L10,-4 M-9,3 L10,3 M-9,10 L4,10" stroke="#94a3b8" strokeWidth="2.5" strokeLinecap="round" fill="none" />
        </g>
      </g>

      {/* tray front faces occlude folder bottoms: pale-blue front,
          purple side, black outlines */}
      <polygon
        points="70,186 150,162 150,190 70,214"
        fill="#bae6fd"
        stroke={INK}
        strokeWidth="2.5"
        strokeLinejoin="round"
      />
      <polygon
        points="150,162 228,124 228,152 150,190"
        fill="#7c4dff"
        stroke={INK}
        strokeWidth="2.5"
        strokeLinejoin="round"
      />
      <path d="M70,186 L150,162 L228,124" fill="none" stroke="#ffffff" strokeWidth="3" strokeLinecap="round" opacity="0.55" />
    </svg>
  )
}
