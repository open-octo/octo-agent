package main

import (
	"os"
	"testing"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
)

func leaseOnDisk(t *testing.T, id string) (string, bool) {
	t.Helper()
	s, err := agent.LoadSession(id)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return s.LeaseActive()
}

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

// TestHoldTurnLease_VisibleToOtherProcesses: a TUI turn must show on disk as a
// turn in flight. With no lease the server let the Web UI take the session
// over mid-turn, and both processes then wrote the same transcript.
func TestHoldTurnLease_VisibleToOtherProcesses(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)

	release := holdTurnLease(sess)
	if holder, active := leaseOnDisk(t, sess.ID); !active || holder != agent.EntryTUI {
		t.Fatalf("during the turn: lease %q active=%v, want %s held", holder, active, agent.EntryTUI)
	}
	// What the server's takeover does: a different entry, steal allowed.
	other, err := agent.LoadSession(sess.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if res, _, _ := other.Bind(agent.EntryWeb, true); res != agent.Rejected {
		t.Fatalf("takeover during a TUI turn = %v, want Rejected", res)
	}

	release()
	if holder, active := leaseOnDisk(t, sess.ID); active {
		t.Fatalf("after the turn: lease still held by %q", holder)
	}
}

// TestHoldTurnLease_RenewsDuringALongTurn: a turn here routinely outlasts one
// lease, and an expired lease is no lease.
func TestHoldTurnLease_RenewsDuringALongTurn(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)
	prevLease, prevRenew := turnLease, turnLeaseRenew
	turnLease, turnLeaseRenew = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { turnLease, turnLeaseRenew = prevLease, prevRenew })

	release := holdTurnLease(sess)
	defer release()
	time.Sleep(3 * turnLease)
	if holder, active := leaseOnDisk(t, sess.ID); !active || holder != agent.EntryTUI {
		t.Fatalf("three lease lengths into the turn: lease %q active=%v, want %s held", holder, active, agent.EntryTUI)
	}
}

// TestHoldTurnLease_LeavesAnotherOwnersLeaseAlone: once another entry owns the
// session on disk, the lease there is that entry's. This process still thinks
// it owns the session — it never re-reads the transcript — and must neither
// overwrite that lease nor clear it when its own turn ends.
func TestHoldTurnLease_LeavesAnotherOwnersLeaseAlone(t *testing.T) {
	sess := boundSession(t, agent.EntryTUI)

	other, err := agent.LoadSession(sess.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	other.Bind(agent.EntryWeb, true)
	if err := other.Save(); err != nil {
		t.Fatalf("save takeover: %v", err)
	}
	if err := other.WriteLease(agent.EntryWeb, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("write lease: %v", err)
	}

	holdTurnLease(sess)()
	if holder, active := leaseOnDisk(t, sess.ID); !active || holder != agent.EntryWeb {
		t.Fatalf("lease %q active=%v, want the new owner's (%s) untouched", holder, active, agent.EntryWeb)
	}
}

// TestHoldTurnLease_DoesNotCreateATranscript: a session not saved yet is
// invisible to other processes; a lease record would create its transcript
// with no meta header, which lists as a nameless session.
func TestHoldTurnLease_DoesNotCreateATranscript(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	sess := agent.NewSession("m", "")
	sess.Bind(agent.EntryTUI, false)

	holdTurnLease(sess)()
	path, _ := sess.SavePath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("lease created a transcript for an unsaved session: %v", err)
	}
}
