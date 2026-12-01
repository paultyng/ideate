import { useEffect, useState } from 'react'
import { subscribe, type BusySession } from '../lib/events'
import { ForceQuit } from '../lib/backend'

// CloseGuardDialog renders a modal when the backend blocks an app close
// because one or more sessions are non-idle. The user picks "Stop & Quit"
// (forceQuit → graceful Shutdown) or Cancel (dismiss; app stays open).
export default function CloseGuardDialog() {
  const [busy, setBusy] = useState<BusySession[] | null>(null)

  useEffect(() => {
    const cancel = subscribe('app:close-blocked', (sessions) => {
      if (sessions && sessions.length > 0) {
        setBusy(sessions)
      }
    })
    return () => { cancel() }
  }, [])

  if (!busy) return null

  const handleStopAndQuit = () => {
    setBusy(null)
    ForceQuit().catch(() => { /* shutting down anyway */ })
  }

  const handleCancel = () => setBusy(null)

  return (
    <div className="close-guard-overlay" role="dialog" aria-modal="true">
      <div className="close-guard-dialog">
        <h2>{busy.length} active session{busy.length !== 1 ? 's' : ''}</h2>
        <p>The following are still working:</p>
        <ul>
          {busy.map((s) => (
            <li key={s.uuid}>
              <strong>{s.ideaName}</strong> — {s.agentType} ({s.activity})
            </li>
          ))}
        </ul>
        <p>Quit anyway? They will be stopped and auto-resumed on next launch.</p>
        <div className="close-guard-actions">
          <button type="button" className="btn-secondary" onClick={handleCancel}>
            Cancel
          </button>
          <button type="button" className="btn-primary" onClick={handleStopAndQuit}>
            Stop &amp; Quit
          </button>
        </div>
      </div>
    </div>
  )
}
