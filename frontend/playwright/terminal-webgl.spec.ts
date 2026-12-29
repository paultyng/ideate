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

test.describe('Terminal WebGL renderer recovery', () => {
  test.afterEach(async ({ page }) => {
    await stopAllRunningSessions(page)
  })

  test('recovers after repeated context loss', async ({ page }) => {
    const errors: Error[] = []
    page.on('pageerror', (e) => { if (!e.stack?.includes('/wails/ipc.js')) errors.push(e) })

    const slug = await createIdea(page, 'webgl-loss')
    await startSession(page, slug)

    const initial = await page.evaluate(liveWebglCanvases)
    test.skip(initial.total === 0, 'WebGL unavailable in this headless browser')

    for (let round = 0; round < 2; round++) {
      // Lose the current context without restoring; xterm fires onContextLoss
      // after 3000ms unrestored.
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

      await expect
        .poll(async () => (await page.evaluate(liveWebglCanvases)).live, { timeout: 10_000 })
        .toBe(1)
    }

    expect(errors).toEqual([])
  })

  test('clears texture atlas once on visible, not on hidden', async ({ page }) => {
    const slug = await createIdea(page, 'webgl-visibility')
    const uuid = await startSession(page, slug)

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

    const fire = (state: string) =>
      page.evaluate((s) => {
        Object.defineProperty(document, 'visibilityState', { value: s, configurable: true })
        document.dispatchEvent(new Event('visibilitychange'))
        return (window as unknown as { __atlasClears: number }).__atlasClears
      }, state)

    expect(await fire('hidden')).toBe(0)
    expect(await fire('visible')).toBe(1)
  })

  test('no error when the terminal unmounts after a context loss', async ({ page }) => {
    const errors: Error[] = []
    page.on('pageerror', (e) => { if (!e.stack?.includes('/wails/ipc.js')) errors.push(e) })

    const slug = await createIdea(page, 'webgl-unmount')
    const uuid = await startSession(page, slug)
    const initial = await page.evaluate(liveWebglCanvases)
    test.skip(initial.total === 0, 'WebGL unavailable in this headless browser')

    await page.evaluate(() => {
      for (const c of Array.from(document.querySelectorAll('.xterm canvas'))) {
        const gl = (c as HTMLCanvasElement).getContext('webgl2') as WebGL2RenderingContext | null
        gl?.getExtension('WEBGL_lose_context')?.loseContext()
      }
    })
    await page.evaluate(() => { window.location.hash = '/' })
    await expect.poll(() => evalTerminals(page, (reg, id: string) => Boolean(reg?.[id]), uuid)).toBe(false)
    await page.waitForTimeout(3500)
    expect(errors).toEqual([])
  })
})
