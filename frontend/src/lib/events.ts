// Typed seam over the Wails runtime event bus. Components import from
// here, never from wailsjs/runtime, so payload types live in one place.

import { EventsOn } from '../wailsjs/runtime/runtime'

export interface BusySession {
  slug: string
  ideaName: string
  uuid: string
  agentType: string
  activity: string
}

export interface RecoveredSession {
  slug: string
  ideaName: string
  uuid: string
  agentType: string
  repoName?: string
  reason: string
}

export interface NavigateEvent {
  view: string
  params?: Record<string, string>
}

export interface SleepState {
  enabled: boolean
  held: boolean
}

// '' is the pre-event initial state held by views; 'dormant' is emitted by adopt.
export interface SessionStatus {
  status: 'running' | 'exited' | 'stopped' | 'dormant' | ''
  exitCode?: number
}

export interface EventMap {
  'orchestrator:navigate': { path?: string }
  deeplink: string
  'idea:renamed': { old_slug?: string; new_slug?: string }
  'app:close-blocked': BusySession[]
  'session:recovery': RecoveredSession[]
  'idea:changed': { slug: string }
  'review:changed': unknown
  'review:created': unknown
  'repo:changed': { slug: string }
  navigate: NavigateEvent
  'sleep:state-changed': SleepState
}

export type EventName = keyof EventMap

// subscribe registers synchronously and returns an idempotent unsubscribe.
export function subscribe<K extends EventName>(
  name: K,
  handler: (payload: EventMap[K]) => void,
): () => void {
  return once(EventsOn(name, handler))
}

export interface SessionStream {
  onOutput(handler: (base64: string) => void): () => void
  onStatus(handler: (info: SessionStatus) => void): () => void
  // close cancels every listener this stream registered. Idempotent.
  close(): void
}

// sessionStream registers EventsOn listeners synchronously. It does not
// buffer or reorder: chunks reach handlers in Wails delivery order.
export function sessionStream(id: string): SessionStream {
  const cancels = new Set<() => void>()
  const add = <T>(name: string, handler: (payload: T) => void) => {
    const cancel = once(EventsOn(name, handler))
    cancels.add(cancel)
    return () => {
      cancels.delete(cancel)
      cancel()
    }
  }
  return {
    onOutput: (h) => add(`session:${id}:output`, h),
    onStatus: (h) => add(`session:${id}:status`, h),
    close() {
      for (const cancel of [...cancels]) cancel()
      cancels.clear()
    },
  }
}

function once(fn: () => void): () => void {
  let done = false
  return () => {
    if (done) return
    done = true
    fn()
  }
}
