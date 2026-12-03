import { useEffect, useRef } from 'react'
import { useLocation, useNavigate } from 'react-router-dom'
import { subscribe } from '../lib/events'
import { GetLaunchConfig } from '../lib/backend'

function buildNavigationPath(view: string, params: Record<string, string>): string {
  // Views with path params (not query params)
  if (view === 'idea' && params.slug) {
    return `/idea/${params.slug}`
  }
  // Default: query params
  const search = new URLSearchParams(params)
  return search.toString() ? `/${view}?${search}` : `/${view}`
}

export function useWailsNavigation() {
  const navigate = useNavigate()
  // Ref so the subscription isn't torn down on every route change.
  const { pathname } = useLocation()
  const pathnameRef = useRef(pathname)
  pathnameRef.current = pathname

  useEffect(() => {
    // Check initial launch config (app started with subcommand)
    GetLaunchConfig().then((config) => {
      if (config.view && config.view !== 'dashboard') {
        const params = new URLSearchParams(config.params || {})
        const path = params.toString() ? `/${config.view}?${params}` : `/${config.view}`
        navigate(path)
      }
    })

    // Listen for navigate events from IPC server (CLI subcommands)
    const cancel = subscribe('navigate', (event) => {
      const path = buildNavigationPath(event.view, event.params || {})
      // Replace when already on /review so history never stacks two reviews.
      navigate(path, { replace: pathnameRef.current === '/review' && event.view === 'review' })
    })

    return cancel
  }, [navigate])
}
