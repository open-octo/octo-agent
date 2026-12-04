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

// Fetches run one at a time, each reading `shown` when it starts. Several
// things ask for the list — a WebSocket event, "Load more", an opened session
// — and their answers used to land in whatever order the network chose, so a
// slow refresh for 50 could replace the 100 that "Load more" had just shown.
let queue: Promise<unknown> = Promise.resolve()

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
export function fetchSessionList(alsoInclude?: string | null): Promise<api.SessionsResponse> {
  const run = queue.then(() => fetchNow(alsoInclude))
  queue = run.catch(() => { /* a failure must not stall the fetches behind it */ })
  return run
}

async function fetchNow(alsoInclude?: string | null): Promise<api.SessionsResponse> {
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
  searchPool = null
  return data
}

/** Fetch the list and replace `sessions` with it. */
export async function reloadSessionList(): Promise<void> {
  const data = await fetchSessionList()
  sessions.set(data.sessions ?? [])
}

/**
 * Show one more page of the recent list. The larger size is kept only if the
 * fetch for it succeeds, and is set inside the queue so that a refresh already
 * waiting there does not run with a size its own failure would take back.
 */
export function loadMoreSessions(): Promise<void> {
  const run = queue.then(async () => {
    const before = shown
    shown += SESSIONS_PAGE
    try {
      const data = await fetchNow()
      sessions.set(data.sessions ?? [])
    } catch (e) {
      shown = before
      throw e
    }
  })
  queue = run.catch(() => { /* see fetchSessionList */ })
  return run
}

/**
 * Every session id that still exists: the loaded rows plus everything the
 * server reported. What per-session browser state is garbage-collected
 * against — a session absent from the loaded rows may only be not loaded.
 */
export function existingSessionIds(loaded: Session[]): string[] {
  return [...get(sessionIds), ...loaded.map(s => s.id)]
}

// Search has to reach sessions that are not loaded, or paging would hide an
// old conversation from the one place a user goes looking for it. There is no
// search endpoint; the unpaged list is fetched when a search needs it and kept
// until the next list fetch, which is when it may have gone stale.
let searchPool: Promise<Session[]> | null = null

/** Every session, for searching. The loaded list when nothing is left out. */
export function allSessionsForSearch(): Promise<Session[]> {
  if (!get(sessionsHasMore)) return Promise.resolve(get(sessions))
  if (!searchPool) {
    const pending = api.listSessions().then(d => d.sessions ?? [])
    pending.catch(() => { if (searchPool === pending) searchPool = null })
    searchPool = pending
  }
  return searchPool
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

/** Test seam: back to the first page, nothing queued or cached. */
export function resetSessionListPaging(): void {
  shown = SESSIONS_PAGE
  queue = Promise.resolve()
  searchPool = null
}
