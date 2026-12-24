package pluginlog

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRecordKeepsARowOfAnUnknownLevel: a row whose level names no level file
// is kept in errors.jsonl with its level as given, never refused.
func TestRecordKeepsARowOfAnUnknownLevel(t *testing.T) {
	dir := t.TempDir()
	var screen bytes.Buffer
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	New("callmeter", "1.2.3", dir, &screen, func() time.Time { return at }).
		Record(Row{Level: "notice", Event: "probe", Msg: "kept", Where: "internal/pluginlog/pluginlog_test.go"})
	path := filepath.Join(dir, "errors.jsonl")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v; screen %q", path, err, screen.String())
	}
	want := `{"ts":"2026-11-01T12:00:00.000Z","plugin":"callmeter","version":"1.2.3","level":"notice","event":"probe","msg":"kept","where":"internal/pluginlog/pluginlog_test.go"}` + "\n"
	if string(got) != want {
		t.Errorf("%s = %q, want %q", path, got, want)
	}
	if screen.Len() != 0 {
		t.Errorf("screen = %q, want nothing", screen.String())
	}
}

// TestRecordCapsAFullLevelFile: a full level file moves to .1 and a log-capped
// row says so in warnings.jsonl; debug.jsonl is a ring, so its row stays in the
// fresh debug.jsonl at debug level and warnings.jsonl is untouched.
func TestRecordCapsAFullLevelFile(t *testing.T) {
	for _, tc := range []struct{ level, file string }{
		{"info", "info.jsonl"},
		{"debug", "debug.jsonl"},
	} {
		dir := t.TempDir()
		var screen bytes.Buffer
		at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
		logger := New("callmeter", "1.2.3", dir, &screen, func() time.Time { return at })
		if err := os.WriteFile(filepath.Join(dir, tc.file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(filepath.Join(dir, tc.file), CapBytes+1); err != nil {
			t.Fatal(err)
		}
		logger.Record(Row{Level: tc.level, Event: "e", Msg: "m", Where: "w"})
		read := func(name string) string {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if os.IsNotExist(err) {
				return ""
			}
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			return string(raw)
		}
		if st, err := os.Stat(filepath.Join(dir, tc.file+".1")); err != nil || st.Size() != CapBytes+1 {
			t.Errorf("%s.1 = %v, %v, want size %d", tc.file, st, err, CapBytes+1)
		}
		capped := `{"ts":"2026-11-01T12:00:00.000Z","plugin":"callmeter","version":"1.2.3","level":"LVL","event":"log-capped","msg":"level file exceeded 20971520 bytes; moved aside","where":"internal/pluginlog/pluginlog.go#Logger.write","detail":{"file":"FILE"}}` + "\n"
		row := `{"ts":"2026-11-01T12:00:00.000Z","plugin":"callmeter","version":"1.2.3","level":"LVL","event":"e","msg":"m","where":"w"}` + "\n"
		if tc.level == "debug" {
			want := strings.NewReplacer("LVL", "debug", "FILE", "debug.jsonl").Replace(capped + row)
			if got := read("debug.jsonl"); got != want {
				t.Errorf("debug.jsonl = %q, want %q", got, want)
			}
			if got := read("warnings.jsonl"); got != "" {
				t.Errorf("warnings.jsonl = %q, want it untouched", got)
			}
			continue
		}
		if got, want := read("info.jsonl"), strings.NewReplacer("LVL", "info").Replace(row); got != want {
			t.Errorf("info.jsonl = %q, want %q", got, want)
		}
		if got, want := read("warnings.jsonl"), strings.NewReplacer("LVL", "warning", "FILE", "info.jsonl").Replace(capped); got != want {
			t.Errorf("warnings.jsonl = %q, want %q", got, want)
		}
	}
}

// TestRecordStartsAFreshLineAfterATornAppend: an append cut short (a full disk) leaves a partial line; the next row
// starts on its own line, so at most the torn row is lost. A whole last line and an empty file gain nothing.
func TestRecordStartsAFreshLineAfterATornAppend(t *testing.T) {
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	row := `{"ts":"2026-11-01T12:00:00.000Z","plugin":"callmeter","version":"1.2.3","level":"error","event":"e","msg":"m","where":"w"}` + "\n"
	for _, tc := range []struct{ name, before, want string }{
		{"a torn row", `{"ts":"2026-11-01T11:`, `{"ts":"2026-11-01T11:` + "\n" + row},
		{"a whole row", "{}\n", "{}\n" + row},
		{"an empty file", "", row},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "errors.jsonl")
		if err := os.WriteFile(path, []byte(tc.before), 0o600); err != nil {
			t.Fatal(err)
		}
		var screen bytes.Buffer
		New("callmeter", "1.2.3", dir, &screen, func() time.Time { return at }).
			Record(Row{Level: "error", Event: "e", Msg: "m", Where: "w"})
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: read %s: %v; screen %q", tc.name, path, err, screen.String())
		}
		if string(got) != tc.want {
			t.Errorf("%s: %s = %q, want %q", tc.name, path, got, tc.want)
		}
	}
}
