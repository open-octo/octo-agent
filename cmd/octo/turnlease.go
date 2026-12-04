package main

import (
	"os"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
)

// turnLease is how long a turn lease written here stays valid, and
// turnLeaseRenew how often a running turn extends it. The length matches the
// server's own lease, so a crashed process frees its session equally fast
// whichever entry it was. Variables so tests can shorten them.
var (
	turnLease      = 2 * time.Minute
	turnLeaseRenew = time.Minute
)

// holdTurnLease marks the session as having a turn in flight, for other
// processes, until the returned function is called.
//
// The binding says which entry owns a session; the lease says that entry is
// mid-turn, and is what `octo serve` checks before it lets the Web UI or an IM
// channel take a session over. Only the server used to write one. A TUI turn
// was therefore invisible to it: the takeover went through, and this process —
// which never re-reads the transcript — kept writing its own history into a
// file the other entry now also wrote to.
//
// The lease is renewed while the turn runs, since a turn here routinely
// outlasts it. It is written, renewed and cleared only while the transcript on
// disk still names this process's entry as the owner: after a takeover that did
// go through (the lease lapsed across a suspend, say) the lease on disk is the
// new owner's and must not be overwritten or cleared.
func holdTurnLease(sess *agent.Session) (release func()) {
	noop := func() {}
	if sess == nil {
		return noop
	}
	entry := sess.Owner()
	if entry == "" {
		return noop
	}
	// Not saved yet: no other process can see the session, let alone take it,
	// and writing a lease would create a transcript with no meta header.
	if path, err := sess.SavePath(); err != nil {
		return noop
	} else if _, err := os.Stat(path); err != nil {
		return noop
	}
	if !renewTurnLease(sess, entry) {
		return noop
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(turnLeaseRenew)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if !renewTurnLease(sess, entry) {
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		if ownsOnDisk(sess.ID, entry) {
			_ = sess.ClearLease()
		}
	}
}

// renewTurnLease writes a fresh lease if the session is still this entry's on
// disk, and reports whether it did.
func renewTurnLease(sess *agent.Session, entry string) bool {
	if !ownsOnDisk(sess.ID, entry) {
		return false
	}
	return sess.WriteLease(entry, time.Now().Add(turnLease)) == nil
}

// ownsOnDisk reports whether the transcript on disk names entry as the
// session's owner. The file is the authority: another process changes the
// binding there, not in this process's memory.
func ownsOnDisk(id, entry string) bool {
	onDisk, err := agent.LoadSession(id)
	return err == nil && onDisk.Owner() == entry
}
