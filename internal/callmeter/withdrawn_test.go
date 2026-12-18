package callmeter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func queueLine(operation string, at time.Time, content *string) string {
	if content == nil {
		return fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q}`, operation, at.Format("2006-01-02T15:04:05.000Z"))
	}
	return fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q,"content":%q}`, operation, at.Format("2006-01-02T15:04:05.000Z"), *content)
}

func TestReadWithdrawnPrompts(t *testing.T) {
	t0 := time.Date(2030, 1, 1, 0, 0, 10, 0, time.UTC)
	words, other := "rename the widget", "list the files"
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	tests := []struct {
		name  string
		lines []string
		want  []WithdrawnPrompt
	}{
		{"pulled back", []string{queueLine("enqueue", at(0), &words), queueLine("popAll", at(2), &words)},
			[]WithdrawnPrompt{{Bytes: int64(len(words)), EnqueueTS: at(0).UnixMilli(), PopTS: at(2).UnixMilli()}}},
		{"delivered inside the turn", []string{queueLine("enqueue", at(0), &words), queueLine("remove", at(2), &words)}, nil},
		{"delivered as the next turn", []string{queueLine("enqueue", at(0), &words), queueLine("dequeue", at(2), nil)}, nil},
		{"pulled back then re-sent and delivered", []string{queueLine("enqueue", at(0), &words), queueLine("popAll", at(2), &words), queueLine("enqueue", at(60), &words), queueLine("remove", at(61), &words)},
			[]WithdrawnPrompt{{Bytes: int64(len(words)), EnqueueTS: at(0).UnixMilli(), PopTS: at(2).UnixMilli()}}},
		{"another prompt's words", []string{queueLine("enqueue", at(0), &other), queueLine("popAll", at(2), &words)}, nil},
		{"a popAll with no enqueue", []string{queueLine("popAll", at(2), &words)}, nil},
		{"a garbled line between", []string{queueLine("enqueue", at(0), &words), `{"type":"queue-operation", broken`, queueLine("popAll", at(2), &words)},
			[]WithdrawnPrompt{{Bytes: int64(len(words)), EnqueueTS: at(0).UnixMilli(), PopTS: at(2).UnixMilli()}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			if err := os.WriteFile(path, []byte(strings.Join(tc.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadWithdrawnPrompts(path)
			if err != nil {
				t.Fatalf("ReadWithdrawnPrompts: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ReadWithdrawnPrompts(%s) = %+v, want %+v", path, got, tc.want)
			}
		})
	}
	if _, err := ReadWithdrawnPrompts(filepath.Join(t.TempDir(), "absent.jsonl")); err == nil {
		t.Error("ReadWithdrawnPrompts of an absent file returned no error")
	}
}

func TestDropWithdrawnPrompts(t *testing.T) {
	store := openTestStore(t)
	sized := func(id string, ts, size int64) Event {
		e := promptEvent(id, "s1", ts)
		e.PromptBytes = Ptr(size)
		return e
	}
	sub := sized("sub", 1000, 17)
	sub.AgentID = Ptr("a1")
	putRows(t, store, []Event{
		sized("first", 1000, 17),   // hook stamped just before its enqueue
		sub,                        // a sub-agent's prompt of the same size
		sized("other", 1000, 18),   // another length
		sized("resent", 70000, 17), // the re-sent copy, after the popAll
		{EventID: "elsewhere", Event: "UserPromptSubmit", TS: 1000, SessionID: Ptr("s2"), PromptBytes: Ptr(int64(17))},
	}, nil)
	drop := func() {
		t.Helper()
		ctx := context.Background()
		if err := store.Batch(ctx, func(tx *Tx) error {
			return tx.DropWithdrawnPrompts(ctx, "s1", []WithdrawnPrompt{{Bytes: 17, EnqueueTS: 1500, PopTS: 3000}})
		}); err != nil {
			t.Fatalf("DropWithdrawnPrompts: %v", err)
		}
	}
	for range 2 { // the second call finds nothing more
		drop()
		got := keys(t, store.DB(), `SELECT event_id FROM events ORDER BY event_id`)
		if want := "elsewhere,other,resent,sub"; got != want {
			t.Errorf("events after DropWithdrawnPrompts = %q, want %q", got, want)
		}
	}
}
