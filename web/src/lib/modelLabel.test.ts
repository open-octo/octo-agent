import { describe, expect, it } from 'vitest'
import { resolveModelName } from './modelLabel'

describe('resolveModelName', () => {
  it('prefers the session record over a stale local pick', () => {
    // The bug this pins: the pick was cached locally, the session then fell
    // back to the default endpoint (its binding was lost), and the chip kept
    // naming the model the session was NOT running on.
    expect(
      resolveModelName({ serverModel: 'k3.1-pro', cached: 'deepseek-flash' }),
    ).toBe('k3.1-pro')
  })

  it('falls back to the local pick only when the record has no model yet', () => {
    expect(resolveModelName({ serverModel: '', cached: 'deepseek-flash' })).toBe('deepseek-flash')
  })

  it('uses the bound entry id when the record carries no bare model', () => {
    expect(resolveModelName({ serverModelId: 'Deepseek::deepseek-flash' })).toBe(
      'Deepseek::deepseek-flash',
    )
  })

  it('shows the model half of a pending pick on a blank new-chat view', () => {
    expect(resolveModelName({ pending: 'Deepseek::deepseek-flash' })).toBe('deepseek-flash')
  })

  it('falls back to the configured default, then a dash', () => {
    expect(resolveModelName({ fallback: 'k3.1-pro' })).toBe('k3.1-pro')
    expect(resolveModelName({})).toBe('—')
  })
})
