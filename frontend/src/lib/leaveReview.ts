import type { NavigateFunction } from 'react-router-dom'

// leaveReview navigates off /review after Submit/Cancel. Order: the
// launching session from ?fromSession, then the review record's own
// idea_slug + session, then the previous in-app screen, then home.
export function leaveReview(
  navigate: NavigateFunction,
  backToSession: string | undefined,
  review: { idea_slug?: string; session?: string },
) {
  if (backToSession) {
    navigate(backToSession)
  } else if (review.idea_slug && review.session) {
    navigate(`/idea/${review.idea_slug}/session/${review.session}`)
  } else if (window.history.state?.idx > 0) {
    navigate(-1)
  } else {
    navigate('/')
  }
}
