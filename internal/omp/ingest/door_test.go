package ingest

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/testjail"
)

// Each kind of value that must not be stored or logged stands in every field of
// a chat's files, of its entries on stdin and of the extension's events; nothing
// the weekly check looks for is written.
func TestNothingTheCheckFindsComesFromAChat(t *testing.T) {
	at := func(ms int64) string {
		return `"session":"` + chatID + `","agent":null,"at":` + strconv.FormatInt(epoch+ms, 10)
	}
	events := []string{
		`{"type":"start",` + at(-40) + `,"reason":"startup","attended":true,"mode":"tui","cwd":"/work/repo","version":"19.9.0","model":"m"}`,
		`{"type":"mode",` + at(-30) + `,"approval_mode":"write"}`,
		`{"type":"limits",` + at(1400) + `,"provider":"anthropic","credential":1,"account":"` + account + `","model":"m","request":"r","headers":{"anthropic-ratelimit-unified-5h-utilization":"0.25","anthropic-ratelimit-unified-5h-reset":"1790010000"}}`,
		`{"type":"approval",` + at(1450) + `,"state":"denied","tool":"bash","call":"toolu_x","by":"local"}`,
		`{"type":"retry",` + at(1500) + `,"attempt":1,"delay_ms":3,"error_id":null}`,
		`{"type":"waiting",` + at(1700) + `}`,
		`{"type":"stop",` + at(1600) + `,"effort":"high","background":{"bash":1}}`,
		`{"type":"end",` + at(1700) + `,"reason":"shutdown"}`,
	}
	const copies = 40
	var requests int
	for i, events := range testjail.SoiledCopies(events, testjail.Dirt, copies) {
		h := newHome(t)
		f := busyChat(h)
		var entries []string
		for n, f := range h.files {
			f.lines = testjail.SoiledCopies(f.lines, testjail.Dirt, copies)[i]
			name, _ := json.Marshal(strings.TrimSuffix(filepath.Base(f.path), ".jsonl"))
			if n == 0 {
				name = []byte("null")
			}
			for _, line := range f.lines[1:] { // the title slot is the file's
				entries = append(entries, `{"type":"entry","file":`+string(name)+`,"entry":`+line+`}`)
			}
		}
		h.write()
		held := filepath.Join(h.user, "held")
		for store, request := range map[string]Request{
			h.store: {File: f.path, Home: h.dir, Events: strings.NewReader(strings.Join(append(events, testjail.Dirt), "\n") + "\n")},
			held:    {Home: h.dir, Events: strings.NewReader(strings.Join(append(events, entries...), "\n") + "\n")},
		} {
			request.Getenv = h.getenv(store)
			ctx := pluginlog.With(context.Background(), pluginlog.Open("", request.Getenv, nil).Bind(""))
			summary, err := Run(ctx, request)
			summary.Log(ctx)
			if err != nil {
				pluginlog.From(ctx).Failed(pluginlog.Row{Event: "omp-ingest-failed"}, err, nil)
			}
			found, err := callmeter.Check(context.Background(), openStore(t, store).DB())
			logged, logErr := pluginlog.Check(filepath.Join(store, "logs", "callmeter"))
			if err != nil || logErr != nil || len(found)+len(logged) > 0 {
				t.Errorf("copy %d in %s: %+v %v, %v %v", i, filepath.Base(store), found, err, logged, logErr)
			}
			requests += len(query(t, store, "SELECT 1 FROM requests"))
		}
	}
	if requests < 10*copies {
		t.Errorf("%d requests were read: the case proves little", requests)
	}
}
