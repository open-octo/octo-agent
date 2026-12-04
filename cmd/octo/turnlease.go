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
// Session's fields, so after a takeover those name the new owner.
//
// A lease only refuses a takeover while a turn runs. Between turns the Web UI
// or an IM channel may take the session, run turns of its own and let go
// again; a second terminal may resume it. This process works from the history
// in its memory and never re-reads the transcript, so it would answer from a
// conversation missing those turns, write the result after them, and drop them
// on its next rewrite.
//
// "Written to since" is judged by the transcript's own content markers —
// HistoryEpoch moves on a destructive rewrite, ContentUpdatedAt on any change
// to the messages — and only when the file is AHEAD of this process: a save of
// this process's that failed leaves its memory ahead instead, which is not a
// takeover. Transcripts older than ContentUpdatedAt fall back to the count.
func checkSessionOwnership(sess *agent.Session, entry string) (unclaimed bool, err error) {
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
	onDisk, lerr := agent.LoadSession(sess.ID)
	if lerr != nil {
		return false, nil // unreadable is not evidence of a takeover
	}
	owner := onDisk.Owner()
	ahead := onDisk.HistoryEpoch > sess.HistoryEpoch || onDisk.ContentUpdatedAt.After(sess.ContentUpdatedAt)
	if onDisk.ContentUpdatedAt.IsZero() && sess.ContentUpdatedAt.IsZero() {
		ahead = ahead || len(onDisk.Messages) > len(sess.Messages)
	}
	if (owner != "" && owner != entry) || ahead {
		return false, &errSessionTakenOver{owner: owner, self: entry, id: sess.ShortID()}
	}
	return owner == "", nil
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
	unclaimed, err := checkSessionOwnership(sess, entry)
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
		sess.Bind(entry, false)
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

// renew extends the lease until End, or until the transcript names another
// owner — after a takeover that did go through (the lease lapsed across a
// suspend, say) the lease on disk is the new owner's. A transcript that cannot
// be read just now is tried again on the next tick.
func (w *sessionWrite) renew() {
	defer close(w.done)
	t := time.NewTicker(turnLeaseRenew)
	defer t.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-t.C:
			onDisk, err := agent.LoadSession(w.sess.ID)
			if err != nil {
				continue
			}
			if onDisk.Owner() != w.entry {
				return
			}
			w.writeLease()
		}
	}
}

// End stops renewing and clears the lease — if the lease on disk is still the
// one this stretch wrote. Another owner's, or another terminal's on the same
// entry, is left alone.
func (w *sessionWrite) End() {
	if w == nil || w.stop == nil {
		return
	}
	close(w.stop)
	<-w.done
	w.mu.Lock()
	expires := w.expires
	w.mu.Unlock()
	onDisk, err := agent.LoadSession(w.sess.ID)
	if err != nil || onDisk.Owner() != w.entry {
		return
	}
	if onDisk.LeaseEntry == w.entry && onDisk.LeaseExpires.Equal(expires) {
		_ = w.sess.ClearLease()
	}
}
