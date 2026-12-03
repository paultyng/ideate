import { test, expect, type Page } from '@playwright/test'
import * as fs from 'fs'
import * as path from 'path'
import { callBinding, cancelPendingReviews } from './backend'

// Invariant: after Submit/Cancel the URL is never /review. Target order:
// ?fromSession, the record's idea_slug+session, previous in-app screen, home.

const REPO_PATH = process.env.TEST_DIFF_REPO || process.cwd().replace('/frontend', '')
const REVIEWS_DIR = process.env.TEST_REVIEWS_DIR
  || path.join(process.env.IDEATE_CONFIG_DIR || path.join(REPO_PATH, '.ideate-dev'), 'reviews')
const base = process.env.TEST_DIFF_BASE || '35b9245'
const head = process.env.TEST_DIFF_HEAD || 'ae32bef'

const SLUG = 'return-idea'
const UUID = '00000000-0000-4000-8000-000000000001'
const SESSION_URL = new RegExp(`#/idea/${SLUG}/session/${UUID}$`)

type Kind = 'diff' | 'markdown'
const seeded: string[] = []

function seed(kind: Kind, withSession: boolean): string {
  const id = `playwright-return-${kind}-${Date.now()}-${Math.floor(Math.random() * 1e6)}`
  const common = {
    id, kind, status: 'pending', created: new Date().toISOString(),
    ...(withSession ? { idea_slug: SLUG, session: UUID } : {}),
  }
  const rec = kind === 'diff'
    ? { ...common, repo: REPO_PATH, base_commit: base, head_commit: head }
    : { ...common, markdown: { path: `/tmp/test/${id}.md`, original: '# Return\n' } }
  fs.mkdirSync(REVIEWS_DIR, { recursive: true, mode: 0o700 })
  fs.writeFileSync(path.join(REVIEWS_DIR, `${id}.json`), JSON.stringify(rec) + '\n', { mode: 0o600 })
  seeded.push(id)
  return id
}

function status(id: string): string {
  return JSON.parse(fs.readFileSync(path.join(REVIEWS_DIR, `${id}.json`), 'utf-8')).status
}

function reviewUrl(kind: Kind, id: string, extra = ''): string {
  return kind === 'diff'
    ? `/#/review?repo=${encodeURIComponent(REPO_PATH)}&base=${base}&head=${head}&reviewId=${id}${extra}`
    : `/#/review?reviewId=${id}${extra}`
}

const btn = (kind: Kind, action: 'submit' | 'cancel') =>
  `[data-testid="${kind === 'diff' ? 'review' : 'markdown-review'}-${action}-btn"]`

async function open(page: Page, kind: Kind, id: string, extra = '') {
  await page.goto(reviewUrl(kind, id, extra))
  await page.waitForSelector(btn(kind, 'submit'), { timeout: 15000 })
}

test.afterEach(async ({ page }) => {
  await cancelPendingReviews(page)
  for (const id of seeded.splice(0)) fs.rmSync(path.join(REVIEWS_DIR, `${id}.json`), { force: true })
})

for (const kind of ['diff', 'markdown'] as const) {
  for (const action of ['submit', 'cancel'] as const) {
    const done = action === 'submit' ? 'complete' : 'cancelled'

    test(`${kind} ${action} with fromSession returns to that session`, async ({ page }) => {
      const id = seed(kind, false)
      await open(page, kind, id, `&fromSession=${SLUG}:${UUID}`)
      await page.locator(btn(kind, action)).click()
      await expect(page).toHaveURL(SESSION_URL)
      expect(status(id)).toBe(done)
    })

    test(`${kind} ${action} uses the record's idea_slug and session`, async ({ page }) => {
      const id = seed(kind, true)
      await open(page, kind, id)
      await page.locator(btn(kind, action)).click()
      await expect(page).toHaveURL(SESSION_URL)
      expect(status(id)).toBe(done)
    })

    test(`${kind} ${action} without a session goes back to the previous screen`, async ({ page }) => {
      const id = seed(kind, false)
      await page.goto('/#/orchestrator')
      await expect(page).toHaveURL(/#\/orchestrator$/)
      // Reached by an in-app click on the chip, so history has a previous entry.
      await page.locator(`[data-testid="pending-review-chip"][data-review-id="${id}"]`).waitFor({ timeout: 5000 })
      await page.locator(`[data-testid="pending-review-chip"][data-review-id="${id}"]`).click()
      await page.waitForSelector(btn(kind, action), { timeout: 15000 })
      await page.locator(btn(kind, action)).click()
      await expect(page).toHaveURL(/#\/orchestrator$/)
      expect(status(id)).toBe(done)
    })

    test(`${kind} ${action} without a session or history goes home`, async ({ page }) => {
      const id = seed(kind, false)
      await open(page, kind, id)
      await page.locator(btn(kind, action)).click()
      await expect(page).toHaveURL(/#\/$/)
      expect(status(id)).toBe(done)
    })
  }
}

test('chip-hopping between reviews does not stack review history entries', async ({ page }) => {
  const a = seed('markdown', false)
  const b = seed('markdown', false)
  await page.goto('/#/orchestrator')
  const chip = (id: string) => page.locator(`[data-testid="pending-review-chip"][data-review-id="${id}"]`)
  await chip(a).click()
  await expect(page).toHaveURL(new RegExp(`reviewId=${a}`))
  await page.waitForSelector(btn('markdown', 'cancel'), { timeout: 15000 })
  await chip(b).click()
  await expect(page).toHaveURL(new RegExp(`reviewId=${b}`))
  // B's own content, so Cancel cannot hit A's still-mounted view.
  await expect(page.locator(".markdown-review-toolbar-file")).toHaveText(`${b}.md`, { timeout: 15000 })
  await page.locator(btn('markdown', 'cancel')).click()
  await expect(page).toHaveURL(/#\/orchestrator$/)
  expect(status(b)).toBe('cancelled')
})

test('markdown cancel with unsaved edits: dismissing the confirm leaves the URL unchanged', async ({ page }) => {
  const id = seed('markdown', true)
  await open(page, 'markdown', id)
  const url = page.url()
  await page.locator('[data-testid="markdown-review-mode-toggle"]').click()
  await page.locator('[data-testid="markdown-review-source"]').fill('# Return\n\nedits\n')

  await page.locator(btn('markdown', 'cancel')).click()
  await page.locator('[data-testid="confirm-dialog-cancel"]').click()
  await expect(page.locator('[data-testid="confirm-dialog-cancel"]')).toHaveCount(0)
  expect(page.url()).toBe(url)
  expect(status(id)).toBe('pending')
  await callBinding(page, 'CancelReview', id)
})
