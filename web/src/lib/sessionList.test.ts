import { describe, it, expect, beforeEach, vi } from 'vitest'
import { get } from 'svelte/store'

const listSessions = vi.fn()
vi.mock('./api', () => ({ listSessions: (...args: any[]) => listSessions(...args) }))

import { sessions, sessionIds, sessionsHasMore, activeSessionId } from './stores'
import { fetchSessionList, reloadSessionList, loadMoreSessions, resetSessionListPaging, SESSIONS_PAGE } from './sessionList'

const sess = (id: string) => ({ id, name: id, title: id } as any)
const answer = (loaded: string[], all: string[] = loaded, hasMore = false) =>
  ({ sessions: loaded.map(sess), ids: all, has_more: hasMore, cron_count: 0 })
const settle = () => new Promise(r => setTimeout(r, 0))

beforeEach(() => {
  listSessions.mockReset()
  resetSessionListPaging()
  activeSessionId.set(null)
  sessions.set([])
  sessionIds.set([])
  sessionsHasMore.set(false)
})

describe('fetchSessionList', () => {
  it('asks for one page and publishes what is not loaded', async () => {
    listSessions.mockResolvedValue(answer(['a', 'b'], ['a', 'b', 'c', 'd'], true))

    const data = await fetchSessionList()

    expect(listSessions).toHaveBeenCalledWith({ recent: SESSIONS_PAGE, include: undefined })
    expect(data.sessions.map((s: any) => s.id)).toEqual(['a', 'b'])
    expect(get(sessionIds)).toEqual(['a', 'b', 'c', 'd'])
    expect(get(sessionsHasMore)).toBe(true)
    // The caller owns `sessions`: boot and refresh set it differently.
    expect(get(sessions)).toEqual([])
  })

  it('asks for the open session by id, whatever its age', async () => {
    activeSessionId.set('old')
    listSessions.mockResolvedValue(answer(['a', 'old'], ['a', 'b', 'old']))
    await fetchSessionList()
    expect(listSessions).toHaveBeenLastCalledWith({ recent: SESSIONS_PAGE, include: 'old' })
  })

  it('asks for the session boot is about to restore', async () => {
    listSessions.mockResolvedValue(answer(['a', 'last'], ['a', 'last']))
    await fetchSessionList('last')
    expect(listSessions).toHaveBeenCalledWith({ recent: SESSIONS_PAGE, include: 'last' })
  })

  // Boot starts the fetch, then applies the URL hash: the open session is
  // only known once the first answer is already on its way.
  it('fetches again when a session opened mid-request is not in the answer', async () => {
    listSessions.mockImplementationOnce(async () => {
      sessionIds.set([]) // nothing known yet, so the store's own refetch stays out of it
      activeSessionId.set('old')
      return answer(['a'], ['a', 'old'], true)
    })
    listSessions.mockResolvedValueOnce(answer(['a', 'old'], ['a', 'old'], true))

    const data = await fetchSessionList()

    expect(listSessions).toHaveBeenCalledTimes(2)
    expect(listSessions).toHaveBeenLastCalledWith({ recent: SESSIONS_PAGE, include: 'old' })
    expect(data.sessions.map((s: any) => s.id)).toEqual(['a', 'old'])
  })

  it('does not chase an open session the server does not have', async () => {
    activeSessionId.set('gone')
    listSessions.mockResolvedValue(answer(['a'], ['a']))
    await fetchSessionList()
    expect(listSessions).toHaveBeenCalledTimes(1)
  })

  it('falls back to the loaded ids for a server that sends none', async () => {
    listSessions.mockResolvedValue({ sessions: [sess('a'), sess('b')], has_more: false, cron_count: 0 })
    await fetchSessionList()
    expect(get(sessionIds)).toEqual(['a', 'b'])
  })
})

describe('loadMoreSessions', () => {
  it('asks for one page more and replaces the list', async () => {
    listSessions.mockResolvedValue(answer(['a', 'b', 'c'], ['a', 'b', 'c']))
    await loadMoreSessions()
    expect(listSessions).toHaveBeenLastCalledWith({ recent: 2 * SESSIONS_PAGE, include: undefined })
    expect(get(sessions).map(s => s.id)).toEqual(['a', 'b', 'c'])
  })

  // A later refresh must still show everything the user has loaded.
  it('keeps the larger page for the refreshes that follow', async () => {
    listSessions.mockResolvedValue(answer(['a']))
    await loadMoreSessions()
    await reloadSessionList()
    expect(listSessions).toHaveBeenLastCalledWith({ recent: 2 * SESSIONS_PAGE, include: undefined })
  })

  it('goes back to the page it had when the request fails', async () => {
    listSessions.mockRejectedValueOnce(new Error('offline'))
    await expect(loadMoreSessions()).rejects.toThrow('offline')

    listSessions.mockResolvedValue(answer(['a']))
    await reloadSessionList()
    expect(listSessions).toHaveBeenLastCalledWith({ recent: SESSIONS_PAGE, include: undefined })
  })
})

describe('opening a session that is not loaded', () => {
  it('fetches it in when the server has it', async () => {
    sessions.set([sess('a')])
    sessionIds.set(['a', 'old'])
    listSessions.mockResolvedValue(answer(['a', 'old'], ['a', 'old']))

    activeSessionId.set('old')
    await settle()

    expect(listSessions).toHaveBeenCalledWith({ recent: SESSIONS_PAGE, include: 'old' })
    expect(get(sessions).map(s => s.id)).toEqual(['a', 'old'])
  })

  it('does nothing for one already loaded, or one the server does not know', async () => {
    sessions.set([sess('a')])
    sessionIds.set(['a'])
    activeSessionId.set('a')
    activeSessionId.set('unknown')
    await settle()
    expect(listSessions).not.toHaveBeenCalled()
  })
})
