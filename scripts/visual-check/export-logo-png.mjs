// Export the hand-drawn logo.svg to PNGs with headless Chromium
// (no rsvg-convert / ImageMagick / cairosvg on this machine).
// The SVG markup is inlined into the page (a file:// <img> from an
// about:blank page does not load reliably), then screenshotted with a
// transparent background.
//   - frontend/public/logo.png: the logo at native aspect, 1024x723 (user-supplied artwork, 398:281, viewBox cropped per user).
//   - resources/icon.png: the app icon — 1024x1024 FULLY
//     TRANSPARENT canvas, green cloud only (the user's own
//     green-cloud-icon.svg artwork, frontend/public/logo.svg),
//     centred at 824x582 (Apple grid width, 100px side margins).
//     No background plate: the white-plate scheme was dropped by
//     the user 2026-12-23 ("图标就用只有绿云的，不要白色底板").
//     MUST stay square: a non-square source gets stretched into
//     the square .icns/Dock slot, squeezing the cloud
//     (2026-12-19 user screenshot).
//   - resources/tray-icon.png: menu-bar icon, 144x102 canvas
//     with the cloud nearly full-bleed (140x99), COLOUR cloud
//     on transparent background, not a template image: the
//     v0.73.6 black-silhouette template showed as a solid white
//     rectangle in the macOS 26 menu bar (2026-12-23). NOT
//     square: the old 64x64 canvas squeezed the wide cloud to
//     ~12pt tall at 18pt display size and read as a cropped
//     plate icon (2026-12-24 user screenshot); the shell now
//     displays it 25.5x18pt (18pt tall, width by cloud aspect).
// Both are rendered from frontend/public/logo.svg, never from the
// webp reference image.
import { chromium } from 'playwright-core'
import { readFileSync, existsSync } from 'node:fs'
import path from 'node:path'

const ROOT = path.resolve(path.dirname(new URL(import.meta.url).pathname), '..', '..')
const CHROMIUM = existsSync(path.join(ROOT, 'scripts/visual-check/.chromium/chrome-linux64/chrome'))
  ? path.join(ROOT, 'scripts/visual-check/.chromium/chrome-linux64/chrome')
  : '/opt/meta-chromium/chrome'

const svg = readFileSync(path.join(ROOT, 'frontend/public/logo.svg'), 'utf8')
const browser = await chromium.launch({ executablePath: CHROMIUM, args: ['--no-sandbox', '--force-color-profile=srgb'] })
const page = await browser.newPage({ viewport: { width: 1024, height: 723 } })

// 1. logo.png — native 398:281 aspect at 1024 wide.
await page.setViewportSize({ width: 1024, height: 723 })
await page.setContent(`<body style="margin:0;background:transparent">${svg.replace('<svg ', '<svg style="width:1024px;height:723px;display:block" ')}</body>`)
await page.waitForTimeout(300)
await page.screenshot({ path: path.join(ROOT, 'frontend/public/logo.png'), omitBackground: true })

// 2. icon.png — 1024x1024 transparent canvas, green cloud only,
// centred at 824x582 (398:281 aspect). omitBackground keeps the
// whole canvas outside the cloud transparent — no plate.
await page.setViewportSize({ width: 1024, height: 1024 })
await page.setContent(`<body style="margin:0;background:transparent;display:flex;align-items:center;justify-content:center;height:100vh">${svg.replace('<svg ', '<svg style="width:824px;height:582px;display:block" ')}</body>`)
await page.waitForTimeout(300)
await page.screenshot({ path: path.join(ROOT, 'resources/icon.png'), omitBackground: true })

// 3. tray-icon.png — 144x102 canvas (cloud aspect, not square),
// colour cloud nearly full-bleed (140x99) on transparency so it
// stays readable at menu-bar size on light and dark bars.
await page.setViewportSize({ width: 144, height: 102 })
await page.setContent(`<body style="margin:0;background:transparent;display:flex;align-items:center;justify-content:center;height:100vh">${svg.replace('<svg ', '<svg style="width:140px;height:99px;display:block;" ')}</body>`)
await page.waitForTimeout(300)
await page.screenshot({ path: path.join(ROOT, 'resources/tray-icon.png'), omitBackground: true })

await browser.close()
console.log('wrote frontend/public/logo.png + resources/icon.png + resources/tray-icon.png')
