package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
)

func loadFromDisk(t *testing.T, id string) *agent.Session {
	t.Helper()
	s, err := agent.LoadSession(id)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return s
}

func leaseOnDisk(t *testing.T, id string) (string, bool) {
	t.Helper()
	return loadFromDisk(t, id).LeaseActive()
}

// boundSession is a saved one-message session bound to entry, in a fresh home.
func boundSession(t *testing.T, entry string) *agent.Session {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	sess := agent.NewSession("m", "")
	sess.Messages = []agent.Message{agent.NewUserMessage("q")}
	sess.Bind(entry, false)
	if err := sess.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	return sess
}

// otherEntry acts as another process on the session: it loads its own copy,
// lets edit change it, and saves.
func otherEntry(t *testing.T, id string, edit func(*agent.Session)) {
	t.Helper()
	other := loadFromDisk(t, id)
	edit(other)
	if err := other.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
}

func mustBegin(t *testing.T, sess *agent.Session) *sessionWrite {
	t.Helper()
	w, err := beginSessionWrite(sess, agent.EntryTUI)
	if err != nil {
		t.Fatalf("beginSessionWrite: %v", err)
	}
	return w
}

// TestSessionWrite_LeaseVisibleToOtherProcesses: a TUI turn must show on disk
// as a turn in flight. With no lease the server let the Web UI take the
// session over mid-turn, and both processes then wrote the same transcript.
func TestSessionWrite_LeaseVisibleToOtherProcesses(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)

	w := mustBegin(t, sess)
	if holder, active := leaseOnDisk(t, sess.ID); !active || holder != agent.EntryTUI {
		t.Fatalf("during the turn: lease %q active=%v, want %s held", holder, active, agent.EntryTUI)
	}
	// What the server's takeover does: a different entry, steal allowed.
	if res, _, _ := loadFromDisk(t, sess.ID).Bind(agent.EntryWeb, true); res != agent.Rejected {
		t.Fatalf("takeover during a TUI turn = %v, want Rejected", res)
	}

	w.End()
	if holder, active := leaseOnDisk(t, sess.ID); active {
		t.Fatalf("after the turn: lease still held by %q", holder)
	}
}

// TestSessionWrite_RenewsDuringALongTurn: a turn here routinely outlasts one
// lease, and an expired lease is no lease.
func TestSessionWrite_RenewsDuringALongTurn(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)
	prevLease, prevRenew := turnLease, turnLeaseRenew
	// Ten renewals per lease length: only a stall of most of a second in the
	// renewing goroutine could let the lease lapse.
	turnLease, turnLeaseRenew = time.Second, 100*time.Millisecond
	t.Cleanup(func() { turnLease, turnLeaseRenew = prevLease, prevRenew })

	w := mustBegin(t, sess)
	defer w.End()
	time.Sleep(2*turnLease + turnLease/2)
	if holder, active := leaseOnDisk(t, sess.ID); !active || holder != agent.EntryTUI {
		t.Fatalf("2.5 lease lengths into the turn: lease %q active=%v, want %s held", holder, active, agent.EntryTUI)
	}
}

// TestSessionWrite_EndLeavesOthersLeasesAlone: End clears the lease this
// stretch wrote and no other. After a takeover that went through mid-turn the
// lease on disk is the new owner's; with two terminals on one session it may
// be the other terminal's, which carries the same entry name.
func TestSessionWrite_EndLeavesOthersLeasesAlone(t *testing.T) {
	t.Run("new owner", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		w := mustBegin(t, sess)
		// The lease lapsed (a suspend) and the web took the session.
		otherEntry(t, sess.ID, func(o *agent.Session) {
			_ = o.ClearLease()
			o.Bind(agent.EntryWeb, true)
		})
		if err := loadFromDisk(t, sess.ID).WriteLease(agent.EntryWeb, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("write lease: %v", err)
		}
		w.End()
		if holder, active := leaseOnDisk(t, sess.ID); !active || holder != agent.EntryWeb {
			t.Fatalf("lease %q active=%v, want the new owner's (%s) untouched", holder, active, agent.EntryWeb)
		}
	})

	t.Run("another terminal", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		w := mustBegin(t, sess)
		if err := loadFromDisk(t, sess.ID).WriteLease(agent.EntryTUI, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("write lease: %v", err)
		}
		w.End()
		if _, active := leaseOnDisk(t, sess.ID); !active {
			t.Fatal("ending one terminal's turn cleared the lease of another terminal's turn")
		}
	})
}

// TestSessionWrite_UnsavedSessionGetsNoTranscript: a session not saved yet is
// invisible to other processes; a lease record would create its transcript
// with no meta header, which lists as a nameless session.
func TestSessionWrite_UnsavedSessionGetsNoTranscript(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	sess := agent.NewSession("m", "")
	sess.Bind(agent.EntryTUI, false)

	mustBegin(t, sess).End()
	path, _ := sess.SavePath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a transcript was created for an unsaved session: %v", err)
	}
}

// TestSessionWrite_ClaimsBackAnUnboundSession: unbound with nothing new in it
// is not a takeover, but a lease means nothing to another entry on a session
// that reads as free — the binding goes back on disk first.
func TestSessionWrite_ClaimsBackAnUnboundSession(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)
	otherEntry(t, sess.ID, func(o *agent.Session) {
		o.Bind(agent.EntryWeb, true)
		o.Unbind(agent.EntryWeb)
	})

	w := mustBegin(t, sess)
	defer w.End()
	onDisk := loadFromDisk(t, sess.ID)
	if holder, active := onDisk.LeaseActive(); onDisk.Owner() != agent.EntryTUI || !active || holder != agent.EntryTUI {
		t.Fatalf("owner %q, lease %q active=%v; want the session and a lease back with %s", onDisk.Owner(), holder, active, agent.EntryTUI)
	}
}

// TestCheckSessionOwnership covers what a window finds on disk when it comes
// back to its session after sitting idle.
func TestCheckSessionOwnership(t *testing.T) {
	wantTaken := func(t *testing.T, sess *agent.Session, by string) {
		t.Helper()
		_, err := checkSessionOwnership(sess, agent.EntryTUI)
		var taken *errSessionTakenOver
		if !errors.As(err, &taken) {
			t.Fatalf("err = %v, want a takeover", err)
		}
		if taken.owner != by {
			t.Fatalf("taken over by %q, want %q", taken.owner, by)
		}
	}
	wantOurs := func(t *testing.T, sess *agent.Session, wantUnclaimed bool) {
		t.Helper()
		unclaimed, err := checkSessionOwnership(sess, agent.EntryTUI)
		if err != nil || unclaimed != wantUnclaimed {
			t.Fatalf("unclaimed=%v err=%v, want unclaimed=%v and no error", unclaimed, err, wantUnclaimed)
		}
	}

	t.Run("still ours", func(t *testing.T) {
		wantOurs(t, boundSession(t, agent.EntryTUI), false)
	})

	t.Run("owned by another entry", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		otherEntry(t, sess.ID, func(o *agent.Session) { o.Bind(agent.EntryWeb, true) })
		wantTaken(t, sess, agent.EntryWeb)
		_, err := checkSessionOwnership(sess, agent.EntryTUI)
		if !strings.Contains(err.Error(), "octo -c "+sess.ShortID()+" --take-over") {
			t.Fatalf("message does not say how to take the session back: %q", err.Error())
		}
	})

	// The other entry is gone again, but its turn is in the transcript and
	// not in this process's history.
	t.Run("used and released by another entry", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		otherEntry(t, sess.ID, func(o *agent.Session) {
			o.Bind(agent.EntryWeb, true)
			o.Messages = append(o.Messages, agent.NewAssistantMessage("from the web"))
			o.Unbind(agent.EntryWeb)
		})
		wantTaken(t, sess, "")
	})

	// A regenerated reply leaves the message count where it was.
	t.Run("rewritten to the same length", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		sess.Messages = append(sess.Messages, agent.NewAssistantMessage("a"))
		if err := sess.Save(); err != nil {
			t.Fatalf("save: %v", err)
		}
		// The server's retry: drop the reply and save, then run the turn again.
		otherEntry(t, sess.ID, func(o *agent.Session) {
			o.Bind(agent.EntryWeb, true)
			o.TruncateTo(1)
		})
		otherEntry(t, sess.ID, func(o *agent.Session) {
			o.Messages = append(o.Messages, agent.NewAssistantMessage("a, regenerated"))
			o.Unbind(agent.EntryWeb)
		})
		if n := len(loadFromDisk(t, sess.ID).Messages); n != len(sess.Messages) {
			t.Fatalf("setup: %d messages on disk, want the same %d", n, len(sess.Messages))
		}
		wantTaken(t, sess, "")
	})

	// Same entry name, different process: the owner on disk still reads tui.
	t.Run("written by another terminal", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		otherEntry(t, sess.ID, func(o *agent.Session) {
			o.Messages = append(o.Messages, agent.NewAssistantMessage("from the other terminal"))
		})
		wantTaken(t, sess, agent.EntryTUI)
		_, err := checkSessionOwnership(sess, agent.EntryTUI)
		if !strings.Contains(err.Error(), "another terminal window") {
			t.Fatalf("message = %q, want it to name another terminal window", err.Error())
		}
	})

	t.Run("released without being used", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		otherEntry(t, sess.ID, func(o *agent.Session) {
			o.Bind(agent.EntryWeb, true)
			o.Unbind(agent.EntryWeb)
		})
		before, _ := os.ReadFile(mustPath(t, sess))
		wantOurs(t, sess, true)
		after, _ := os.ReadFile(mustPath(t, sess))
		if string(before) != string(after) {
			t.Fatal("the check wrote to the transcript")
		}
	})

	// A save of this process's that failed leaves its memory ahead of the
	// file. That is not somebody else's write.
	t.Run("own unsaved messages", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		sess.Messages = append(sess.Messages, agent.NewAssistantMessage("not saved"))
		wantOurs(t, sess, false)
	})

	// A rewrite adopts the binding it finds on disk into the Session, so the
	// Session's own idea of its owner cannot be what the check goes by.
	t.Run("identity is not read from the session", func(t *testing.T) {
		sess := boundSession(t, agent.EntryTUI)
		otherEntry(t, sess.ID, func(o *agent.Session) { o.Bind(agent.EntryWeb, true) })
		sess.Bind(agent.EntryWeb, true) // what adopting the disk's binding amounts to
		if sess.Owner() != agent.EntryWeb {
			t.Fatalf("setup: in-memory owner %q", sess.Owner())
		}
		wantTaken(t, sess, agent.EntryWeb)
	})

	t.Run("not saved yet", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		t.Setenv("USERPROFILE", tmp)
		sess := agent.NewSession("m", "")
		sess.Bind(agent.EntryTUI, false)
		wantOurs(t, sess, false)
	})
}

func mustPath(t *testing.T, sess *agent.Session) string {
	t.Helper()
	p, err := sess.SavePath()
	if err != nil {
		t.Fatalf("save path: %v", err)
	}
	return p
}

// tuiOnSession is a TUI model driving sess, saving enabled unless noSave.
func tuiOnSession(sess *agent.Session, noSave bool) *tuiModel {
	isolateTestInputHistory()
	a := agent.New(&stubSender{reply: "ok"}, "m")
	a.History = sess.ToHistory()
	m := newTUIModel(replConfig{a: a, session: sess, noSave: noSave})
	m.sink = &tuiSink{prog: &fakeProg{}}
	return m
}

func takenByWeb(t *testing.T) *agent.Session {
	t.Helper()
	sess := boundSession(t, agent.EntryTUI)
	otherEntry(t, sess.ID, func(o *agent.Session) {
		o.Bind(agent.EntryWeb, true)
		o.Messages = append(o.Messages, agent.NewAssistantMessage("from the web"))
	})
	return sess
}

// TestTUI_RefusesATurnOnATakenSession: nothing may start — no turn, no echo
// left hanging — and the text the user typed goes back into the input box.
func TestTUI_RefusesATurnOnATakenSession(t *testing.T) {
	sess := takenByWeb(t)
	m := tuiOnSession(sess, false)
	before, _ := os.ReadFile(mustPath(t, sess))
	m.queue = []pendingItem{{text: "queued behind it"}}

	m.startTurnEchoRestore("hello", "hello", "hello")

	if m.turnRunning || m.sessionWrite != nil {
		t.Fatalf("a turn was started: turnRunning=%v", m.turnRunning)
	}
	if got := m.ta.Value(); got != "hello" {
		t.Fatalf("input box = %q, want the typed text back", got)
	}
	if m.echoPending != "" {
		t.Fatalf("an echo was left pending: %q", m.echoPending)
	}
	if len(m.queue) != 0 {
		t.Fatalf("queued turns kept: %d", len(m.queue))
	}
	if after, _ := os.ReadFile(mustPath(t, sess)); string(before) != string(after) {
		t.Fatal("a refused turn wrote to the transcript")
	}
}

// TestTUI_TakeoverNoticeShownOnce: the refusal says why and what to do. A turn
// nobody typed (a background notice, a loop wakeup) does not print it again;
// something the user asked for does.
func TestTUI_TakeoverNoticeShownOnce(t *testing.T) {
	m := tuiOnSession(takenByWeb(t), false)

	if m.claimSessionWrite(false) {
		t.Fatal("claim allowed on a taken session")
	}
	if !strings.Contains(printed(m), "taken over by web") {
		t.Fatalf("no takeover notice printed: %q", printed(m))
	}
	m.printlnBuf = nil
	m.claimSessionWrite(false)
	if printed(m) != "" {
		t.Fatalf("notice repeated for an automatic turn: %q", printed(m))
	}
	m.claimSessionWrite(true)
	if !strings.Contains(printed(m), "taken over by web") {
		t.Fatalf("no notice for a turn the user asked for: %q", printed(m))
	}
}

// TestTUI_CommandsDoNotWriteATakenSession: /clear rewrites the transcript and
// /compact ends in a save; neither goes through a turn.
func TestTUI_CommandsDoNotWriteATakenSession(t *testing.T) {
	sess := takenByWeb(t)
	m := tuiOnSession(sess, false)
	before, _ := os.ReadFile(mustPath(t, sess))

	m.dispatchClear()
	if m.a.History.Len() == 0 {
		t.Fatal("/clear emptied the history of a session it may not save")
	}
	m.startCompact()
	if m.turnRunning {
		t.Fatal("/compact started on a taken session")
	}
	if after, _ := os.ReadFile(mustPath(t, sess)); string(before) != string(after) {
		t.Fatal("a command wrote to a session another entry owns")
	}
}

// TestTUI_LeaseCoversTheSaveAfterATurn: the lease is taken when the turn
// starts and given up only after the turn's content is saved.
func TestTUI_LeaseCoversTheSaveAfterATurn(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)
	m := tuiOnSession(sess, false)

	if !m.claimSessionWrite(true) {
		t.Fatalf("claim refused on our own session: %q", printed(m))
	}
	if _, active := leaseOnDisk(t, sess.ID); !active {
		t.Fatal("no lease on disk while the turn runs")
	}
	m.a.History.Append(agent.NewAssistantMessage("the turn's reply"))
	m.handleTurnFinished(nil)

	onDisk := loadFromDisk(t, sess.ID)
	if _, active := onDisk.LeaseActive(); active || m.sessionWrite != nil {
		t.Fatal("lease still held after the turn was saved")
	}
	if len(onDisk.Messages) != 2 {
		t.Fatalf("%d messages on disk, want the turn's reply saved", len(onDisk.Messages))
	}
}

// TestTUI_NoSaveWritesNothing: --no-save promises not to touch the session.
// Claiming back an unbound session under it left the session bound to tui on
// disk with nothing to ever release it.
func TestTUI_NoSaveWritesNothing(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)
	otherEntry(t, sess.ID, func(o *agent.Session) { o.Unbind(agent.EntryTUI) })
	m := tuiOnSession(sess, true)
	before, _ := os.ReadFile(mustPath(t, sess))

	if !m.claimSessionWrite(true) {
		t.Fatal("claim refused under --no-save")
	}
	m.handleTurnFinished(nil)
	m.dispatchClear()

	if after, _ := os.ReadFile(mustPath(t, sess)); string(before) != string(after) {
		t.Fatal("--no-save wrote to the transcript")
	}
}
