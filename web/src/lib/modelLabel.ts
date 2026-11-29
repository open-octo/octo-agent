// Which model name the composer chip should show for a session.
//
// The session record is the server's truth: it is the model the next turn will
// actually run on. A locally cached pick only covers the instant between a
// model switch and the sessions array refreshing, so it must never outrank a
// server value — that is how a chip ends up naming a model the session is not
// running on (e.g. the binding was lost when the server restarted before the
// session's first save, and the session fell back to the default endpoint).
export interface ModelNameSources {
  /** The session record's model (bare name, resolved server-side). */
  serverModel?: string | null
  /** The session record's bound entry id, "<endpoint>::<model>". */
  serverModelId?: string | null
  /** Locally cached pick for this session, set by the model menu. */
  cached?: string | null
  /** Pick made before the session exists (composite id). */
  pending?: string | null
  /** Configured default model, for a blank new-chat view. */
  fallback?: string | null
}

export function resolveModelName(src: ModelNameSources): string {
  const { serverModel, serverModelId, cached, pending, fallback } = src
  if (serverModel) return serverModel
  if (serverModelId) return serverModelId
  if (cached) return cached
  if (pending) return pending.split('::').pop() || pending
  if (fallback) return fallback
  return '—'
}
