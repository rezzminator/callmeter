package report

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// seedEvents stores one event of each value source, two SessionStart startup
// events, a notification typed by its detail and one whose detail is not JSON.
func seedEvents(t *testing.T, store *callmeter.Store) {
	t.Helper()
	p := callmeter.Ptr[string]
	for _, e := range []callmeter.Event{
		{EventID: "s1", Event: "SessionStart", TS: ms(5 * time.Hour), SessionID: p("s1"), Source: p("startup")},
		{EventID: "s2", Event: "SessionStart", TS: ms(4 * time.Hour), SessionID: p("s2"), Source: p("startup")},
		{EventID: "s3", Event: "SessionStart", TS: ms(3 * time.Hour), SessionID: p("s1"), Source: p("resume"), Reason: p("ignored")},
		{EventID: "n1", Event: "Notification", TS: ms(2 * time.Hour), SessionID: p("s1"), Detail: callmeter.Ptr(callmeter.Sanitized(`{"notification_type":"idle_prompt"}`))},
		{EventID: "n2", Event: "Notification", TS: ms(2 * time.Hour), SessionID: p("s1"), Detail: callmeter.Ptr(callmeter.Sanitized(`{bad`))},
		{EventID: "i1", Event: "InstructionsLoaded", TS: ms(time.Hour), SessionID: p("s1"), LoadReason: p("session_start")},
		{EventID: "c1", Event: "PreCompact", TS: ms(time.Hour), SessionID: p("s1"), Trigger: p("auto")},
		{EventID: "x1", Event: "UserPromptExpansion", TS: ms(time.Hour), SessionID: p("s1"), CommandName: p("commit")},
		{EventID: "t1", Event: "TaskCreated", TS: ms(time.Hour), SessionID: p("s1"), ToolName: p("Bash"), AgentType: p("Explore")},
		{EventID: "f1", Event: "StopFailure", TS: ms(time.Hour), SessionID: p("s1"), ErrorType: p("rate_limit")},
		{EventID: "e1", Event: "SessionEnd", TS: ms(30 * time.Minute), SessionID: p("s1"), Reason: p("clear")},
	} {
		seedEvent(t, store, e)
	}
}

func TestEventsCountsByKindAndValueWithFirstAndLast(t *testing.T) {
	store := openStore(t)
	seedEvents(t, store)
	exec(t, store, `INSERT INTO compactions (entry_id, session_id, ts, source) VALUES ('c1', 's1', ?, NULL), ('inferred:q', 's1', ?, 'inferred')`,
		ms(time.Hour), ms(time.Hour))
	table, err := Events(context.Background(), store, Filter{}, chatOf)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	hasNote(t, table, "compactions: 1 recorded, 1 inferred from a context that fell by half")
	wantHeader(t, table, "EVENT", "VALUE", "COUNT", "FIRST", "LAST")
	wantRows(t, table,
		"SessionStart|startup|2|2026-09-23 07:00|2026-09-23 08:00",
		"InstructionsLoaded|session_start|1|2026-09-23 11:00|2026-09-23 11:00",
		"Notification||1|2026-09-23 10:00|2026-09-23 10:00",
		"Notification|idle_prompt|1|2026-09-23 10:00|2026-09-23 10:00",
		"PreCompact|auto|1|2026-09-23 11:00|2026-09-23 11:00",
		"SessionEnd|clear|1|2026-09-23 11:30|2026-09-23 11:30",
		"SessionStart|resume|1|2026-09-23 09:00|2026-09-23 09:00",
		"StopFailure|rate_limit|1|2026-09-23 11:00|2026-09-23 11:00",
		"TaskCreated|Bash|1|2026-09-23 11:00|2026-09-23 11:00",
		"UserPromptExpansion|commit|1|2026-09-23 11:00|2026-09-23 11:00",
	)
}

func TestEventsFiltersNarrowAndLimitCaps(t *testing.T) {
	store := openStore(t)
	seedEvents(t, store)
	seedSession(t, store, callmeter.Session{SessionID: "s2", TS: ms(4 * time.Hour), Cwd: callmeter.Ptr("/w/p")})
	ctx := context.Background()
	for name, c := range map[string]struct {
		filter Filter
		want   int
	}{
		"session":   {Filter{Session: "s2"}, 1},
		"project":   {Filter{Project: "/w/p"}, 1},
		"agentType": {Filter{AgentType: "Explore"}, 1},
		"since":     {Filter{Since: testNow.Add(-45 * time.Minute)}, 1},
		"limit":     {Filter{Limit: 3}, 3},
	} {
		table, err := Events(ctx, store, c.filter, chatOf)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(table.Rows) != c.want {
			t.Errorf("%s rows = %v, want %d", name, rowsOf(table), c.want)
		}
	}
}

// A SessionEnd of a session that never started is counted under its reason
// like any other, and a note says how many of them end such a session.
func TestEventsNotesSessionEndsOfSessionsThatNeverStarted(t *testing.T) {
	store := openStore(t)
	seedEvents(t, store)
	seedEvent(t, store, callmeter.Event{
		EventID: "e9", Event: callmeter.EventSessionEnd, TS: ms(10 * time.Minute), SessionID: callmeter.Ptr("s9"),
		Reason: callmeter.Ptr("prompt_input_exit"),
	})
	ctx := context.Background()
	table, err := Events(ctx, store, Filter{}, chatOf)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	want := "1 SessionEnd events end a session that never started (no SessionStart, nothing ran; see the sessions topic)"
	if !slices.Contains(table.Notes, want) {
		t.Errorf("notes = %q, want %q", table.Notes, want)
	}
	if table, err = Events(ctx, store, Filter{Session: "s1"}, chatOf); err != nil {
		t.Fatalf("Events s1: %v", err)
	}
	for _, note := range table.Notes {
		if strings.Contains(note, "never started") {
			t.Errorf("s1 notes = %q, want no never-started note outside the filter", table.Notes)
		}
	}
}
