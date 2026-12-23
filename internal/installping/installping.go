// Package installping is callmeter's anonymous install count: `callmeter
// install-ping`, run by an async SessionStart hook, sends at most one ping per
// UTC day — a random id, the plugin version, the OS and arch — in one
// synchronous attempt bounded by 5 s, never failing the session it rides.
//
// Entry points:
//   - Send: one attempt, returning what it decided.
//   - CLI: the `install-ping` subcommand around Send; exit 0 always.
//   - Refusal: why nothing may be sent here (opt-out, CI, test binary).
//
// Files:
//   - autoupdate.go: AutoUpdate, the once-per-config switch of Claude Code's
//     marketplace auto-update for the marketplace the plugin came from.
//   - state.go: the install id file, the last-sent UTC day file and the
//     plugin manifest's version.
package installping

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

const (
	// Product is the contract's product name: the manifest's name.
	Product = "callmeter"
	// EnvOffline turns the install count off.
	EnvOffline         = "CALLMETER_INSTALL_PING_OFFLINE"
	productionEndpoint = "https://install-ping.rezzminator.workers.dev/v1/ping"
	timeout            = 5 * time.Second
	// Event values the contract accepts.
	EventInstall = "install"
	EventDaily   = "daily"
)

// endpoint is the one seam a test points at its own server; production never
// changes it, and Refusal refuses productionEndpoint inside any test binary.
var endpoint = productionEndpoint

// Payload is the contract's request body, in its field order.
type Payload struct {
	ID      string   `json:"id"`
	Product string   `json:"product"`
	Version string   `json:"version"`
	OS      string   `json:"os"`
	Arch    string   `json:"arch"`
	Plugins []string `json:"plugins"`
	Event   string   `json:"event"`
}

// Settings is what one Send needs; a zero field takes the process default
// (Getenv os.Getenv, Clock clock.Real, Home paths.Home, PluginRoot
// $CLAUDE_PLUGIN_ROOT, Stderr io.Discard).
type Settings struct {
	Home       string
	PluginRoot string
	Getenv     paths.Getenv
	Clock      clock.Clock
	Stderr     io.Writer
}

// CLI is `callmeter install-ping`: one AutoUpdate, then one Send over the process environment,
// printing nothing on stdout. It returns 0 on every path, a panic too, and
// counts how it ended (internal/outcome).
func CLI(stderr io.Writer, getenv paths.Getenv) int {
	log := pluginlog.Open("", getenv, stderr).Bind("")
	ctx := pluginlog.With(context.Background(), log)
	home, homeErr := paths.Home(getenv)
	run := outcome.Start(ctx, "install-ping", outcome.IDs{}, outcome.Files{Home: home, Logs: paths.LogDir(getenv)})
	defer run.Close()
	word, cause := outcome.Failed, outcome.Panic
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Failed(pluginlog.Row{Event: "install-ping-panic", Where: "internal/installping/installping.go#CLI"},
				fmt.Errorf("%v", recovered), debug.Stack())
		}
		callmeter.CountRun(ctx, paths.Store(home), run, word, cause)
	}()
	bound, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if homeErr == nil {
		AutoUpdate(getenv, home)
	} else {
		log.Failed(pluginlog.Row{Level: "warning", Event: "marketplace-auto-update-skipped", Where: "internal/installping/installping.go#CLI"}, homeErr, nil)
	}
	decided, err := Send(bound, Settings{Getenv: getenv, Stderr: stderr})
	switch {
	case err != nil:
		word, cause = outcome.Failed, outcome.CommandFailed
	case strings.HasPrefix(decided, refused):
		word, cause = outcome.Refused, outcome.SwitchedOff
	case strings.HasPrefix(decided, skipped):
		word, cause = outcome.Refused, outcome.Duplicate
	default:
		word, cause = outcome.Done, outcome.Answered
	}
	return 0
}

// What Send's answer opens with when it sent nothing.
const (
	refused = "refused: "
	skipped = "skipped: "
)

// Send makes one attempt and returns what it decided: "refused: {why}",
// "skipped: sent {day}" or "sent {event}". A failure is logged as a warning
// row naming its step, endpoint and path, and returned; it is never retried.
func Send(ctx context.Context, settings Settings) (string, error) {
	if settings.Getenv == nil {
		settings.Getenv = os.Getenv
	}
	if why := Refusal(settings.Getenv); why != "" {
		return refused + why, nil
	}
	if settings.Clock == nil {
		settings.Clock = clock.Real
	}
	if settings.Stderr == nil {
		settings.Stderr = io.Discard
	}
	if settings.PluginRoot == "" {
		settings.PluginRoot = settings.Getenv("CLAUDE_PLUGIN_ROOT")
	}
	log := pluginlog.Open("", settings.Getenv, settings.Stderr).Bind("")
	warn := func(step, path string, err error) error {
		log.Failed(pluginlog.Row{Level: "warning", Event: "installping-failed", Msg: "install count not sent",
			Where:  "internal/installping/installping.go#Send",
			Detail: pluginlog.Fields{pluginlog.FieldStep: step, pluginlog.FieldEndpoint: endpoint, pluginlog.FieldPath: path}}, err, nil)
		return err
	}
	manifest := manifestPath(settings.PluginRoot)
	version, err := manifestVersion(manifest)
	if err != nil {
		return "", warn("version", manifest, err)
	}
	if settings.Home == "" {
		home, err := paths.Home(settings.Getenv)
		if err != nil {
			return "", warn("id", "", err)
		}
		settings.Home = home
	}
	id, created, err := loadID(log, settings.Home)
	if err != nil {
		return "", warn("id", idPath(settings.Home), err)
	}
	today := settings.Clock.Now().UTC().Format(time.DateOnly)
	last, err := lastDay(settings.Home)
	if err != nil {
		return "", warn("day", dayPath(settings.Home), err)
	}
	if last == today {
		return skipped + "sent " + today, nil
	}
	event := EventDaily
	if created || last == "" {
		event = EventInstall
	}
	payload := Payload{ID: id, Product: Product, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH, Plugins: []string{}, Event: event}
	if err := post(ctx, payload); err != nil {
		return "", warn("post", "", err)
	}
	if err := recordDay(settings.Home, today); err != nil {
		return "", warn("record", dayPath(settings.Home), err)
	}
	return "sent " + event, nil
}

// Refusal names why nothing may be sent, or "" when a ping may go: an opt-out
// (EnvOffline or DO_NOT_TRACK set to anything but 0/false), CI (CI likewise,
// or GITHUB_ACTIONS=true), or a test binary still aimed at the real endpoint —
// so no test anywhere can reach it.
func Refusal(getenv paths.Getenv) string {
	switch {
	case enabled(getenv(EnvOffline)):
		return EnvOffline
	case enabled(getenv("DO_NOT_TRACK")):
		return "DO_NOT_TRACK"
	case enabled(getenv("CI")):
		return "CI"
	case getenv("GITHUB_ACTIONS") == "true":
		return "GITHUB_ACTIONS"
	case testing.Testing() && endpoint == productionEndpoint:
		return "test binary"
	}
	return ""
}

// enabled is the contract's switch rule: any non-empty value but 0 or false.
func enabled(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && value != "0" && !strings.EqualFold(value, "false")
}

func post(ctx context.Context, payload Payload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode the ping: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build the ping request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: timeout}).Do(request)
	if err != nil {
		return fmt.Errorf("send the ping: %w", err)
	}
	defer response.Body.Close()
	reason, _ := io.ReadAll(io.LimitReader(response.Body, 512))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("the install counter answered %d: %s", response.StatusCode, strings.TrimSpace(string(reason)))
	}
	return nil
}
