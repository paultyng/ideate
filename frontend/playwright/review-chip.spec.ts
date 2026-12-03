import { test, expect, type Page } from '@playwright/test'
import * as fs from 'fs'
import * as os from 'os'
import * as path from 'path'
import { callBinding, cancelPendingReviews, delayResultOnce, delayedResult, waitForDelayedResult } from './backend'

// fbdb36c7: the pending-review chip must leave the bottom bar once its
// review is submitted or cancelled, without waiting for the 30s poll.
//
// Invariant: after any review:changed, the chip set equals the backend's
// pending set. The chip is checked visible before the action so a bar that
// never rendered cannot pass vacuously.

const REPO_PATH = process.env.TEST_DIFF_REPO || process.cwd().replace('/frontend', '')
const REVIEWS_DIR = process.env.TEST_REVIEWS_DIR
  || path.join(process.env.IDEATE_CONFIG_DIR || path.join(REPO_PATH, '.ideate-dev'), 'reviews')
const base = process.env.TEST_DIFF_BASE || '35b9245'
const head = process.env.TEST_DIFF_HEAD || 'ae32bef'

const seeded: string[] = []

test.afterEach(() => {
  for (const id of seeded.splice(0)) fs.rmSync(path.join(REVIEWS_DIR, `${id}.json`), { force: true })
})

async function newMarkdownReview(page: Page): Promise<string> {
  const f = path.join(os.tmpdir(), `ideate-chip-${Date.now()}-${Math.floor(Math.random() * 1e6)}.md`)
  await fs.promises.writeFile(f, '# Chip\n\nbody\n')
  // Real binding so review:changed fires, same as production.
  return (await callBinding<{ id: string }>(page, 'RequestMarkdownReview', f, '')).id
}

// The binding set has no diff-review creator, so seed the record on disk and
// reload; the bar's mount-time fetch picks it up and the later
// Submit/Cancel binding call emits review:changed.
async function newDiffReview(page: Page): Promise<string> {
  const id = `playwright-chip-diff-${Date.now()}`
  fs.mkdirSync(REVIEWS_DIR, { recursive: true, mode: 0o700 })
  fs.writeFileSync(path.join(REVIEWS_DIR, `${id}.json`), JSON.stringify({
    id, kind: 'diff', repo: REPO_PATH, base_commit: base, head_commit: head,
    status: 'pending', created: new Date().toISOString(),
  }) + '\n', { mode: 0o600 })
  seeded.push(id)
  await page.reload()
  return id
}

for (const kind of ['markdown', 'diff'] as const) {
  for (const action of ['submit', 'cancel'] as const) {
    test(`${kind} ${action} removes the pending chip`, async ({ page }) => {
      await page.goto('/#/')
      await cancelPendingReviews(page)
      const id = kind === 'markdown' ? await newMarkdownReview(page) : await newDiffReview(page)
      const chip = page.locator(`[data-testid="pending-review-chip"][data-review-id="${id}"]`)
      await expect(chip).toBeVisible({ timeout: 5000 })

      await chip.click()
      const btn = page.locator(`[data-testid="${kind === 'markdown' ? 'markdown-review' : 'review'}-${action}-btn"]`)
      await btn.waitFor({ timeout: 15000 })
      await btn.click()

      await expect(page.locator('[data-testid="pending-review-chip"]')).toHaveCount(0, { timeout: 2000 })
      const pending = await callBinding<Array<{ id: string }>>(page, 'ListPendingReviews')
      expect((pending ?? []).map((r) => r.id)).not.toContain(id)
    })
  }
}

// Invariant: an older ListPendingReviews response never overwrites a newer one.
test('stale pending list arriving late does not resurrect a cancelled chip', async ({ page }) => {
  await page.goto('/#/')
  await cancelPendingReviews(page)
  const r1 = await newMarkdownReview(page)
  await expect(page.locator(`[data-review-id="${r1}"]`)).toBeVisible({ timeout: 5000 })
  // Disk-seeded, so it creates no event and only shows up in later snapshots.
  const r2 = `playwright-chip-stale-${Date.now()}`
  seeded.push(r2)
  fs.writeFileSync(path.join(REVIEWS_DIR, `${r2}.json`), JSON.stringify({
    id: r2, kind: 'diff', repo: REPO_PATH, base_commit: base, head_commit: head,
    status: 'pending', created: new Date().toISOString(),
  }) + '\n', { mode: 0o600 })

  // Cancelling r1 refreshes with snapshot [r2], delivered 1.5s late.
  await delayResultOnce(page, 'ListPendingReviews', 1500)
  await callBinding(page, 'CancelReview', r1)
  await waitForDelayedResult(page)
  // Cancelling r2 refreshes with snapshot [], delivered immediately.
  await callBinding(page, 'CancelReview', r2)

  await expect(page.locator('[data-testid="pending-review-chip"]')).toHaveCount(0, { timeout: 3000 })
  // The held-back snapshot must have contained r2, or the race is vacuous.
  await page.waitForTimeout(2000)
  expect((await delayedResult<Array<{ id: string }>>(page)).map((r) => r.id)).toContain(r2)
  await expect(page.locator('[data-testid="pending-review-chip"]')).toHaveCount(0)
})
