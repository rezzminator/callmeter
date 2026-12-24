package meterentry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// statusPayload is a status line payload as Claude Code sends it, cut to the
// fields the meter reads and one it passes through untouched.
const statusPayload = `{"session_id":"sess-meter","model":{"id":"claude-opus-5-5"},"rate_limits":{` +
	`"five_hour":{"used_percentage":12,"resets_at":1786848660},"seven_day":{"used_percentage":73.5,"resets_at":1787122800}}}`

type meterLab struct {
	t     *testing.T
	state string
	seat  string
	env   map[string]string
}

func newMeterLab(t *testing.T) *meterLab {
	root := t.TempDir()
	lab := &meterLab{t: t, state: filepath.Join(root, "state"), seat: filepath.Join(root, "seat-2")}
	lab.env = map[string]string{paths.EnvHome: lab.state, "HOME": filepath.Join(root, "home"), "CLAUDE_CONFIG_DIR": lab.seat}
	if err := os.MkdirAll(lab.seat, 0o700); err != nil {
		t.Fatal(err)
	}
	return lab
}

func (lab *meterLab) signIn(account string) {
	lab.t.Helper()
	content := fmt.Sprintf(`{"oauthAccount":{"accountUuid":%q,"organizationUuid":"org-9",`+
		`"organizationRateLimitTier":"default_claude_max_20x","emailAddress":"someone@example.com"}}`, account)
	if err := os.WriteFile(filepath.Join(lab.seat, ".claude.json"), []byte(content), 0o600); err != nil {
		lab.t.Fatal(err)
	}
}

func (lab *meterLab) run(payload string) string {
	lab.t.Helper()
	var stdout, stderr bytes.Buffer
	if code := CLI(strings.NewReader(payload), &stdout, &stderr, func(name string) string { return lab.env[name] }); code != 0 {
		lab.t.Fatalf("exit code = %d, want 0", code)
	}
	if stderr.Len() != 0 {
		lab.t.Errorf("stderr = %q, want nothing from a clean run", stderr.String())
	}
	return stdout.String()
}

func (lab *meterLab) readings() []string {
	lab.t.Helper()
	store, err := callmeter.OpenDB(context.Background(), paths.Store(lab.state))
	if err != nil {
		lab.t.Fatalf("open store %s: %v", paths.Store(lab.state), err)
	}
	defer store.Close()
	rows, err := store.DB().Query(`SELECT meter, used_percentage, resets_at, COALESCE(account_uuid, '-'),
		COALESCE(organization_uuid, '-'), COALESCE(rate_limit_tier, '-'), seat_dir, session_id, host IS NOT NULL
		FROM meter_readings ORDER BY meter, used_percentage`)
	if err != nil {
		lab.t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var meter, account, org, tier, seat, session string
		var pct float64
		var resets int64
		var host bool
		if err := rows.Scan(&meter, &pct, &resets, &account, &org, &tier, &seat, &session, &host); err != nil {
			lab.t.Fatalf("scan: %v", err)
		}
		got = append(got, fmt.Sprintf("%s %g %d %s %s %s %s %s host=%v",
			meter, pct, resets, account, org, tier, strings.TrimPrefix(seat, filepath.Dir(lab.seat)+"/"), session, host))
	}
	return got
}

func TestMeterPassesThePayloadThroughAndRecordsEachMeterOnce(t *testing.T) {
	lab := newMeterLab(t)
	lab.signIn("acct-2")
	if out := lab.run(statusPayload); out != statusPayload {
		t.Fatalf("stdout = %q, want the payload unchanged", out)
	}
	lab.run(statusPayload) // a redraw: no new row
	lab.run(strings.Replace(statusPayload, `73.5`, `74`, 1))
	want := []string{
		"five_hour 12 1786848660000 acct-2 org-9 default_claude_max_20x seat-2 sess-meter host=true",
		"seven_day 73.5 1787122800000 acct-2 org-9 default_claude_max_20x seat-2 sess-meter host=true",
		"seven_day 74 1787122800000 acct-2 org-9 default_claude_max_20x seat-2 sess-meter host=true",
	}
	if got := lab.readings(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("meter_readings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMeterWithoutSignInKeysReadingsBySeat(t *testing.T) {
	lab := newMeterLab(t)
	lab.run(statusPayload)
	want := []string{
		"five_hour 12 1786848660000 - - - seat-2 sess-meter host=true",
		"seven_day 73.5 1787122800000 - - - seat-2 sess-meter host=true",
	}
	if got := lab.readings(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("meter_readings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMeterWithNoRateLimitsOpensNoStore(t *testing.T) {
	lab := newMeterLab(t)
	payload := `{"session_id":"s","model":{"id":"claude-opus-5-5"}}`
	if out := lab.run(payload); out != payload {
		t.Fatalf("stdout = %q, want the payload unchanged", out)
	}
	if _, err := os.Stat(paths.Store(lab.state)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("store %s exists (stat err %v), want none for a payload with no meters", paths.Store(lab.state), err)
	}
}

// TestMeterPassesAnOversizedPayloadWhole: past the size it records from, the
// payload still reaches the next command uncut.
func TestMeterPassesAnOversizedPayloadWhole(t *testing.T) {
	lab := newMeterLab(t)
	payload := strings.Repeat("x", 2*payloadLimit)
	var stdout, stderr bytes.Buffer
	code := CLI(strings.NewReader(payload), &stdout, &stderr, func(name string) string { return lab.env[name] })
	if code != 0 || stdout.String() != payload || stderr.Len() != 0 {
		t.Errorf("exit %d, %d bytes out, stderr %q; want 0, all %d bytes and nothing said", code, stdout.Len(), stderr.String(), len(payload))
	}
	if raw, err := os.ReadFile(filepath.Join(paths.LogDir(func(name string) string { return lab.env[name] }), "errors.jsonl")); err != nil ||
		!strings.Contains(string(raw), `"event":"meter-failed","msg":"meter failed: status line payload over 1048576 bytes: meters not read"`) {
		t.Errorf("errors.jsonl = %q (%v), want the meters said unread", raw, err)
	}
}

// TestMeterKeepsAReadingABusyStoreRefuses: the status line does not wait for
// the store; the reading is stored, and its run counted, by the next run.
func TestMeterKeepsAReadingABusyStoreRefuses(t *testing.T) {
	lab := newMeterLab(t)
	lab.run(statusPayload)
	holder, err := sqlitedb.OpenReadWrite(paths.Store(lab.state), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("hold the store: %v", err)
	}
	held := strings.Replace(statusPayload, `73.5`, `74`, 1)
	if out := lab.run(held); out != held {
		t.Errorf("stdout = %q, want the payload unchanged", out)
	}
	if _, err := holder.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	lab.run(`{"session_id":"s"}`)                            // no meter: it reaches the store, and counts itself alone
	lab.run(strings.Replace(statusPayload, `73.5`, `75`, 1)) // stores the kept one too
	if got := lab.readings(); len(got) != 4 || !strings.HasPrefix(got[2], "seven_day 74 ") {
		t.Errorf("readings = %q, want the kept 74 among the four", got)
	}
	store, err := callmeter.OpenDB(context.Background(), paths.Store(lab.state))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var counts string
	if err := store.DB().QueryRow(`SELECT group_concat(outcome || '/' || cause || ' ' || n, ', ') FROM (
		SELECT outcome, cause, sum(n) AS n FROM run_counts WHERE op = 'meter' GROUP BY outcome, cause ORDER BY cause)`).Scan(&counts); err != nil {
		t.Fatal(err)
	}
	if want := "done/nothing-owed 1, done/stored 3"; counts != want {
		t.Errorf("meter runs = %s, want %s", counts, want)
	}
}

// TestImportStoresPastReadingsOnce: the import format, kept whole or refused
// whole; a repeat adds nothing, and an earlier sighting alters no stored row.
func TestImportStoresPastReadingsOnce(t *testing.T) {
	line := func(at, pct, more string) string {
		return `{"time":"2026-09-01T` + at + `:00Z","account":"acct-1","meter":"seven_day","used_percentage":` + pct +
			`,"resets_at":"2026-09-04T06:00:00Z"` + more + "}\n"
	}
	lab := newMeterLab(t)
	for _, step := range []struct {
		name, input, stdout, stderr string
		code                        int
	}{
		{"new readings, out of order", line("11:00", "41", "") + "\n" + line("10:20", "40", `,"host":"box"`) + line("10:30", "40", ""), "callmeter: 3 readings read, 2 new\n", "", 0},
		{"another file's higher, earlier reading", line("09:00", "60", ""), "callmeter: 1 readings read, 1 new\n", "", 0},
		{"the first file again", line("10:20", "40", `,"host":"box"`) + line("11:00", "41", ""), "callmeter: 2 readings read, 0 new\n", "", 0},
		{"an earlier sighting", line("10:05", "40", ""), "callmeter: 1 readings read, 0 new\n", "", 0},
		{"one bad line refuses all", line("12:00", "42", "") + `{"time":"yesterday"}`, "", "line 2: parsing time", 1},
		{"a stray bracket", strings.TrimSpace(line("12:00", "42", "")) + "}", "", "line 1: more than one JSON value", 1},
		{"an endless line", line("12:00", "42", "") + strings.Repeat("x", payloadLimit+1), "", "line 2: bufio.Scanner: token too long", 1},
		{"no percentage", `{"time":"2026-09-01T12:00:00Z","account":"a","meter":"seven_day","resets_at":"2026-09-04T06:00:00Z"}`, "", "line 1: used_percentage must be a number of zero or more", 1},
		{"no reset time", `{"time":"2026-09-01T12:00:00Z","account":"a","meter":"seven_day","used_percentage":1}`, "", "line 1: time and resets_at are both required, in RFC 3339", 1},
		{"no account", strings.Replace(line("12:00", "1", ""), "acct-1", "", 1), "", "line 1: account and meter are both required", 1},
		{"an unknown key", line("12:00", "1", `,"seat":"x"`), "", `line 1: json: unknown field "seat"`, 1},
		{"a reading after its reset", strings.Replace(line("12:00", "1", ""), "2026-09-01", "2026-09-05", 1), "", "line 1: time is after resets_at", 1},
	} {
		var stdout, stderr bytes.Buffer
		code := Import(nil, strings.NewReader(step.input), &stdout, &stderr, func(name string) string { return lab.env[name] })
		if code != step.code || stdout.String() != step.stdout || !strings.HasPrefix(strings.TrimPrefix(stderr.String(), "callmeter import-readings: "), step.stderr) ||
			(step.stderr == "") != (stderr.Len() == 0) {
			t.Errorf("%s = %d, stdout %q, stderr %q; want %d, %q, %q", step.name, code, stdout.String(), stderr.String(), step.code, step.stdout, step.stderr)
		}
	}
	store, err := callmeter.OpenDB(context.Background(), paths.Store(lab.state))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var got string
	if err := store.DB().QueryRow(`SELECT group_concat(used_percentage || '@' || strftime('%H:%M', ts / 1000, 'unixepoch') || ' ' || COALESCE(host, '-'), ', ')
		FROM (SELECT * FROM meter_readings ORDER BY ts)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "60.0@09:00 -, 40.0@10:20 box, 41.0@11:00 -"; got != want {
		t.Errorf("stored readings = %s, want %s", got, want)
	}
}
