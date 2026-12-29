import { test, expect, type Page } from '@playwright/test'
import {
  stopAllRunningSessions,
  waitForAgentReady,
} from './ptyCapture'
import { evalTerminals, getMountedSessionId } from './backend'

async function createIdea(page: Page, name: string): Promise<string> {
  await page.goto('/#/idea/new')
  await page.fill('input[type="text"]', name)
  await page.selectOption('.idea-form select', 'active')
  await page.click('button[type="submit"]')
  await expect(page.locator('.idea-detail-name')).toHaveText(name)
  return page.url().split('/idea/')[1].split('/')[0].split('?')[0]
}

async function startSession(page: Page, slug: string): Promise<string> {
  await page.goto(`/#/idea/${slug}/session/new`)
  await page.selectOption('.session-start select', 'testagent')
  await page.click('button:has-text("Start Session")')
  await page.waitForSelector('.xterm-screen', { timeout: 10000 })
  const uuid = await getMountedSessionId(page)
  await waitForAgentReady(page, uuid)
  return uuid
}

// Counts live (not lost) WebGL canvases in the terminal. Serialized into the
// page, so it MUST NOT close over outer variables.
const liveWebglCanvases = () => {
  let live = 0
  let total = 0
  document.querySelectorAll('.xterm canvas').forEach((c) => {
    const canvas = c as HTMLCanvasElement
    const gl = canvas.getContext('webgl2') as WebGL2RenderingContext | null
    if (!gl) return
    total++
    if (!gl.isContextLost()) live++
  })
  return { live, total }
}

// Known wails dev ipc.js noise thrown on load, unrelated to the terminal.
const KNOWN_NOISE = "Cannot read properties of null (reading 'nodes')"

function collectErrors(page: Page): Error[] {
  const errors: Error[] = []
  page.on('pageerror', (e) => { if (!e.message.includes(KNOWN_NOISE)) errors.push(e) })
  return errors
}

// Starts a session; fails on CI / skips locally when WebGL is unavailable.
async function startWebglSession(page: Page, name: string): Promise<string> {
  const slug = await createIdea(page, name)
  const uuid = await startSession(page, slug)
  const { total } = await page.evaluate(liveWebglCanvases)
  if (total === 0) {
    expect(process.env.CI, 'WebGL unavailable on CI').toBeFalsy()
    test.skip(true, 'WebGL unavailable in this headless browser')
  }
  return uuid
}

// Loses the first live WebGL context without restoring it; xterm fires
// onContextLoss after 3000ms unrestored.
async function loseLiveContext(page: Page) {
  const lost = await page.evaluate(() => {
    for (const c of Array.from(document.querySelectorAll('.xterm canvas'))) {
      const gl = (c as HTMLCanvasElement).getContext('webgl2') as WebGL2RenderingContext | null
      const ext = gl?.getExtension('WEBGL_lose_context')
      if (gl && ext && !gl.isContextLost()) {
        ext.loseContext()
        return true
      }
    }
    return false
  })
  expect(lost).toBe(true)
}

async function installClearSpy(page: Page, uuid: string) {
  await evalTerminals(page, (reg, id: string) => {
    const term = reg![id]
    const w = window as unknown as { __atlasClears: number }
    w.__atlasClears = 0
    const orig = term.clearTextureAtlas.bind(term)
    term.clearTextureAtlas = () => {
      w.__atlasClears++
      orig()
    }
  }, uuid)
}

const atlasClears = (page: Page) =>
  page.evaluate(() => (window as unknown as { __atlasClears: number }).__atlasClears)

test.describe('Terminal WebGL renderer recovery', () => {
  test.afterEach(async ({ page }) => {
    await stopAllRunningSessions(page)
  })

  test('recovers after repeated context loss without leaking canvases', async ({ page }) => {
    const errors = collectErrors(page)
    await startWebglSession(page, 'webgl-loss')

    for (let round = 0; round < 2; round++) {
      await loseLiveContext(page)
      await expect
        .poll(() => page.evaluate(liveWebglCanvases), { timeout: 10_000 })
        .toEqual({ live: 1, total: 1 })
    }
    expect(errors).toEqual([])
  })

  test('stops reloading after 3 losses within 60s and keeps rendering', async ({ page }) => {
    const errors = collectErrors(page)
    const uuid = await startWebglSession(page, 'webgl-cap')

    for (let round = 0; round < 2; round++) {
      await loseLiveContext(page)
      await expect
        .poll(() => page.evaluate(liveWebglCanvases), { timeout: 10_000 })
        .toEqual({ live: 1, total: 1 })
    }
    await loseLiveContext(page)
    await expect
      .poll(() => page.evaluate(liveWebglCanvases), { timeout: 10_000 })
      .toEqual({ live: 0, total: 0 })
    // No late reload.
    await page.waitForTimeout(1500)
    expect(await page.evaluate(liveWebglCanvases)).toEqual({ live: 0, total: 0 })

    const hasText = await evalTerminals(page, (reg, id: string) => {
      const buf = reg![id].buffer.active
      for (let i = 0; i < buf.length; i++) {
        if (buf.getLine(i)?.translateToString(true).trim()) return true
      }
      return false
    }, uuid)
    expect(hasText).toBe(true)
    await expect(page.locator('.xterm-screen')).toBeVisible()
    expect(errors).toEqual([])
  })

  test('clears texture atlas once on visible, not on hidden', async ({ page }) => {
    const uuid = await startWebglSession(page, 'webgl-visibility')
    await installClearSpy(page, uuid)

    const fire = (state: string) =>
      page.evaluate((s) => {
        Object.defineProperty(document, 'visibilityState', { value: s, configurable: true })
        document.dispatchEvent(new Event('visibilitychange'))
      }, state)

    await fire('hidden')
    expect(await atlasClears(page)).toBe(0)
    await fire('visible')
    expect(await atlasClears(page)).toBe(1)
  })

  test('clears texture atlas once on window focus', async ({ page }) => {
    const uuid = await startWebglSession(page, 'webgl-focus')
    await installClearSpy(page, uuid)

    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    expect(await atlasClears(page)).toBe(1)
  })
})
