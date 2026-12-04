// The session list, fetched a page at a time.
//
// The server returns every session the registry names — pinned, archived,
// filed in a project — because the sidebar looks those up by id, plus the most
// recent `shown` of the rest: the flat "Recent" list, which is the part that
// grows without bound. "Load more" raises `shown` and fetches again; so does
// every refresh, which is why there are no cursors to keep consistent with a
// list that reorders itself as sessions are used.
//
// Two stores go with the list. sessionsHasMore says there are older sessions
// not loaded. sessionIds is every session id the server has, loaded or not —
// what "this session no longer exists" has to be judged against now that
// absence from `sessions` only means "not loaded".
import { get } from 'svelte/store'
import * as api from './api'
import { sessions, sessionIds, sessionsHasMore, activeSessionId } from './stores'
import type { Session } from './types'

export const SESSIONS_PAGE = 50

let shown = SESSIONS_PAGE

/**
 * Fetch the list and publish sessionIds and sessionsHasMore. The caller sets
 * `sessions` from the result: the call sites differ in what they do around
 * that (boot keeps an empty answer from replacing what it has, a refresh
 * replaces outright).
 *
 * The open session is asked for by id so it is there whatever its age;
 * `alsoInclude` names one more candidate, for boot, which may be about to
 * restore a session nothing has selected yet. The open session can change
 * while the request is in flight (the URL hash is applied right after boot
 * starts it), so the answer is checked against it once more.
 */
export async function fetchSessionList(alsoInclude?: string | null): Promise<api.SessionsResponse> {
  const wanted = () => get(activeSessionId) || alsoInclude || undefined
  let data = await api.listSessions({ recent: shown, include: wanted() })
  const want = wanted()
  if (want && data.ids?.includes(want) && !(data.sessions ?? []).some((s: Session) => s.id === want)) {
    data = await api.listSessions({ recent: shown, include: want })
  }
  const list = data.sessions ?? []
  // Before the caller sets `sessions`: its subscribers read these.
  sessionIds.set(data.ids ?? list.map((s: Session) => s.id))
  sessionsHasMore.set(!!data.has_more)
  return data
}

/** Fetch the list and replace `sessions` with it. */
export async function reloadSessionList(): Promise<void> {
  const data = await fetchSessionList()
  sessions.set(data.sessions ?? [])
}

/** Show one more page of the recent list. */
export async function loadMoreSessions(): Promise<void> {
  const before = shown
  shown += SESSIONS_PAGE
  try {
    await reloadSessionList()
  } catch (e) {
    shown = before
    throw e
  }
}

// A session can become the open one without being in the list: a link to an
// old conversation, followed after boot. Everything that renders the open
// session reads it from `sessions`, so fetch it in.
activeSessionId.subscribe(id => {
  if (!id) return
  if (get(sessions).some(s => s.id === id)) return
  if (!get(sessionIds).includes(id)) return // unknown to the server, or the list is not loaded yet
  void reloadSessionList().catch(() => { /* the next refresh retries */ })
})

/** Test seam: back to the first page. */
export function resetSessionListPaging(): void {
  shown = SESSIONS_PAGE
}
