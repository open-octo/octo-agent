package server

// reasoningEffortAdjustment is the last requested→used reasoning-effort pair a
// provider reported for a session after the upstream rejected the requested
// level. Used is normalized to the UI vocabulary ("off" when the provider
// omitted the field entirely).
type reasoningEffortAdjustment struct {
	Requested string
	Used      string
}

// setReasoningEffortAdjusted records the pair for sessionID and reports
// whether it changed — only a changed pair warrants a UI broadcast, since the
// provider reports the same remembered cap on every later request.
func (s *Server) setReasoningEffortAdjusted(sessionID, requested, used string) bool {
	if sessionID == "" {
		return false
	}
	s.reasoningAdjustedMu.Lock()
	defer s.reasoningAdjustedMu.Unlock()
	if prev, ok := s.reasoningAdjusted[sessionID]; ok && prev.Requested == requested && prev.Used == used {
		return false
	}
	if s.reasoningAdjusted == nil {
		s.reasoningAdjusted = make(map[string]reasoningEffortAdjustment)
	}
	s.reasoningAdjusted[sessionID] = reasoningEffortAdjustment{Requested: requested, Used: used}
	return true
}

// effectiveReasoningEffort returns the effort level actually in use for
// sessionID after an adjustment, if one is recorded.
func (s *Server) effectiveReasoningEffort(sessionID string) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	s.reasoningAdjustedMu.Lock()
	defer s.reasoningAdjustedMu.Unlock()
	adj, ok := s.reasoningAdjusted[sessionID]
	if !ok {
		return "", false
	}
	return adj.Used, true
}

// clearReasoningEffortAdjusted drops the adjustment for sessionID, or every
// session's when sessionID is "".
func (s *Server) clearReasoningEffortAdjusted(sessionID string) {
	s.reasoningAdjustedMu.Lock()
	defer s.reasoningAdjustedMu.Unlock()
	if sessionID == "" {
		s.reasoningAdjusted = nil
		return
	}
	delete(s.reasoningAdjusted, sessionID)
}
