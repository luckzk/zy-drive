// Export the hand-drawn logo.svg to PNGs with headless Chromium
// (no rsvg-convert / ImageMagick / cairosvg on this machine).
// The SVG markup is inlined into the page (a file:// <img> from an
// about:blank page does not load reliably), then screenshotted with a
// transparent background.
//   - frontend/public/logo.png: the logo at native aspect, 1024x723 (user-supplied artwork, 398:281, viewBox cropped per user).
//   - resources/icon.png: the app icon — 1024x1024 square canvas,
//     WHITE ROUNDED-RECT plate (824x824 at 100,100, radius 185,
//     Apple's Big Sur icon grid) on TRANSPARENT margins, logo
//     centred at 600x424. MUST stay square (a non-square source
//     gets stretched into the square .icns/Dock slot, squeezing
//     the cloud, 2026-12-19) and the plate MUST carry its own
//     rounded corners + transparent margin: macOS does not mask
//     .icns artwork, so the previous full-bleed white square
//     showed as a sharp-cornered white block in the Dock on both
//     macOS 26 and 14 (2026-12-23 user screenshot). White plate
//     chosen by the user 2026-12-23.
//   - resources/tray-icon.png: menu-bar icon, 64x64 square
//     (32x32pt @2x is mygo's stated ideal; 64px canvas with the
//     cloud at 60x42 keeps it legible), COLOUR cloud on
//     transparent background, not a template image: the
//     v0.73.6 black-silhouette template showed as a solid white
//     rectangle in the macOS 26 menu bar (2026-12-23).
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

// 2. icon.png — 1024x1024 transparent canvas, white rounded-rect
// plate 824x824 (100px margin, 185px radius), logo centred at
// 600x424 inside it. omitBackground keeps the margins and the
// corners outside the plate transparent — that transparency is
// what makes the Dock icon a rounded squircle like its
// neighbours instead of a sharp white square.
await page.setViewportSize({ width: 1024, height: 1024 })
await page.setContent(`<body style="margin:0;background:transparent;display:flex;align-items:center;justify-content:center;height:100vh"><div style="width:824px;height:824px;background:#ffffff;border-radius:185px;display:flex;align-items:center;justify-content:center">${svg.replace('<svg ', '<svg style="width:600px;height:424px;display:block" ')}</div></body>`)
await page.waitForTimeout(300)
await page.screenshot({ path: path.join(ROOT, 'resources/icon.png'), omitBackground: true })

// 3. tray-icon.png — 64x64 square canvas, colour cloud nearly
// full-bleed (60x42) on transparency so it stays readable at
// menu-bar size on light and dark bars.
await page.setViewportSize({ width: 64, height: 64 })
await page.setContent(`<body style="margin:0;background:transparent;display:flex;align-items:center;justify-content:center;height:100vh">${svg.replace('<svg ', '<svg style="width:60px;height:42px;display:block;" ')}</body>`)
await page.waitForTimeout(300)
await page.screenshot({ path: path.join(ROOT, 'resources/tray-icon.png'), omitBackground: true })

await browser.close()
console.log('wrote frontend/public/logo.png + resources/icon.png + resources/tray-icon.png')
