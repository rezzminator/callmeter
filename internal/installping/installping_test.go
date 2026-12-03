package installping

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

const storedID = "3f9c2a7e-1b4d-4e8a-9c2f-6d1e0b7a5c43"

// counter is a stand-in install counter: it keeps every request and answers status.
type counter struct {
	mu       sync.Mutex
	requests []string
	types    []string
	status   int
}

func serve(t *testing.T, status int) *counter {
	t.Helper()
	c := &counter{status: status}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.requests = append(c.requests, r.Method+" "+r.URL.Path+" "+string(body))
		c.types = append(c.types, r.Header.Get("Content-Type"))
		c.mu.Unlock()
		w.WriteHeader(c.status)
		if c.status >= 400 {
			io.WriteString(w, "invalid body: version\n")
		}
	}))
	t.Cleanup(server.Close)
	previous := endpoint
	endpoint = server.URL + "/v1/ping"
	t.Cleanup(func() { endpoint = previous })
	return c
}

func (c *counter) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.requests...)
}

func request(id, event string) string {
	return `POST /v1/ping {"id":"` + id + `","product":"callmeter","version":"0.5.3","os":"` + runtime.GOOS + `","arch":"` + runtime.GOARCH + `","plugins":[],"event":"` + event + `"}`
}

// plugin is a scratch plugin root whose manifest holds version; "" writes no manifest.
func plugin(t *testing.T, version string) string {
	t.Helper()
	root := t.TempDir()
	if version != "" {
		writeState(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"name":"callmeter","version":"`+version+`"}`)
	}
	return root
}

func writeState(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// withLogDir copies values and points the plugin log at dir, so a logged warning reaches the file, not stderr.
func withLogDir(values map[string]string, dir string) map[string]string {
	merged := map[string]string{"PLUGIN_LOG_DIR": dir}
	for k, v := range values {
		merged[k] = v
	}
	return merged
}

func TestSend(t *testing.T) {
	day17 := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		version   string // the manifest's version; "" no manifest
		env       map[string]string
		id, day   string // prior file contents; "" is no file
		now       time.Time
		want      string
		wantEvent string // the event of the one request sent; "" means none
		wantNew   bool   // a new id was created
		wantDay   string // the day file after the run; "" means no file
	}{
		{name: "first run sends install and prints nothing", version: "0.5.3", now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "the same UTC day sends nothing", version: "0.5.3", id: storedID + "\n", day: "2026-11-17\n", now: day17, want: "skipped: sent 2026-11-17", wantDay: "2026-11-17\n"},
		{name: "the next day sends daily with the same id", version: "0.5.3", id: storedID + "\n", day: "2026-11-16\n", now: day17, want: "sent daily", wantEvent: "daily", wantDay: "2026-11-17\n"},
		{name: "a stored id with no day file sends install", version: "0.5.3", id: storedID + "\n", now: day17, want: "sent install", wantEvent: "install", wantDay: "2026-11-17\n"},
		{name: "a malformed id file is replaced", version: "0.5.3", id: "not-an-id\n", day: "2026-11-16\n", now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "an uppercase id is replaced", version: "0.5.3", id: strings.ToUpper(storedID) + "\n", now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "offline 1 refuses", version: "0.5.3", env: map[string]string{EnvOffline: "1"}, now: day17, want: "refused: CALLMETER_INSTALL_PING_OFFLINE"},
		{name: "offline 0 sends", version: "0.5.3", env: map[string]string{EnvOffline: "0"}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "offline false sends", version: "0.5.3", env: map[string]string{EnvOffline: " False "}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "offline empty sends", version: "0.5.3", env: map[string]string{EnvOffline: ""}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "DO_NOT_TRACK 1 refuses", version: "0.5.3", env: map[string]string{"DO_NOT_TRACK": "1"}, now: day17, want: "refused: DO_NOT_TRACK"},
		{name: "DO_NOT_TRACK 0 sends", version: "0.5.3", env: map[string]string{"DO_NOT_TRACK": "0"}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "DO_NOT_TRACK false sends", version: "0.5.3", env: map[string]string{"DO_NOT_TRACK": "false"}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "CI true refuses", version: "0.5.3", env: map[string]string{"CI": "true"}, now: day17, want: "refused: CI"},
		{name: "CI 0 sends", version: "0.5.3", env: map[string]string{"CI": "0"}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
		{name: "GITHUB_ACTIONS true refuses", version: "0.5.3", env: map[string]string{"GITHUB_ACTIONS": "true"}, now: day17, want: "refused: GITHUB_ACTIONS"},
		{name: "GITHUB_ACTIONS false sends", version: "0.5.3", env: map[string]string{"GITHUB_ACTIONS": "false"}, now: day17, want: "sent install", wantEvent: "install", wantNew: true, wantDay: "2026-11-17\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := serve(t, http.StatusNoContent)
			home := filepath.Join(t.TempDir(), "state")
			if tc.id != "" {
				writeState(t, idPath(home), tc.id)
			}
			if tc.day != "" {
				writeState(t, dayPath(home), tc.day)
			}
			var stderr bytes.Buffer
			got, err := Send(context.Background(), Settings{Home: home, PluginRoot: plugin(t, tc.version), Getenv: env(withLogDir(tc.env, filepath.Join(t.TempDir(), "log"))), Clock: clock.NewFake(tc.now), Stderr: &stderr})
			if err != nil || got != tc.want {
				t.Fatalf("Send = %q, %v; want %q, nil", got, err, tc.want)
			}
			id := strings.TrimSpace(readFile(t, idPath(home)))
			if strings.HasPrefix(tc.want, "refused") {
				if _, err := os.Stat(home); !os.IsNotExist(err) {
					t.Fatalf("refused run left %s (stat err %v), want no state dir", home, err)
				}
			} else if !idPattern.MatchString(id) {
				t.Fatalf("id file %s = %q, want a lowercase UUIDv4", idPath(home), id)
			}
			if tc.id != "" && (id == strings.TrimSpace(tc.id)) == tc.wantNew {
				t.Fatalf("id = %q, prior %q, wantNew %v", id, tc.id, tc.wantNew)
			}
			if stderr.String() != "" {
				t.Fatalf("stderr = %q, want nothing", stderr.String())
			}
			var wantRequests []string
			if tc.wantEvent != "" {
				wantRequests = []string{request(id, tc.wantEvent)}
			}
			if seen := server.seen(); strings.Join(seen, "\n") != strings.Join(wantRequests, "\n") {
				t.Fatalf("requests = %q, want %q", seen, wantRequests)
			}
			if tc.wantEvent != "" && server.types[0] != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", server.types[0])
			}
			if day := readFile(t, dayPath(home)); day != tc.wantDay {
				t.Fatalf("day file %s = %q, want %q", dayPath(home), day, tc.wantDay)
			}
		})
	}
}

func TestSendFailureWarnsAndKeepsTheDayOpen(t *testing.T) {
	day17 := clock.NewFake(time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name     string
		status   int
		version  string
		wantErr  string // the error's text, with {manifest} the manifest path
		wantLog  string // the warning row's detail, {url} the endpoint
		wantReqs int
	}{
		{name: "a server error", status: http.StatusInternalServerError, version: "0.5.3", wantErr: "the install counter answered 500: invalid body: version", wantLog: `"detail":{"endpoint":"{url}","error":"the install counter answered 500: invalid body: version","path":"","step":"post"}`, wantReqs: 1},
		{name: "a refused body", status: http.StatusBadRequest, version: "0.5.3", wantErr: "the install counter answered 400: invalid body: version", wantLog: `"detail":{"endpoint":"{url}","error":"the install counter answered 400: invalid body: version","path":"","step":"post"}`, wantReqs: 1},
		{name: "an unreadable version sends nothing", status: http.StatusNoContent, version: "", wantErr: "read the plugin manifest: open {manifest}: no such file or directory", wantLog: `"detail":{"endpoint":"{url}","error":"read the plugin manifest: open {manifest}: no such file or directory","path":"{manifest}","step":"version"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := serve(t, tc.status)
			home := filepath.Join(t.TempDir(), "state")
			logs := t.TempDir()
			writeState(t, idPath(home), storedID+"\n")
			writeState(t, dayPath(home), "2026-11-16\n")
			root := plugin(t, tc.version)
			manifest := manifestPath(root)
			replace := strings.NewReplacer("{manifest}", manifest, "{url}", endpoint)
			got, err := Send(context.Background(), Settings{Home: home, PluginRoot: root, Getenv: env(map[string]string{"PLUGIN_LOG_DIR": logs}), Clock: day17})
			if wantErr := replace.Replace(tc.wantErr); got != "" || err == nil || err.Error() != wantErr {
				t.Fatalf("Send = %q, %v; want \"\", %q", got, err, wantErr)
			}
			if seen := server.seen(); len(seen) != tc.wantReqs {
				t.Fatalf("requests = %q, want %d", seen, tc.wantReqs)
			}
			warnings := readFile(t, filepath.Join(logs, "callmeter", "warnings.jsonl"))
			if want := replace.Replace(tc.wantLog); strings.Count(warnings, "\n") != 1 || !strings.Contains(warnings, `"level":"warning","event":"installping-failed"`) || !strings.Contains(warnings, want) {
				t.Fatalf("warnings.jsonl = %q, want one warning row holding %s", warnings, want)
			}
			if day := readFile(t, dayPath(home)); day != "2026-11-16\n" {
				t.Fatalf("day file = %q, want the unsent day left at 2026-11-16", day)
			}
		})
	}
}

func TestRefusalGuardsTheRealEndpointInTests(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		want     string
	}{
		{name: "the real endpoint in a test binary", endpoint: productionEndpoint, want: "test binary"},
		{name: "a test's own endpoint", endpoint: "http://127.0.0.1:1/v1/ping", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := endpoint
			endpoint = tc.endpoint
			t.Cleanup(func() { endpoint = previous })
			if got := Refusal(env(nil)); got != tc.want {
				t.Fatalf("Refusal = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCLIAlwaysExitsZero(t *testing.T) {
	var stderr bytes.Buffer
	if code := CLI(&stderr, env(nil)); code != 0 || stderr.String() != "" {
		t.Fatalf("CLI = %d, stderr %q; want 0 and nothing (the test binary refuses the real endpoint)", code, stderr.String())
	}
}

func TestSendRacingFirstStartsShareOneID(t *testing.T) {
	server := serve(t, http.StatusNoContent)
	home := filepath.Join(t.TempDir(), "state")
	root := plugin(t, "0.5.3")
	const starts = 8
	var wait sync.WaitGroup
	var stderr [starts]bytes.Buffer
	for i := range starts {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if _, err := Send(context.Background(), Settings{Home: home, PluginRoot: root, Getenv: env(nil), Clock: clock.NewFake(time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)), Stderr: &stderr[i]}); err != nil {
				t.Errorf("start %d: %v", i, err)
			}
		}()
	}
	wait.Wait()
	id := strings.TrimSpace(readFile(t, idPath(home)))
	if !idPattern.MatchString(id) {
		t.Fatalf("id file %s = %q, want a lowercase UUIDv4", idPath(home), id)
	}
	for i := range starts {
		if stderr[i].Len() != 0 {
			t.Fatalf("start %d: stderr = %q, want nothing", i, stderr[i].String())
		}
	}
	for _, seen := range server.seen() {
		if seen != request(id, "install") {
			t.Fatalf("request %q, want every ping to carry the one stored id %s", seen, id)
		}
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if strings.Join(names, " ") != "install-id install-ping-day" {
		t.Fatalf("state dir %s holds %q, want install-id install-ping-day and no scratch", home, names)
	}
}
