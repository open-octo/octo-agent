package main

import (
	"fmt"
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

// errSessionTakenOver is returned for a turn on a session another entry now
// owns, or has written to since this process last did.
type errSessionTakenOver struct {
	owner string // "" when the other entry has released it again
	id    string
}

func (e *errSessionTakenOver) Error() string {
	who := "another entry"
	if e.owner != "" {
		who = e.owner
	}
	return fmt.Sprintf("This session was taken over by %s, so this window can no longer write to it. "+
		"Continue there, or take it back with: octo -c %s --take-over", who, e.id)
}

// checkSessionOwnership reports an *errSessionTakenOver when the transcript on
// disk no longer belongs to this process.
//
// A takeover is only refused while a turn holds its lease. Between turns the
// Web UI or an IM channel may take the session, run turns of its own and let
// go again — and this process, which works from the history in its memory and
// never re-reads the transcript, would not notice. Its next turn would answer
// from a conversation missing the other entry's turns and write the result
// after them; its next rewrite would drop them.
//
// So a turn is refused when the transcript names a different owner, or names
// none but holds messages this process did not write. Unbound with nothing
// new in it is not a takeover — the binding was released without the session
// being used — and is claimed back.
func checkSessionOwnership(sess *agent.Session) error {
	if sess == nil {
		return nil
	}
	entry := sess.Owner()
	if entry == "" {
		return nil
	}
	path, err := sess.SavePath()
	if err != nil {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil // not saved yet: nobody else can have it
	}
	onDisk, err := agent.LoadSession(sess.ID)
	if err != nil {
		return nil // unreadable is not evidence of a takeover
	}
	switch owner := onDisk.Owner(); {
	case owner == entry:
		return nil
	case owner == "" && len(onDisk.Messages) == len(sess.Messages):
		sess.Bind(entry, false)
		_ = sess.Save()
		return nil
	default:
		return &errSessionTakenOver{owner: owner, id: sess.ShortID()}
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
