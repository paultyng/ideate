// coalesce wraps an async refresh so at most one runs at a time. Triggers
// during a run collapse into a single trailing run after it finishes.
export function coalesce(refresh: () => Promise<void>): () => void {
  let inFlight = false
  let pending = false
  const run = async (): Promise<void> => {
    if (inFlight) {
      pending = true
      return
    }
    inFlight = true
    try {
      await refresh()
    } catch {
      // refresh owns its error handling; a throw must not wedge the gate.
    } finally {
      inFlight = false
    }
    if (pending) {
      pending = false
      void run()
    }
  }
  return () => { void run() }
}
