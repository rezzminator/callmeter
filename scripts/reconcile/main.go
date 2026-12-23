// Command reconcile is a dev-only check, never shipped as a command of its own:
// internal/reconcile.Audit. It compares every session a callmeter store
// snapshot recorded against the Claude Code transcripts of that session, parsed
// there on their own (the judge is never the thing being judged: nothing of
// internal/callmeter's transcript readers or derivations is reused), and prints
// every mismatch by class.
//
// It prints ids, counts, token numbers, tool and event names only, never a
// command, prompt or message text.
//
// Usage, from the repository root:
//
//	go run ./scripts/reconcile --db /tmp/callmeter/audit/snap/reconcile/callmeter.db
//
// With no --since the window opens at the snapshot's earliest session: all
// history.
//
// A state not yet due at --until (a call still running, a provisional request
// with no fill due, a Bash call no report has parsed yet) prints as PENDING and
// is counted apart: the window's end, never a mismatch.
//
// Exit 0: every mismatch is explained (allowlisted or expected). Exit 1: an unexplained mismatch, or
// no session compared. Exit 2: the check could not run.
package main

import (
	"os"

	"github.com/rezzminator/callmeter/internal/reconcile"
)

func main() {
	os.Exit(reconcile.Audit(os.Args[1:], os.Stdout, os.Stderr))
}
