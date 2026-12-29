const STALE_MS = 30_000

// coalesce wraps an async refresh so at most one runs at a time. Triggers
// during a run collapse into a single trailing run after it finishes. A run
// older than STALE_MS is treated as hung: the next trigger starts a fresh
// run, and the hung run's late result must be dropped via isStale().
// cancel() stops any further runs (call on unmount).
export function coalesce(refresh: (isStale: () => boolean) => Promise<void>) {
  let gen = 0
  let inFlight = false
  let since = 0
  let pending = false
  let cancelled = false
  const run = async (): Promise<void> => {
    if (cancelled) return
    if (inFlight && Date.now() - since < STALE_MS) {
      pending = true
      return
    }
    const mine = ++gen
    inFlight = true
    since = Date.now()
    try {
      await refresh(() => mine !== gen || cancelled)
    } catch {
      // refresh owns its error handling; a throw must not wedge the gate.
    }
    if (mine !== gen) return
    inFlight = false
    if (pending) {
      pending = false
      void run()
    }
  }
  const trigger = () => { void run() }
  trigger.cancel = () => { cancelled = true }
  return trigger
}
