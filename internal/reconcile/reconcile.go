// Package reconcile compares a callmeter store with the Claude Code transcripts
// and omp session files of the same chats, parsed here on their own: nothing of
// internal/callmeter's or internal/omp's readers or derivations is reused. Entry points:
//
//   - Command: `callmeter reconcile`, one chat or a random sample, per chat
//     equal, differs or unknowable (chat.go).
//   - Audit: the development check over a store snapshot (audit.go).
//
// Other files: compare.go, the Audit's comparisons and allowlist; store.go,
// the Audit's read of a snapshot; transcript.go, the transcript parser; omp.go,
// the one of omp's files.
package reconcile
