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
