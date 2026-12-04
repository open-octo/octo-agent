package server

import (
	"hash/fnv"
	"log/slog"
	"os"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
)

// The sidebar learns that a session appeared, or that the project registry
// changed, from broadcasts this process emits as it makes those changes. That
// covers nothing another process does — and another process routinely does:
// `octo` in a terminal creates sessions and files them under projects
// (EnsureProjectForDir) against the same ~/.octo, and a second `octo serve` or
// the desktop shell can too.
//
// Nothing was ever wrong on screen, since every read goes to disk: listSessions
// re-reads the directory and cachedRegistry re-stats the registry, so a reload
// shows the truth. What was missing is being told, so an open sidebar sat on a
// stale snapshot until something else happened to refresh it.
//
// This polls for that. There is no fsnotify anywhere in the tree (see
// agentprofile's note) and adding a watcher dependency to notice a file change
// every few seconds is not a trade worth making.

// storeWatchInterval is how often the store is sampled. The delay it costs is
// how long an open sidebar can lag a change made elsewhere; a few seconds is
// imperceptible for "a session appeared in another window", and the sampling
// is one directory listing and one stat.
const storeWatchInterval = 5 * time.Second

// storeFingerprint is what the watcher compares between samples.
//
// What must NOT be in here is anything that changes when a transcript's
// CONTENTS change. Every broadcast makes every open tab re-list sessions, which
// loads every transcript, so a signal that moved on each turn would be a
// standing cost for the length of every conversation. Writes stay invisible
// here: Session.Save appends, and its rewrite path replaces the transcript
// under the same name, so neither changes which transcripts exist.
type storeFingerprint struct {
	// sessionCount is how many transcripts are on disk, and sessionNames is a
	// hash of their file names. The count alone misses an add and a remove
	// landing in the same interval; the names catch that.
	//
	// The directory's mtime is deliberately not used. It moves whenever any
	// entry in the directory is created, removed or renamed — including the
	// temp file a transcript rewrite renames into place, which would announce
	// a new session on every such rewrite.
	sessionCount int
	sessionNames uint64
	// registryModTime and registrySize identify the project registry, the same
	// pair cachedRegistry invalidates on.
	registryModTime time.Time
	registrySize    int64
}

// sampleStore reads the current fingerprint. Errors resolve to a zero value
// rather than propagating: a missing sessions directory or registry is the
// normal state of a fresh install, and an unreadable one is not something a
// watcher should escalate.
func sampleStore() storeFingerprint {
	var fp storeFingerprint
	if dir, err := agent.SessionsDir(); err == nil {
		if entries, err := os.ReadDir(dir); err == nil {
			// ReadDir sorts by name, so the same set always hashes the same.
			h := fnv.New64a()
			for _, e := range entries {
				if !e.IsDir() && agent.IsTranscriptName(e.Name()) {
					fp.sessionCount++
					h.Write([]byte(e.Name()))
					h.Write([]byte{0})
				}
			}
			fp.sessionNames = h.Sum64()
		}
	}
	if path, err := sessionGroupsPath(); err == nil {
		if info, err := os.Stat(path); err == nil {
			fp.registryModTime = info.ModTime()
			fp.registrySize = info.Size()
		}
	}
	return fp
}

// startStoreWatch begins sampling ~/.octo for changes made outside this
// process, broadcasting the events an open sidebar already knows how to act
// on. Started by serveOn; stopped by doShutdown closing watchStop.
//
// The first sample is a baseline and announces nothing — otherwise every start
// would tell every tab to refetch for no reason.
func (s *Server) startStoreWatch() {
	go func() {
		defer s.recoverBg("store watch")
		prev := sampleStore()
		t := time.NewTicker(storeWatchInterval)
		defer t.Stop()
		for {
			select {
			case <-s.watchStop:
				return
			case <-t.C:
				prev = s.pollStoreOnce(prev)
			}
		}
	}()
}

// pollStoreOnce samples once, broadcasts what changed, and returns the new
// fingerprint. Split out so a test can drive iterations without waiting on the
// ticker.
//
// A change this server made itself is indistinguishable from another
// process's and gets announced too. That costs one extra refetch, which is
// harmless — both events make the frontend refetch wholesale, so it is
// idempotent — and the alternative (bookkeeping every local write so the
// watcher can recognise its own) is a large amount of easily-stale machinery
// for a cost that is already bounded by the sampling interval.
func (s *Server) pollStoreOnce(prev storeFingerprint) storeFingerprint {
	cur := sampleStore()
	if cur.sessionCount != prev.sessionCount || cur.sessionNames != prev.sessionNames {
		slog.Debug("store watch: transcripts changed",
			"count", cur.sessionCount, "was", prev.sessionCount)
		// session_created is what the frontend already handles by refetching
		// the session list AND the groups snapshot, which is what is needed
		// whichever way the store moved — including a removal, since the
		// refetch is wholesale.
		s.wsHub.broadcast("", wsEventSessionCreated{Type: "session_created"})
	}
	if !cur.registryModTime.Equal(prev.registryModTime) || cur.registrySize != prev.registrySize {
		slog.Debug("store watch: project registry changed")
		s.wsHub.broadcast("", wsEventSessionGroupsChanged{Type: "session_groups_changed"})
	}
	return cur
}
