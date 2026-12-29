package callmeter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestReadTaskNoticesReadsOnlyIdAndStatus(t *testing.T) {
	at := time.Date(2026, 10, 1, 0, 52, 21, 292000000, time.UTC)
	attachment := taskNoticeLine("attachment", "a1", "completed", at)
	user := taskNoticeLine("user", "a1", "failed", at.Add(time.Second))
	// Real shape (a queued human prompt carrying an image): the prompt, or a
	// user message's content, is a content-block array, not a string,
	// {"type":"attachment","attachment":{"type":"queued_command","origin":{"kind":"human"},
	// "prompt":[{"type":"text","text":…},{"type":"image","source":{"type":…,"media_type":…,"data":…}}]}}.
	// A notice in that shape is read from its "text" blocks.
	asBlocks := func(line string) string {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		holder, key := entry["message"], "content"
		if entry["type"] == "attachment" {
			holder, key = entry["attachment"], "prompt"
		}
		fields, ok := holder.(map[string]any)
		if !ok {
			t.Fatalf("no %s to wrap in %s", key, line)
		}
		fields[key] = []any{
			map[string]any{"type": "text", "text": fields[key]},
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
		}
		out, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	human := strings.Replace(asBlocks(taskNoticeLine("attachment", "h1", "completed", at)), `"kind":"task-notification"`, `"kind":"human"`, 1)
	lines := []string{
		attachment, user, taskNoticeLine("user", "a2", "killed", at.Add(2*time.Second)),
		asBlocks(taskNoticeLine("attachment", "a3", "completed", at.Add(3*time.Second))),
		asBlocks(taskNoticeLine("user", "a3", "failed", at.Add(4*time.Second))),
		human,
		// Synthetic queue-operation shape from gym S2: content is not a notice.
		`{"type":"queue-operation","content":"<task-notification><task-id>queued</task-id><status>completed</status></task-notification>","timestamp":"2026-10-01T00:52:21.292Z"}`,
		`{"type":"attachment","task-notification": broken`,
		`not JSON and no notice marker`,
		strings.Replace(user, "<task-id>a1</task-id>", "", 1),
		strings.Replace(user, "<task-id>a1</task-id>", "<task-id></task-id>", 1),
		strings.Replace(user, "</task-id>", "", 1),
		strings.Replace(user, "<status>failed</status>", "", 1),
		strings.Replace(user, "<status>failed</status>", "<status></status>", 1),
		strings.Replace(user, "</status>", "", 1),
		strings.Replace(user, stamp(at.Add(time.Second)), "invalid", 1),
		strings.Replace(user, `"kind":"task-notification"`, `"kind":"peer"`, 1),
		strings.Replace(attachment, `"type":"queued_command"`, `"type":"other"`, 1),
		strings.Replace(attachment, `"kind":"task-notification"`, `"kind":"peer"`, 1),
		// File order is kept, including a final line without a newline.
		taskNoticeLine("attachment", "a1", "killed", at.Add(-time.Second)),
	}
	path := filepath.Join(t.TempDir(), "notices.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	// The broken line and the notice with no RFC 3339 time each cost that line
	// alone, counted, the first named by its byte offset.
	got, err := ReadTaskNotices(path)
	broken := len(strings.Join(lines[:7], "\n")) + 1
	wantErr := fmt.Sprintf("2 undecodable transcript line(s) skipped, the first: transcript %s at byte %d: "+
		"malformed task notice entry: invalid character 'b' looking for beginning of value", path, broken)
	if err == nil || err.Error() != wantErr {
		t.Fatalf("ReadTaskNotices error = %v, want %s", err, wantErr)
	}
	want := map[string][]int64{
		"a1": {at.UnixMilli(), at.Add(time.Second).UnixMilli(), at.Add(-time.Second).UnixMilli()}, "a2": {at.Add(2 * time.Second).UnixMilli()},
		"a3": {at.Add(3 * time.Second).UnixMilli(), at.Add(4 * time.Second).UnixMilli()},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadTaskNotices = %v, want %v", got, want)
	}
	if _, err := ReadTaskNotices(filepath.Join(t.TempDir(), "missing.jsonl")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing transcript error = %v, want fs.ErrNotExist", err)
	}
	if _, err := ReadTaskNotices(t.TempDir()); err == nil {
		t.Fatal("reading a directory succeeded")
	}
}

func TestFindRequests(t *testing.T) {
	path := filepath.Join("testdata", "transcript.jsonl")
	got, err := FindRequests(path, []string{"toolu_demo_A", "toolu_demo_B", "toolu_demo_C", "toolu_absent"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	want := map[string]RequestUsage{
		"toolu_demo_A": {
			MessageID:           "msg_demo_1",
			APIRequestID:        "req_demo_1",
			TS:                  1790119005062,
			Model:               "claude-haiku-4-5-20251001",
			InputTokens:         10,
			CacheReadTokens:     13689,
			CacheCreationTokens: 10789,
			ContextTokens:       10 + 13689 + 10789,
			OutputTokens:        276,
		},
		"toolu_demo_B": {
			MessageID:           "msg_demo_1",
			APIRequestID:        "req_demo_1",
			TS:                  1790119005300,
			Model:               "claude-haiku-4-5-20251001",
			InputTokens:         10,
			CacheReadTokens:     13689,
			CacheCreationTokens: 10789,
			ContextTokens:       10 + 13689 + 10789,
			OutputTokens:        276,
		},
	}
	// toolu_demo_C sits on the trailing partial line and toolu_absent nowhere:
	// both are absent, neither is an error.
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindRequests = %+v\nwant %+v", got, want)
	}
}

func TestFindRequestsUnreadableIsAnError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.jsonl")
	got, err := FindRequests(missing, []string{"toolu_demo_A"})
	if err == nil {
		t.Fatalf("FindRequests on a missing file = %v, nil; want an error", got)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %q does not name %s", err, missing)
	}
}

// TestABadTranscriptLineCostsThatLineAlone: a malformed line, and an assistant
// entry whose content is no block list, each cost only themselves: every other
// request is kept, beside an error counting them and naming the first by its
// path and byte offset.
func TestABadTranscriptLineCostsThatLineAlone(t *testing.T) {
	malformed, err := os.ReadFile(filepath.Join("testdata", "malformed.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	clean, err := os.ReadFile(filepath.Join("testdata", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.SplitAfter(string(malformed), "\n")[1] // the line holding toolu_x, cut mid-entry
	text := `{"type":"assistant","timestamp":"2026-09-22T23:16:39.000Z","message":{"id":"msg_text","model":"claude-haiku-4-5-20251001",` +
		`"content":"invented text","usage":{"input_tokens":2,"output_tokens":1}}}` + "\n"
	path := filepath.Join(t.TempDir(), "main.jsonl")
	if err := os.WriteFile(path, []byte(text+bad+string(clean)), 0o600); err != nil {
		t.Fatal(err)
	}
	badAt := len(text)
	malformedErr := fmt.Sprintf("transcript %s at byte %d: malformed entry: unexpected end of JSON input", path, badAt)

	found, err := FindRequests(path, []string{"toolu_x", "toolu_demo_A", "toolu_demo_B"})
	if want := "1 undecodable transcript line(s) skipped, the first: " + malformedErr; err == nil || err.Error() != want {
		t.Fatalf("FindRequests error = %v, want %s", err, want)
	}
	for _, id := range []string{"toolu_demo_A", "toolu_demo_B"} {
		if got := found[id]; got.MessageID != "msg_demo_1" || got.OutputTokens != 276 {
			t.Errorf("FindRequests[%s] = %+v, want msg_demo_1 at output 276", id, got)
		}
	}
	if _, ok := found["toolu_x"]; ok {
		t.Errorf("FindRequests found toolu_x on the malformed line")
	}

	read, err := ReadTranscript(path, "")
	wantErr := "2 undecodable transcript line(s) skipped, the first: transcript " + path +
		` at byte 0: assistant message "msg_text": content is not a block list: json: cannot unmarshal string into Go value of type []callmeter.toolUseBlock`
	if err == nil || err.Error() != wantErr {
		t.Fatalf("ReadTranscript error = %v, want %s", err, wantErr)
	}
	var ids []string
	for _, request := range read.Requests {
		ids = append(ids, request.MessageID)
	}
	if want := []string{"msg_text", "msg_demo_1", "msg_demo_2"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("ReadTranscript requests = %v, want %v", ids, want)
	}
	if got := read.Requests[0]; got.OutputTokens != 1 || got.TS != 1790118999000 || got.ToolUseIDs != nil {
		t.Errorf("msg_text = %+v, want its usage and time kept, no tool call", got)
	}
}

func TestSubagentTranscriptPath(t *testing.T) {
	got := SubagentTranscriptPath("/tmp/demo-config/projects/-tmp-demo-proj/sess-1.jsonl", "a1b2")
	if want := "/tmp/demo-config/projects/-tmp-demo-proj/sess-1/subagents/agent-a1b2.jsonl"; got != want {
		t.Fatalf("SubagentTranscriptPath = %q, want %q", got, want)
	}
}

// bigTranscript writes head, then filler user lines past FindRequests' first
// tail window, then tail: the shape of a long chat whose newest request is at
// the end.
func bigTranscript(t *testing.T, head, tail string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(head)
	filler := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 1000) +
		`"},"timestamp":"2026-09-22T23:16:40.000Z"}` + "\n"
	for b.Len() < 3<<20 {
		b.WriteString(filler)
	}
	b.WriteString(tail)
	path := filepath.Join(t.TempDir(), "big.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

const tailRequest = `{"type":"assistant","timestamp":"2026-09-22T23:17:00.000Z","message":{"id":"msg_tail",` +
	`"content":[{"type":"tool_use","id":"toolu_tail"}],"usage":{"input_tokens":1,"cache_read_input_tokens":2,` +
	`"cache_creation_input_tokens":3,"output_tokens":4}}}` + "\n"

// TestFindRequestsReadsTheTailFirst: the hook looks up the request it just
// saw, which sits at the end of a transcript that grows to tens of MB; the
// lookup reads the tail and never parses the head, so a malformed line far
// from the wanted ids blinds nothing.
func TestFindRequestsReadsTheTailFirst(t *testing.T) {
	path := bigTranscript(t, `{"type":"assistant","message":{"id":"msg_broken"`+"\n", tailRequest)
	got, err := FindRequests(path, []string{"toolu_tail"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	want := RequestUsage{
		MessageID: "msg_tail", TS: 1790119020000, InputTokens: 1, CacheReadTokens: 2, CacheCreationTokens: 3,
		ContextTokens: 6, OutputTokens: 4,
	}
	if !reflect.DeepEqual(got["toolu_tail"], want) {
		t.Fatalf("toolu_tail = %+v, want %+v", got["toolu_tail"], want)
	}
}

// TestFindRequestsFallsBackToTheWholeFile: an id older than the tail window is
// still found.
func TestFindRequestsFallsBackToTheWholeFile(t *testing.T) {
	head := strings.NewReplacer("toolu_tail", "toolu_head", "msg_tail", "msg_head").Replace(tailRequest)
	path := bigTranscript(t, head, "")
	got, err := FindRequests(path, []string{"toolu_head", "toolu_absent"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	if got["toolu_head"].MessageID != "msg_head" || len(got) != 1 {
		t.Fatalf("FindRequests = %+v, want only toolu_head from msg_head", got)
	}
}

// usageEntry is one assistant transcript line holding one tool_use block, its
// usage object as given.
func usageEntry(message, toolUseID, stopReason, usage string) string {
	return `{"type":"assistant","timestamp":"2026-09-22T23:17:00.000Z","message":{"id":"` + message +
		`","model":"claude-sonnet-4-5","stop_reason":` + stopReason + `,"content":[{"type":"tool_use","id":"` + toolUseID +
		`"}],"usage":` + usage + `}}` + "\n"
}

// TestFindRequestsReadsTheTokenSplit: the usage of a real transcript (a
// cache_creation object with both lifetimes) yields the whole split, the model
// and the stop reason; a usage with no cache_creation object leaves the 5m and
// 1h counts nil, never zero.
func TestFindRequestsReadsTheTokenSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "split.jsonl")
	transcript := usageEntry("msg_split", "toolu_split", `"tool_use"`,
		`{"input_tokens":2,"cache_creation_input_tokens":5206,"cache_read_input_tokens":12015,"output_tokens":374,`+
			`"cache_creation":{"ephemeral_1h_input_tokens":5206,"ephemeral_5m_input_tokens":0}}`) +
		usageEntry("msg_flat", "toolu_flat", `null`,
			`{"input_tokens":7,"cache_creation_input_tokens":8,"cache_read_input_tokens":9,"output_tokens":1}`)
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := FindRequests(path, []string{"toolu_split", "toolu_flat"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	want := map[string]RequestUsage{
		"toolu_split": {
			MessageID: "msg_split", TS: 1790119020000, Model: "claude-sonnet-4-5", StopReason: "tool_use",
			InputTokens: 2, CacheReadTokens: 12015, CacheCreationTokens: 5206,
			CacheCreation5m: Ptr(int64(0)), CacheCreation1h: Ptr(int64(5206)),
			ContextTokens: 2 + 12015 + 5206, OutputTokens: 374,
		},
		"toolu_flat": {
			MessageID: "msg_flat", TS: 1790119020000, Model: "claude-sonnet-4-5",
			InputTokens: 7, CacheReadTokens: 9, CacheCreationTokens: 8, ContextTokens: 7 + 9 + 8, OutputTokens: 1,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindRequests = %+v\nwant %+v", got, want)
	}
}

// TestFindRequestsWidensPastALargeTail: the wanted tool_use sits on the first
// line of a transcript over 8 MiB; FindRequests widens its window until it
// reaches it, and an id the file never holds is absent without an error.
func TestFindRequestsWidensPastALargeTail(t *testing.T) {
	const first = `{"type":"assistant","message":{"model":"claude-haiku-4-5-20251001","id":"msg_large_1","type":"message",` +
		`"role":"assistant","content":[{"type":"tool_use","id":"toolu_large_first","name":"Read","input":{"file_path":"/tmp/demo-proj/a.txt"}}],` +
		`"usage":{"input_tokens":3,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":11}},` +
		`"requestId":"req_large_1","timestamp":"2026-09-22T23:16:45.062Z","cwd":"/tmp/demo-proj","sessionId":"sess-large"}` + "\n"
	filler := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 4000) + `"},` +
		`"timestamp":"2026-09-22T23:16:46.000Z","cwd":"/tmp/demo-proj","sessionId":"sess-large"}` + "\n"
	var transcript strings.Builder
	transcript.WriteString(first)
	for transcript.Len() <= 8<<20 {
		transcript.WriteString(filler)
	}
	if transcript.Len() <= 8*requestTailWindow {
		t.Fatalf("the transcript is %d bytes, want over 8 tail windows", transcript.Len())
	}
	path := filepath.Join(t.TempDir(), "large.jsonl")
	if err := os.WriteFile(path, []byte(transcript.String()), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	got, err := FindRequests(path, []string{"toolu_large_first", "toolu_large_absent"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	usage, ok := got["toolu_large_first"]
	if !ok || usage.MessageID != "msg_large_1" || usage.ContextTokens != 3+7+5 {
		t.Errorf("toolu_large_first = %+v (found %v), want msg_large_1 with context 15", usage, ok)
	}
	if _, ok := got["toolu_large_absent"]; ok {
		t.Error("an id the transcript never holds is in the map")
	}
}

// TranscriptAPIError reads the error kind of the `<synthetic>` message an API
// error leaves where a model answer would be, only when it is the
// transcript's last message; a non-kind error string reads as "unknown", so no
// message text ever leaves the transcript.
func TestTranscriptAPIError(t *testing.T) {
	const (
		prompt = `{"type":"user","timestamp":"2026-09-23T09:00:00.000Z","message":{"role":"user","content":"invented prompt"}}`
		answer = `{"type":"assistant","timestamp":"2026-09-23T09:00:01.000Z","message":{"id":"msg-demo-ok","model":"claude-demo","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"invented answer"}]}}`
		tail   = `{"type":"last-prompt","sessionId":"s-demo"}` + "\n" + `{"type":"cost-state","sessionId":"s-demo"}`
	)
	refusal := func(kind string) string {
		return `{"type":"assistant","timestamp":"2026-09-23T09:00:01.000Z","isApiErrorMessage":true,"error":"` + kind +
			`","message":{"id":"msg-demo-err","model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","content":[{"type":"text","text":"invented refusal text"}]}}`
	}
	cases := []struct {
		name, body, want string
	}{
		{"refused then bookkeeping", prompt + "\n" + refusal("oauth_org_not_allowed") + "\n" + tail + "\n", "oauth_org_not_allowed"},
		{"refused, no trailing newline", prompt + "\n" + refusal("rate_limit"), "rate_limit"},
		{"error not a kind", prompt + "\n" + refusal("Weekly Limit: invented refusal text") + "\n", "unknown"},
		{"no error field", prompt + "\n" + strings.Replace(refusal("x"), `"error":"x",`, "", 1) + "\n", "unknown"},
		{"answered", prompt + "\n" + answer + "\n" + tail + "\n", ""},
		{"refused, then answered", prompt + "\n" + refusal("rate_limit") + "\n" + prompt + "\n" + answer + "\n", ""},
		{"refused, then a new prompt", prompt + "\n" + refusal("rate_limit") + "\n" + prompt + "\n", ""},
		{"partial last line", prompt + "\n" + refusal("rate_limit") + "\n" + `{"type":"assist`, "rate_limit"},
		{"empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "t.jsonl")
			if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
				t.Fatalf("write transcript: %v", err)
			}
			got, err := TranscriptAPIError(path)
			if err != nil {
				t.Fatalf("TranscriptAPIError: %v", err)
			}
			if got != c.want {
				t.Errorf("TranscriptAPIError = %q, want %q", got, c.want)
			}
		})
	}
	t.Run("refusal before a large tail", func(t *testing.T) {
		big := `{"type":"attachment","pad":"` + strings.Repeat("x", 2*requestTailWindow) + `"}`
		path := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(path, []byte(prompt+"\n"+refusal("rate_limit")+"\n"+big+"\n"), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
		if got, err := TranscriptAPIError(path); err != nil || got != "rate_limit" {
			t.Errorf("TranscriptAPIError = %q, %v, want rate_limit", got, err)
		}
	})
	t.Run("malformed line", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(path, []byte(prompt+"\n{bad\n"), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
		if _, err := TranscriptAPIError(path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("TranscriptAPIError err = %v, want one naming %s", err, path)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		if _, err := TranscriptAPIError(filepath.Join(t.TempDir(), "absent.jsonl")); err == nil {
			t.Error("TranscriptAPIError on an absent file returned no error")
		}
	})
}

// multiBlockMessage is one model message as Claude Code writes it: one entry
// per content block, all sharing the id, the usage repeated as it stood when
// the block was written; only the last entry carries the final output_tokens
// and stop_reason.
func multiBlockMessage(id string, toolUseIDs ...string) string {
	usage := func(output int) string {
		return fmt.Sprintf(`{"input_tokens":3,"cache_read_input_tokens":40,"cache_creation_input_tokens":5,"output_tokens":%d}`, output)
	}
	text := `{"type":"assistant","timestamp":"2026-09-23T01:00:00.000Z","message":{"id":"` + id +
		`","model":"claude-opus-4-1","stop_reason":null,"content":[{"type":"thinking","thinking":"invented"}],"usage":` + usage(8) + `}}` + "\n"
	for i, toolUseID := range toolUseIDs {
		stop, output := `null`, 8
		if i == len(toolUseIDs)-1 {
			stop, output = `"tool_use"`, 643
		}
		text += fmt.Sprintf(`{"type":"assistant","timestamp":"2026-09-23T01:00:0%d.000Z","message":{"id":"%s","model":"claude-opus-4-1",`+
			`"stop_reason":%s,"content":[{"type":"tool_use","id":"%s","name":"Bash","input":{}}],"usage":%s}}`+"\n",
			i+1, id, stop, toolUseID, usage(output))
		text += `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + toolUseID + `","content":"ok"}]}}` + "\n"
	}
	return text
}

// TestFindRequestsTakesTheMessagesFinalEntry: a message of several tool_use
// blocks is several entries; the request of every one of its calls is the
// message's final usage and stop reason, never the partial usage of the entry
// naming the call (the store kept output 8 against 643 and no stop reason).
func TestFindRequestsTakesTheMessagesFinalEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocks.jsonl")
	if err := os.WriteFile(path, []byte(multiBlockMessage("msg_blocks", "toolu_first", "toolu_second", "toolu_last")), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := FindRequests(path, []string{"toolu_first", "toolu_second"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	for _, id := range []string{"toolu_first", "toolu_second"} {
		r := got[id]
		if r.MessageID != "msg_blocks" || r.OutputTokens != 643 || r.StopReason != "tool_use" || r.ContextTokens != 48 {
			t.Errorf("request of %s = %+v, want msg_blocks with output 643, stop tool_use, context 48", id, r)
		}
	}
}

// TestReadRequestsReadsEveryRequestAtItsFinalUsage: ReadRequests returns each
// message once, in order, at its last entry's usage and stop reason, a reply
// with no tool call included, with the prompt it answered; the synthetic
// message is no request, and a message no entry gives usage is one with its
// token counts unknown (NoUsage), as FindRequests finds it; final follows the
// last assistant entry.
func TestReadRequestsReadsEveryRequestAtItsFinalUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.jsonl")
	reply := func(stop string, output int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-09-23T01:00:09.000Z","message":{"id":"msg_reply","model":"claude-opus-4-1",`+
			`"stop_reason":%s,"content":[{"type":"text","text":"invented reply"}],"usage":{"input_tokens":1,"cache_read_input_tokens":90,`+
			`"cache_creation_input_tokens":2,"output_tokens":%d}}}`+"\n", stop, output)
	}
	transcript := `{"type":"user","promptId":"prompt-invented-1","message":{"role":"user","content":"invented"}}` + "\n" +
		multiBlockMessage("msg_blocks", "toolu_first", "toolu_last") +
		`{"type":"assistant","timestamp":"2026-09-23T01:00:08.000Z","message":{"id":"msg_nousage","model":"claude-opus-4-1",` +
		`"content":[{"type":"tool_use","id":"toolu_nousage","name":"Bash","input":{}}]}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-09-23T01:00:08.500Z","message":{"id":"msg_synthetic","model":"<synthetic>",` +
		`"stop_reason":"stop_sequence","content":[],"usage":{"input_tokens":0,"output_tokens":0}}}` + "\n" +
		reply(`null`, 4)
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	requests, final, err := ReadRequests(path)
	if err != nil {
		t.Fatalf("ReadRequests: %v", err)
	}
	if final {
		t.Errorf("final = true before the reply's last entry")
	}
	if err := os.WriteFile(path, []byte(transcript+reply(`"end_turn"`, 212)), 0o600); err != nil {
		t.Fatal(err)
	}
	requests, final, err = ReadRequests(path)
	if err != nil {
		t.Fatalf("ReadRequests: %v", err)
	}
	if !final {
		t.Errorf("final = false after an end_turn entry")
	}
	want := []TranscriptRequest{
		{
			RequestUsage: RequestUsage{
				MessageID: "msg_blocks", TS: 1790125200000, Model: "claude-opus-4-1", StopReason: "tool_use",
				InputTokens: 3, CacheReadTokens: 40, CacheCreationTokens: 5, ContextTokens: 48, OutputTokens: 643,
			},
			PromptID: "prompt-invented-1", ToolUseIDs: []string{"toolu_first", "toolu_last"},
			ToolUses: []ToolUse{{ID: "toolu_first", Name: "Bash", Input: json.RawMessage(`{}`)}, {ID: "toolu_last", Name: "Bash", Input: json.RawMessage(`{}`)}},
		},
		{
			RequestUsage: RequestUsage{MessageID: "msg_nousage", NoUsage: true, TS: 1790125208000, Model: "claude-opus-4-1"},
			PromptID:     "prompt-invented-1", ToolUseIDs: []string{"toolu_nousage"},
			ToolUses: []ToolUse{{ID: "toolu_nousage", Name: "Bash", Input: json.RawMessage(`{}`)}},
		},
		{
			RequestUsage: RequestUsage{
				MessageID: "msg_reply", TS: 1790125209000, Model: "claude-opus-4-1", StopReason: "end_turn",
				InputTokens: 1, CacheReadTokens: 90, CacheCreationTokens: 2, ContextTokens: 93, OutputTokens: 212,
			},
			PromptID: "prompt-invented-1", EndTS: 1790125209000,
		},
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("ReadRequests = %+v\nwant %+v", requests, want)
	}
	found, err := FindRequests(path, []string{"toolu_nousage"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	if want := (RequestUsage{MessageID: "msg_nousage", NoUsage: true, TS: 1790125208000, Model: "claude-opus-4-1"}); !reflect.DeepEqual(found["toolu_nousage"], want) {
		t.Errorf("FindRequests = %+v, want %+v", found, want)
	}
}

// TestTranscriptTimestampErrorStatesOnlyItsSize: an assistant entry whose
// timestamp does not parse is an error naming the message id and the
// timestamp's size, never the value, which may be any text.
func TestTranscriptTimestampErrorStatesOnlyItsSize(t *testing.T) {
	const private = "SENTINEL private words"
	path := filepath.Join(t.TempDir(), "main.jsonl")
	entry := `{"type":"assistant","timestamp":"` + private + `","message":{"id":"msg_badtime","model":"claude-opus-4-1",` +
		`"content":[{"type":"tool_use","id":"toolu_badtime","name":"Bash","input":{}}],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(path, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	found, findErr := FindRequests(path, []string{"toolu_badtime"})
	requests, _, readErr := ReadRequests(path)
	want := fmt.Sprintf(`1 undecodable transcript line(s) skipped, the first: transcript %s at byte 0: `+
		`assistant message "msg_badtime": timestamp of %d bytes is not RFC 3339`, path, len(private))
	for name, err := range map[string]error{"FindRequests": findErr, "ReadRequests": readErr} {
		if err == nil || err.Error() != want {
			t.Errorf("%s error = %v, want %s", name, err, want)
		}
	}
	// The request is kept, its time unknown (0).
	if got := found["toolu_badtime"]; got.MessageID != "msg_badtime" || got.TS != 0 || got.OutputTokens != 1 {
		t.Errorf("FindRequests = %+v, want msg_badtime with TS 0 and output 1", found)
	}
	if len(requests) != 1 || requests[0].MessageID != "msg_badtime" || requests[0].TS != 0 ||
		!reflect.DeepEqual(requests[0].ToolUseIDs, []string{"toolu_badtime"}) {
		t.Errorf("ReadRequests = %+v, want msg_badtime with TS 0 and its call", requests)
	}
}

// TranscriptTurnEnd is how the transcript ends its latest turn and the
// entry's own timestamp in Unix ms, which a rebuilt turn end is stamped with: a
// StopFailure for an API-error entry, a Stop for an answer ending the turn,
// none for a turn still awaiting its answer or interrupted; 0 when there is no
// turn end or the entry's timestamp is no RFC 3339.
func TestTranscriptTurnEnd(t *testing.T) {
	const (
		prompt  = `{"type":"user","timestamp":"2026-09-23T09:00:00.000Z","message":{"role":"user","content":"invented prompt"}}`
		answer  = `{"type":"assistant","timestamp":"2026-09-23T09:00:01.000Z","message":{"id":"msg-demo-ok","model":"claude-demo","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"invented answer"}]}}`
		tool    = `{"type":"assistant","timestamp":"2026-09-23T09:00:01.000Z","message":{"id":"msg-demo-tool","model":"claude-demo","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_demo","name":"Bash","input":{}}]}}`
		result  = `{"type":"user","timestamp":"2026-09-23T09:00:02.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_demo","content":"invented output"}]}}`
		halted  = `{"type":"assistant","timestamp":"2026-09-23T09:00:01.000Z","message":{"id":"msg-demo-int","model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","content":[{"type":"text","text":"invented interruption"}]}}`
		summary = `{"type":"system","subtype":"stop_hook_summary","timestamp":"2026-09-23T09:00:03.000Z"}`
	)
	refusal := func(stamp string) string {
		return `{"type":"assistant",` + stamp + `"isApiErrorMessage":true,"error":"model_not_found",` +
			`"message":{"id":"msg-demo-err","model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","content":[{"type":"text","text":"invented refusal text"}]}}`
	}
	cases := []struct {
		name, body, event, kind string
		ts                      int64
	}{
		{"timestamped", prompt + "\n" + refusal(`"timestamp":"2026-09-23T09:00:01.250Z",`) + "\n", EventStopFailure, "model_not_found", 1790154001250},
		{"no timestamp", prompt + "\n" + refusal("") + "\n", EventStopFailure, "model_not_found", 0},
		{"unparsable timestamp", prompt + "\n" + refusal(`"timestamp":"yesterday",`) + "\n", EventStopFailure, "model_not_found", 0},
		{"answered", prompt + "\n" + answer + "\n", EventStop, "", 1790154001000},
		{"answered, then bookkeeping", prompt + "\n" + answer + "\n" + summary + "\n", EventStop, "", 1790154001000},
		{"tool call awaiting its result", prompt + "\n" + tool + "\n", "", "", 0},
		{"tool result awaiting the answer", prompt + "\n" + tool + "\n" + result + "\n", "", "", 0},
		{"interrupted", prompt + "\n" + halted + "\n", "", "", 0},
		{"prompt awaiting the answer", answer + "\n" + prompt + "\n", "", "", 0},
		{"empty", "", "", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "t.jsonl")
			if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
				t.Fatalf("write transcript: %v", err)
			}
			end, err := TranscriptTurnEnd(path)
			if err != nil {
				t.Fatalf("TranscriptTurnEnd: %v", err)
			}
			if want := (TurnEnd{Event: c.event, ErrorType: c.kind, TS: c.ts}); end != want {
				t.Errorf("TranscriptTurnEnd = %+v, want %+v", end, want)
			}
		})
	}
	// A line that does not decode, or an assistant entry whose message is no
	// object, costs that line alone: the last good message's end stands,
	// beside an error naming the line.
	for _, c := range []struct{ name, line, err string }{
		{"malformed line", `{bad`, "malformed entry: invalid character 'b' looking for beginning of object key string"},
		{"message no object", `{"type":"assistant","timestamp":"2026-09-23T09:00:02.000Z","message":"invented"}`,
			"malformed assistant message: json: cannot unmarshal string into Go value of type callmeter.turnMessage"},
	} {
		path := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(path, []byte(prompt+"\n"+answer+"\n"+c.line+"\n"), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
		end, err := TranscriptTurnEnd(path)
		want := fmt.Sprintf("1 undecodable transcript line(s) skipped, the first: transcript %s at byte %d: %s", path, len(prompt)+len(answer)+2, c.err)
		if err == nil || err.Error() != want {
			t.Errorf("%s: TranscriptTurnEnd error = %v, want %s", c.name, err, want)
		}
		if wantEnd := (TurnEnd{Event: EventStop, TS: 1790154001000}); end != wantEnd {
			t.Errorf("%s: TranscriptTurnEnd = %+v, want %+v", c.name, end, wantEnd)
		}
	}
	if _, err := TranscriptTurnEnd(filepath.Join(t.TempDir(), "absent.jsonl")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("TranscriptTurnEnd on a missing transcript = %v, want an error wrapping fs.ErrNotExist", err)
	}
}

// marksFixture is real Claude Code 2.1.289 lines (sanitized): a prompt, two
// replies carrying output_tokens_details, a stop_hook_summary and the
// turn_duration after it, a second prompt answered by a reply of an older
// version with no details, a compact_boundary and two cost-state lines.
const marksFixture = "testdata/transcript-marks.jsonl"

const (
	marksPrompt1 = "af8da24f-ac08-45b1-9c9e-b2015b11f360"
	marksPrompt2 = "11111111-2222-4333-8444-555555555555"
)

func readMarksFixture(t *testing.T) TranscriptRead {
	t.Helper()
	read, err := ReadTranscript(marksFixture, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	return read
}

// writeMarksVariant writes the fixture with each of its replacements applied
// (a value changed in place, never a shape made up) and reads it.
func readMarksVariant(t *testing.T, replacements ...string) (TranscriptRead, error) {
	t.Helper()
	raw, err := os.ReadFile(marksFixture)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for i := 0; i < len(replacements); i += 2 {
		if !strings.Contains(text, replacements[i]) {
			t.Fatalf("fixture lacks %q", replacements[i])
		}
		text = strings.Replace(text, replacements[i], replacements[i+1], 1)
	}
	path := filepath.Join(t.TempDir(), "main.jsonl")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return ReadTranscript(path, "")
}

func TestReadTranscriptThinkingTokens(t *testing.T) {
	read := readMarksFixture(t)
	got := map[string]*int64{}
	for _, request := range read.Requests {
		got[request.MessageID] = request.ThinkingTokens
	}
	if len(got) != 3 {
		t.Fatalf("requests = %v, want 3", got)
	}
	if v := got["msg_011Cfg5BFXP8ktxFkALGfUL3"]; v == nil || *v != 118 {
		t.Errorf("thinking of the reply with 118 = %v, want 118", v)
	}
	if v := got["msg_011Cfg5GzuUN3vDHbBc86k21"]; v == nil || *v != 0 {
		t.Errorf("thinking of the reply with an explicit 0 = %v, want 0", v)
	}
	if v, ok := got["msg_01ApKzvSCV54JEQyKJBGg11V"]; !ok || v != nil {
		t.Errorf("thinking of the reply with no output_tokens_details = %v, want nil (a missing count is never zero)", v)
	}
	var usage RequestUsage
	for _, request := range read.Requests {
		if request.ThinkingTokens != nil && *request.ThinkingTokens == 118 {
			usage = request.RequestUsage
		}
	}
	var request Request
	ApplyUsage(&request, usage)
	if request.ThinkingTokens == nil || *request.ThinkingTokens != 118 {
		t.Errorf("ApplyUsage thinking = %v, want 118", request.ThinkingTokens)
	}
}

func TestReadTranscriptThinkingTokensLastEntryWins(t *testing.T) {
	entry := func(output, thinking int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-09-23T01:00:09.000Z","message":{"id":"msg_one","model":"m",`+
			`"content":[],"usage":{"input_tokens":1,"output_tokens":%d,"output_tokens_details":{"thinking_tokens":%d}}}}`+"\n", output, thinking)
	}
	path := filepath.Join(t.TempDir(), "main.jsonl")
	if err := os.WriteFile(path, []byte(entry(10, 3)+entry(40, 25)), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := ReadTranscript(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Requests) != 1 || read.Requests[0].ThinkingTokens == nil || *read.Requests[0].ThinkingTokens != 25 {
		t.Fatalf("requests = %+v, want one at thinking 25", read.Requests)
	}
}

// iterationsFixture is one real Claude Code 2.1.250 message (sanitized, its
// content replaced by invented text): six entries of a tool_use reply whose
// usage.iterations holds the attempt on the requested model (type message) and
// the fallback model's answer (type fallback_message).
const iterationsFixture = "testdata/transcript-iterations.jsonl"

// TestRequestIterations: every reader of a request (FindRequests for a batch,
// ReadTranscript for a sweep or recovery) carries the usage.iterations entries
// that are not the message itself, at their index in the array and with the
// transcript's numbers, and ApplyUsage copies them onto the requests row; a
// usage whose only iteration is the message carries none.
func TestRequestIterations(t *testing.T) {
	want := []Iteration{{
		Seq: 1, Type: "fallback_message", Model: "claude-opus-4-8",
		InputTokens: Ptr(int64(2)), CacheReadTokens: Ptr(int64(69945)), CacheCreationTokens: Ptr(int64(574)),
		CacheCreation5m: Ptr(int64(0)), CacheCreation1h: Ptr(int64(574)), OutputTokens: Ptr(int64(4474)),
	}}
	found, err := FindRequests(iterationsFixture, []string{"toolu_014JkUzhmaYhbiYoEPErJ4dL"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	if got := found["toolu_014JkUzhmaYhbiYoEPErJ4dL"].Iterations; !reflect.DeepEqual(got, want) {
		t.Errorf("FindRequests iterations = %+v, want %+v", got, want)
	}
	read, err := ReadTranscript(iterationsFixture, "")
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	if len(read.Requests) != 1 || !reflect.DeepEqual(read.Requests[0].Iterations, want) {
		t.Fatalf("ReadTranscript requests = %+v, want one carrying %+v", read.Requests, want)
	}
	var request Request
	ApplyUsage(&request, read.Requests[0].RequestUsage)
	if !reflect.DeepEqual(request.Iterations, want) {
		t.Errorf("ApplyUsage iterations = %+v, want %+v", request.Iterations, want)
	}
	for _, request := range readMarksFixture(t).Requests {
		if request.Iterations != nil {
			t.Errorf("request %s of the marks fixture (one message iteration) carries %+v, want none", request.MessageID, request.Iterations)
		}
	}
}

func TestReadTranscriptCompaction(t *testing.T) {
	marks := readMarksFixture(t).Marks
	want := []Compaction{{
		EntryID: "4c8d0498-fbb2-45a0-b6ac-7279953c4fd7", TS: 1791113158553, Trigger: "auto",
		PreTokens: Ptr(int64(333677)), PostTokens: Ptr(int64(18677)), CumulativeDroppedTokens: Ptr(int64(315000)), DurationMS: Ptr(int64(72119)),
	}}
	if !reflect.DeepEqual(marks.Compactions, want) {
		t.Fatalf("Compactions = %+v\nwant %+v", marks.Compactions, want)
	}
	read, err := readMarksVariant(t, `"trigger":"auto"`, `"trigger":"Not A Label"`)
	if err != nil {
		t.Fatal(err)
	}
	if got := read.Marks.Compactions[0].Trigger; got != "" {
		t.Errorf("trigger of the wrong shape = %q, want it dropped", got)
	}
}

func TestReadTranscriptCostStateTheLastWins(t *testing.T) {
	cost := readMarksFixture(t).Marks.Cost
	want := &CostState{
		SessionID: "sess-demo", CostUSD: Ptr(59.30682170000001), APIMS: Ptr(int64(9190688)), APINoRetryMS: Ptr(int64(9181361)),
		ToolMS: Ptr(int64(3682088)), WallMS: Ptr(int64(53062358)), Started: Ptr(int64(1791065248155)),
		ModelCosts: map[string]float64{"claude-opus-5-5": 45.53485040000004, "claude-sonnet-5-5": 13.771971300000002},
	}
	if !reflect.DeepEqual(cost, want) {
		t.Fatalf("Cost = %+v\nwant %+v", cost, want)
	}
	read, err := readMarksVariant(t, `"claude-sonnet-5-5":{`, `"not a model key!":{`,
		`"claude-sonnet-5-5":{`, `"not a model key!":{`)
	if err != nil {
		t.Fatal(err)
	}
	if got := read.Marks.Cost.ModelCosts; len(got) != 1 || got["claude-opus-5-5"] != 45.53485040000004 {
		t.Errorf("model costs with a key of the wrong shape = %v, want only the opus key", got)
	}
}

func TestReadTranscriptStopHooks(t *testing.T) {
	marks := readMarksFixture(t).Marks
	if len(marks.StopHooks) != 1 {
		t.Fatalf("StopHooks = %+v, want 1", marks.StopHooks)
	}
	hook := marks.StopHooks[0]
	if hook.EntryID != "8b7a2d0e-b849-4d10-a191-b1cd766d87f3" || hook.PromptID != marksPrompt1 || hook.TS != 1791065682790 ||
		hook.HookCount != 4 || hook.HookErrors != 0 {
		t.Errorf("stop hook = %+v", hook)
	}
	type run struct {
		name     string
		bytes    int64
		duration *int64
	}
	var got []run
	for _, h := range hook.Hooks {
		got = append(got, run{h.Name, h.CommandBytes, h.DurationMS})
	}
	want := []run{
		{"notify.sh", int64(len("$CLAUDE_PROJECT_DIR/.claude/scripts/notify.sh stop")), Ptr(int64(139))},
		{"guard-stamp.sh", int64(len("$CLAUDE_PROJECT_DIR/.claude/scripts/guard-stamp.sh stop")), Ptr(int64(66))},
		{"codex-sync.sh", int64(len("$CLAUDE_PROJECT_DIR/.claude/scripts/codex-sync.sh sync")), Ptr(int64(30))},
		{"callmeter", int64(len("${CLAUDE_PLUGIN_ROOT}/libexec/callmeter hook")), nil},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("hook runs = %+v\nwant %+v", got, want)
	}
	read, err := readMarksVariant(t, `"hookErrors":[]`, `"hookErrors":["placeholder","placeholder"]`)
	if err != nil {
		t.Fatal(err)
	}
	if n := read.Marks.StopHooks[0].HookErrors; n != 2 {
		t.Errorf("HookErrors with two listed = %d, want 2", n)
	}
}

func TestReadTranscriptTurnDurationTakesThePrecedingPrompt(t *testing.T) {
	marks := readMarksFixture(t).Marks
	want := []TurnDuration{{
		EntryID: "463cc8cc-6d27-4c84-b49d-06fa061a443b", TS: 1791065682814, PromptID: marksPrompt1,
		DurationMS: Ptr(int64(81557)), MessageCount: Ptr(int64(60)), BackgroundAgents: Ptr(int64(4)),
	}}
	if !reflect.DeepEqual(marks.TurnDurations, want) {
		t.Fatalf("TurnDurations = %+v\nwant %+v", marks.TurnDurations, want)
	}
}

// Claude Code at times writes one turn_duration line twice, under two uuids:
// one turn, kept under the first. A line differing in its timestamp, durationMs
// or messageCount is another, and so is one with no timestamp.
func TestReadTranscriptKeepsOneTurnDurationPerTurn(t *testing.T) {
	line := func(uuid, timestamp, duration, count string) string {
		return `{"type":"system","subtype":"turn_duration","uuid":"` + uuid + `"` + timestamp + duration + count + `}`
	}
	const (
		at, later = `,"timestamp":"2030-01-01T00:00:21Z"`, `,"timestamp":"2030-01-01T00:00:21.001Z"`
		ms, other = `,"durationMs":900`, `,"durationMs":901`
		n, more   = `,"messageCount":6`, `,"messageCount":7`
	)
	for _, c := range []struct {
		name   string
		second string
		want   []string
	}{
		{"the same three under another uuid", line("b", at, ms, n), []string{"a"}},
		{"another timestamp", line("b", later, ms, n), []string{"a", "b"}},
		{"another duration", line("b", at, other, n), []string{"a", "b"}},
		{"another message count", line("b", at, ms, more), []string{"a", "b"}},
		{"no duration", line("b", at, "", n), []string{"a", "b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "main.jsonl")
			if err := os.WriteFile(path, []byte(line("a", at, ms, n)+"\n"+c.second+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			read, err := ReadTranscript(path, "")
			if err != nil {
				t.Fatalf("ReadTranscript: %v", err)
			}
			var got []string
			for _, d := range read.Marks.TurnDurations {
				got = append(got, d.EntryID)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("turn duration entries = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReadTranscriptMarkLineRules(t *testing.T) {
	raw, err := os.ReadFile(marksFixture)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	// An entry with no uuid is keyed by its line: "line#" and the first 16 hex
	// digits of the line's SHA-256.
	read, err := readMarksVariant(t, `"uuid":"4c8d0498-fbb2-45a0-b6ac-7279953c4fd7"`, `"nouuid":"x"`)
	if err != nil {
		t.Fatal(err)
	}
	var boundary string
	for _, line := range lines {
		if strings.Contains(line, "4c8d0498-fbb2-45a0-b6ac-7279953c4fd7") {
			boundary = strings.Replace(strings.TrimSpace(line), `"uuid":"4c8d0498-fbb2-45a0-b6ac-7279953c4fd7"`, `"nouuid":"x"`, 1)
		}
	}
	sum := sha256.Sum256([]byte(boundary))
	if got := read.Marks.Compactions; len(got) != 1 || got[0].EntryID != "line#"+hex.EncodeToString(sum[:])[:16] || got[0].TS != 1791113158553 {
		t.Errorf("a compact_boundary with no uuid gave %+v, want one keyed line#%s", got, hex.EncodeToString(sum[:])[:16])
	}
	var turn string
	for _, line := range lines {
		if strings.Contains(line, `"turn_duration"`) {
			turn = line
		}
	}
	cutTurn := turn[:strings.Index(turn, "turn_duration")+20] // names the mark, ends inside it
	dir := t.TempDir()
	// A partial last mark line is a writer mid-append: skipped.
	partial := filepath.Join(dir, "partial.jsonl")
	if err := os.WriteFile(partial, []byte(strings.Join(lines, "")+cutTurn), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTranscript(partial, ""); err != nil {
		t.Errorf("a partial last mark line: %v, want it skipped", err)
	}
	// Any other malformed mark line costs that line alone: every other mark
	// and request is kept, beside an error naming the path.
	malformed := filepath.Join(dir, "malformed.jsonl")
	if err := os.WriteFile(malformed, []byte(cutTurn+"\n"+strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err = ReadTranscript(malformed, "")
	if want := "1 undecodable transcript line(s) skipped, the first: transcript " + malformed +
		" at byte 0: malformed entry: invalid character '\\n' in string"; err == nil || err.Error() != want {
		t.Errorf("a malformed mark line: %v, want %s", err, want)
	}
	if len(read.Requests) != 3 || len(read.Marks.TurnDurations) != 1 || len(read.Marks.Compactions) != 1 {
		t.Errorf("a malformed mark line kept %d requests, %d turn durations, %d compactions; want 3, 1, 1",
			len(read.Requests), len(read.Marks.TurnDurations), len(read.Marks.Compactions))
	}
	// A mark whose fields do not decode is dropped alone; one whose time is no
	// RFC 3339 is kept with TS 0, unknown; each is counted.
	for _, c := range []struct {
		name, from, to, err string
		kept                func(TranscriptMarks) bool
	}{
		{"compaction", `"preTokens":333677`, `"preTokens":"many"`,
			"malformed compact_boundary entry: json: cannot unmarshal string into Go struct field .compactMetadata.preTokens of type float64",
			func(m TranscriptMarks) bool {
				return len(m.Compactions) == 0 && len(m.StopHooks) == 1 && len(m.TurnDurations) == 1
			}},
		{"stop-hook summary", `"hookErrors":[]`, `"hookErrors":5`,
			"malformed stop_hook_summary entry: json: cannot unmarshal number into Go struct field .hookErrors of type []jsontext.Value",
			func(m TranscriptMarks) bool {
				return len(m.StopHooks) == 0 && len(m.Compactions) == 1 && len(m.TurnDurations) == 1
			}},
		{"turn duration", `"durationMs":81557`, `"durationMs":"long"`,
			"malformed turn_duration entry: json: cannot unmarshal string into Go struct field .durationMs of type float64",
			func(m TranscriptMarks) bool {
				return len(m.TurnDurations) == 0 && len(m.StopHooks) == 1 && len(m.Compactions) == 1
			}},
		{"cost-state", `"totalCostUSD":59.30682170000001`, `"totalCostUSD":"dear"`,
			"malformed cost-state entry: json: cannot unmarshal string into Go struct field .totalCostUSD of type float64",
			func(m TranscriptMarks) bool {
				return m.Cost != nil && *m.Cost.CostUSD == 59.30682170000001 && len(m.Compactions) == 1
			}},
		{"compaction time", `"timestamp":"2026-10-04T11:25:58.553Z"`, `"timestamp":"yesterday"`,
			"mark entry: timestamp of 9 bytes is not RFC 3339",
			func(m TranscriptMarks) bool {
				return len(m.Compactions) == 1 && m.Compactions[0].TS == 0 && *m.Compactions[0].PreTokens == 333677
			}},
	} {
		read, err := readMarksVariant(t, c.from, c.to)
		if err == nil || !strings.HasPrefix(err.Error(), "1 undecodable transcript line(s) skipped, the first: transcript ") ||
			!strings.HasSuffix(err.Error(), c.err) {
			t.Errorf("%s: error = %v, want one bad line: %s", c.name, err, c.err)
		}
		if len(read.Requests) != 3 || !c.kept(read.Marks) {
			t.Errorf("%s: kept %d requests, marks %+v; want 3 requests and every other mark", c.name, len(read.Requests), read.Marks)
		}
	}
}

func TestHookName(t *testing.T) {
	sum := func(command string) string {
		digest := sha256.Sum256([]byte(command))
		return "#" + hex.EncodeToString(digest[:])[:8]
	}
	for command, want := range map[string]string{
		"$CLAUDE_PROJECT_DIR/.claude/scripts/notify.sh stop":      "notify.sh",
		"${CLAUDE_PLUGIN_ROOT}/libexec/callmeter hook":            "callmeter",
		"/usr/local/bin/tool":                                     "tool",
		"CALLMETER_HOME=/tmp/x FOO=1 ${CLAUDE_PLUGIN_ROOT}/bin/x": "x",
		`"/opt/hooks/stop.sh" --flag`:                             "stop.sh",
		"bash /opt/hooks/after-turn.sh":                           "after-turn.sh",
		"sh -e /opt/hooks/after-turn.sh arg":                      "after-turn.sh",
		"python3 -u /opt/hooks/summarize.py":                      "summarize.py",
		"uv run scripts/gate.py":                                  "gate.py",
		"node":                                                    "node",
		"":                                                        "#e3b0c442",
		"$(curl evil)":                                            sum("$(curl evil)"),
		"/opt/hooks/wé.sh":                                        sum("/opt/hooks/wé.sh"),
		"./" + strings.Repeat("a", 65):                            sum("./" + strings.Repeat("a", 65)),
		"CALLMETER_HOME=/tmp/x":                                   sum("CALLMETER_HOME=/tmp/x"),
		"$CLAUDE_PROJECT_DIR/.claude/scripts/guard-stamp.sh stop": "guard-stamp.sh",
		"$CLAUDE_PROJECT_DIR/.claude/scripts/codex-sync.sh sync":  "codex-sync.sh",
		"npx prettier --check .":                                  "npx",
		"python3 hook.py":                                         "hook.py",
		"/opt/hooks/Tool":                                         sum("/opt/hooks/Tool"),
		"terminal-notifier -message done":                         sum("terminal-notifier -message done"),
		// Free prose never yields a word of itself.
		"I want to verify the change before stopping": sum("I want to verify the change before stopping"),
		"Check":         sum("Check"),
		"check it now":  sum("check it now"),
		"Node.js first": sum("Node.js first"),
	} {
		if got := HookName(command); got != want {
			t.Errorf("HookName(%q) = %q, want %q", command, got, want)
		}
	}
}

// A prompt-type hook (its entry carries promptText, its command the prompt
// itself) and a command that reads as prose are named prompt# and a hash: no
// word of the prompt reaches any table. Invented prompt text only.
func TestPromptHookNeverStoresItsText(t *testing.T) {
	const prompt = "Zebrafinch wants the quokka ledger reconciled before this turn ends, then a short marmoset summary."
	const prose = "Please confirm the wombat tally"
	async := `{"command":"${CLAUDE_PLUGIN_ROOT}/libexec/callmeter hook"}`
	read, err := readMarksVariant(t, async, async+
		`,{"command":"`+prompt+`","durationMs":5058,"promptText":"`+prompt+`"},{"command":"`+prose+`","durationMs":12}`)
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	sum := func(command string) string {
		digest := sha256.Sum256([]byte(command))
		return "prompt#" + hex.EncodeToString(digest[:])[:8]
	}
	var names []string
	for _, run := range read.Marks.StopHooks[0].Hooks {
		names = append(names, run.Name)
	}
	if want := []string{"notify.sh", "guard-stamp.sh", "codex-sync.sh", "callmeter", sum(prompt), sum(prose)}; !reflect.DeepEqual(names, want) {
		t.Fatalf("hook names = %v, want %v", names, want)
	}
	if got := read.Marks.StopHooks[0].Hooks[4].CommandBytes; got != int64(len(prompt)) {
		t.Errorf("prompt hook command_bytes = %d, want %d", got, len(prompt))
	}
	store := openTestStore(t)
	putMarks(t, store, "", 5000, read.Marks)
	words := map[string]bool{}
	for _, word := range strings.Fields(prompt + " " + prose) {
		words[strings.Trim(word, ",.")] = true
	}
	tables, err := store.DB().Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	var names2 []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names2 = append(names2, name)
	}
	if err := errors.Join(tables.Err(), tables.Close()); err != nil {
		t.Fatal(err)
	}
	for _, table := range names2 {
		rows, err := store.DB().Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			for i, value := range values {
				text := fmt.Sprint(value)
				if b, ok := value.([]byte); ok {
					text = string(b)
				}
				for _, word := range strings.FieldsFunc(text, func(r rune) bool { return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') }) {
					if words[word] && len(word) > 4 || text == "Zebrafinch" || text == "Please" {
						t.Errorf("%s.%s holds the prompt word %q: %q", table, columns[i], word, text)
					}
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRequestsCarryTheAPIRequestID: the requestId of a message's entries (the
// API request id the cost ledger keys by) lands on its request whether the
// request is found by a tool call or read whole; an entry with no requestId
// leaves it empty.
func TestRequestsCarryTheAPIRequestID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ids.jsonl")
	entry := func(message, requestID, toolUseID, stop string) string {
		id := ""
		if requestID != "" {
			id = `"requestId":"` + requestID + `",`
		}
		return `{"type":"assistant",` + id + `"timestamp":"2026-09-22T23:17:00.000Z","message":{"id":"` + message +
			`","model":"claude-sonnet-4-5","stop_reason":` + stop + `,"content":[{"type":"tool_use","id":"` + toolUseID +
			`"}],"usage":{"input_tokens":1,"output_tokens":2}}}` + "\n"
	}
	transcript := entry("msg_a", "req_invented_a", "toolu_a", `null`) + entry("msg_a", "req_invented_a", "toolu_a2", `"tool_use"`) +
		entry("msg_b", "", "toolu_b", `"tool_use"`)
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := FindRequests(path, []string{"toolu_a", "toolu_b"})
	if err != nil {
		t.Fatalf("FindRequests: %v", err)
	}
	if got := found["toolu_a"].APIRequestID; got != "req_invented_a" {
		t.Errorf("FindRequests toolu_a APIRequestID = %q, want req_invented_a", got)
	}
	if got := found["toolu_b"].APIRequestID; got != "" {
		t.Errorf("FindRequests toolu_b APIRequestID = %q, want empty", got)
	}
	read, _, err := ReadRequests(path)
	if err != nil {
		t.Fatalf("ReadRequests: %v", err)
	}
	if len(read) != 2 || read[0].APIRequestID != "req_invented_a" || read[1].APIRequestID != "" {
		t.Errorf("ReadRequests APIRequestIDs = %+v, want req_invented_a then empty", read)
	}
	request := Request{}
	ApplyUsage(&request, read[0].RequestUsage)
	if request.APIRequestID == nil || *request.APIRequestID != "req_invented_a" {
		t.Errorf("ApplyUsage APIRequestID = %v, want req_invented_a", request.APIRequestID)
	}
	ApplyUsage(&request, read[1].RequestUsage)
	if request.APIRequestID != nil {
		t.Errorf("ApplyUsage APIRequestID = %v for a message with no requestId, want NULL", *request.APIRequestID)
	}
}
