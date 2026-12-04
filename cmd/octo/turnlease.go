package main

import (
	"fmt"
	"os"
	"sync"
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

// errSessionTakenOver is returned when the transcript on disk is no longer
// this process's to write: another entry owns it, or something else has
// written to it since this process last did.
type errSessionTakenOver struct {
	owner string // who holds it now; "" when it was used and released again
	self  string // this process's own entry
	id    string
}

func (e *errSessionTakenOver) Error() string {
	who := "another entry"
	switch e.owner {
	case "":
	case e.self:
		who = "another terminal window"
	default:
		who = e.owner
	}
	return fmt.Sprintf("This session was taken over by %s, so this window can no longer write to it. "+
		"Close this window and continue there, or close it and take the session back with: octo -c %s --take-over", who, e.id)
}

// checkSessionOwnership reports an *errSessionTakenOver when the transcript on
// disk is no longer this process's to write. It writes nothing. unclaimed is
// set when nobody owns the session and nothing in it is new: not a takeover,
// but this process's binding is not on disk either.
//
// entry is this process's own entry, passed in rather than read from the
// Session: a rewrite adopts whatever binding it finds on disk into the
// Session's fields, so after a takeover those name the new owner. ownLease is
// the expiry of the lease this process holds right now, zero if none.
//
// A lease only refuses a takeover while a turn runs. Between turns the Web UI
// or an IM channel may take the session, run turns of its own and let go
// again; a second terminal may resume it. This process works from the history
// in its memory and never re-reads the transcript, so it would answer from a
// conversation missing those turns, write the result after them, and drop them
// on its next rewrite.
//
// The session counts as taken when the transcript
//   - names another owner;
//   - carries a live lease of this entry's that this process did not write:
//     a second terminal is mid-turn, with nothing saved yet to show for it;
//   - has been written to since. That is judged by its own content markers —
//     HistoryEpoch moves on a destructive rewrite, ContentUpdatedAt on any
//     change to the messages — and only when the file is AHEAD of this
//     process: a save of this process's that failed leaves its memory ahead
//     instead, which is not a takeover. Transcripts older than
//     ContentUpdatedAt fall back to the message count.
func checkSessionOwnership(sess *agent.Session, entry string, ownLease time.Time) (unclaimed bool, err error) {
	if sess == nil || entry == "" {
		return false, nil
	}
	path, perr := sess.SavePath()
	if perr != nil {
		return false, nil
	}
	if _, serr := os.Stat(path); serr != nil {
		return false, nil // not saved yet: nobody else can have it
	}
	onDisk, lerr := agent.ReadSessionState(sess.ID)
	if lerr != nil {
		return false, nil // unreadable is not evidence of a takeover
	}
	taken := &errSessionTakenOver{owner: onDisk.Owner, self: entry, id: sess.ShortID()}
	if onDisk.Owner != "" && onDisk.Owner != entry {
		return false, taken
	}
	if onDisk.LeaseEntry == entry && time.Now().Before(onDisk.LeaseExpires) && !onDisk.LeaseExpires.Equal(ownLease) {
		taken.owner = entry
		return false, taken
	}
	ahead := onDisk.HistoryEpoch > sess.HistoryEpoch || onDisk.ContentUpdatedAt.After(sess.ContentUpdatedAt)
	if onDisk.ContentUpdatedAt.IsZero() && sess.ContentUpdatedAt.IsZero() {
		ahead = ahead || onDisk.Messages > len(sess.Messages)
	}
	if ahead {
		return false, taken
	}
	return onDisk.Owner == "", nil
}

// sessionWrite is one stretch during which this process writes its session —
// a turn or a /compact, up to and including the save that follows it.
type sessionWrite struct {
	sess  *agent.Session
	entry string

	mu      sync.Mutex
	expires time.Time // the lease this process last wrote; zero if none

	stop chan struct{}
	done chan struct{}
}

// beginSessionWrite checks that the session is still this process's, then
// marks it as having a turn in flight until End is called.
//
// The binding says which entry owns a session; the lease says that entry is
// mid-turn, and is what `octo serve` checks before it lets the Web UI or an IM
// channel take a session over. Only the server used to write one, so a turn
// here was invisible to it: the takeover went through, and both processes then
// wrote the same transcript. The lease is renewed while the stretch lasts,
// since a turn here routinely outlasts it.
//
// A session not on disk yet gets no lease: nothing else can see it, and a
// lease record would create its transcript with no meta header.
func beginSessionWrite(sess *agent.Session, entry string) (*sessionWrite, error) {
	unclaimed, err := checkSessionOwnership(sess, entry, time.Time{})
	if err != nil {
		return nil, err
	}
	w := &sessionWrite{sess: sess, entry: entry}
	if sess == nil || entry == "" {
		return w, nil
	}
	if path, perr := sess.SavePath(); perr != nil {
		return w, nil
	} else if _, serr := os.Stat(path); serr != nil {
		return w, nil
	}
	if unclaimed {
		// Released without being used, or never published (a failed save on
		// resume). Put this process's binding on disk: the lease means nothing
		// to another entry on a session that reads as free.
		// steal: the Session's own fields may name whoever a rewrite found
		// on disk earlier; the file, which is the authority, names nobody.
		if res, _, _ := sess.Bind(entry, true); res == agent.Rejected {
			return w, nil
		}
		if err := sess.Save(); err != nil {
			return w, nil
		}
	}
	if !w.writeLease() {
		return w, nil
	}
	w.stop, w.done = make(chan struct{}), make(chan struct{})
	go w.renew()
	return w, nil
}

func (w *sessionWrite) writeLease() bool {
	expires := time.Now().Add(turnLease)
	if err := w.sess.WriteLease(w.entry, expires); err != nil {
		return false
	}
	w.mu.Lock()
	w.expires = expires
	w.mu.Unlock()
	return true
}

// held returns the expiry of the lease this stretch last wrote; zero if none.
func (w *sessionWrite) held() time.Time {
	if w == nil {
		return time.Time{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.expires
}

// renew extends the lease until StopRenewing, or until the transcript names
// another owner — after a takeover that did go through (the lease lapsed
// across a suspend, say) the lease on disk is the new owner's. A transcript
// that cannot be read just now, or reads as unbound, is tried again on the
// next tick: neither says the session is somebody else's.
func (w *sessionWrite) renew() {
	defer close(w.done)
	t := time.NewTicker(turnLeaseRenew)
	defer t.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-t.C:
			onDisk, err := agent.ReadSessionState(w.sess.ID)
			if err != nil {
				continue
			}
			if onDisk.Owner != "" && onDisk.Owner != w.entry {
				return
			}
			w.writeLease()
		}
	}
}

// StopRenewing halts the renewal, leaving the lease in place, so that held()
// is final and the transcript can be checked against it. Idempotent.
func (w *sessionWrite) StopRenewing() {
	if w == nil || w.stop == nil {
		return
	}
	select {
	case <-w.stop:
	default:
		close(w.stop)
	}
	<-w.done
}

// End stops renewing and clears the lease — if the lease on disk is still the
// one this stretch wrote. Another owner's, or another terminal's on the same
// entry, is left alone. Safe on a nil receiver and to call twice.
func (w *sessionWrite) End() {
	if w == nil || w.stop == nil {
		return
	}
	w.StopRenewing()
	expires := w.held()
	if expires.IsZero() {
		return
	}
	onDisk, err := agent.ReadSessionState(w.sess.ID)
	if err != nil || (onDisk.Owner != "" && onDisk.Owner != w.entry) {
		return
	}
	if onDisk.LeaseEntry == w.entry && onDisk.LeaseExpires.Equal(expires) {
		_ = w.sess.ClearLease()
	}
	w.mu.Lock()
	w.expires = time.Time{}
	w.mu.Unlock()
}

// saveOnExit is the TUI's last write: the final save, and the release of its
// binding. w is the stretch still open if the window was closed mid-turn.
//
// Taken over while this window sat idle, the transcript and the binding on it
// are the other entry's: saving would write this process's history over
// theirs, and unbinding would release a binding that is not this process's to
// release. Neither happens then; taken reports why.
func saveOnExit(sess *agent.Session, a *agent.Agent, w *sessionWrite) (taken, saveErr error) {
	w.StopRenewing()
	defer w.End()
	if _, err := checkSessionOwnership(sess, agent.EntryTUI, w.held()); err != nil {
		return err, nil
	}
	sess.SyncFrom(a.History)
	sess.Unbind(agent.EntryTUI)
	return nil, sess.Save()
}
