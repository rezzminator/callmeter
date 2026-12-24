package hookentry

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/rezzminator/callmeter/internal/doctor"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// watch is what a hook run does beside recording its event: a SessionStart
// shows the person the alarms that began or ended, a Stop starts the weekly
// self check when one is due. Neither reads the store, and a failure of either
// is a log row, never the run's outcome.
func (run *callmeterRun) watch(files callmeterFiles) {
	switch run.payload.HookEventName {
	case "SessionStart":
		if Person == nil {
			return
		}
		word, cause, _ := run.out.Verdict()
		message, err := doctor.Announce(doctor.Seen{Getenv: run.getenv, Home: files.home, Logs: files.logs,
			Now: time.UnixMilli(run.now), Word: word, Cause: cause})
		if err != nil {
			pluginlog.From(run.ctx).Failed(pluginlog.Row{Level: "warning", Event: "alarm-failed", Where: "internal/hookentry/watch.go#watch"}, err, nil)
		}
		if message == "" {
			return
		}
		if err := json.NewEncoder(Person).Encode(map[string]string{"systemMessage": message}); err != nil {
			pluginlog.From(run.ctx).Failed(pluginlog.Row{Level: "warning", Event: "alarm-failed", Where: "internal/hookentry/watch.go#watch"}, err, nil)
		}
	case "Stop":
		if StartSelfCheck == nil || files.homeErr != nil || run.getenv(selfcheck.EnvSwitch) == "off" {
			return
		}
		if _, err := os.Stat(files.store); err != nil {
			if !errors.Is(err, fs.ErrNotExist) { // absent: nothing recorded, nothing to check
				pluginlog.From(run.ctx).Failed(pluginlog.Row{Level: "warning", Event: "selfcheck-start-failed", Where: "internal/hookentry/watch.go#watch"}, err, nil)
			}
			return
		}
		if err := StartSelfCheck(files.home, time.UnixMilli(run.now)); err != nil {
			pluginlog.From(run.ctx).Failed(pluginlog.Row{Level: "warning", Event: "selfcheck-start-failed", Where: "internal/hookentry/watch.go#watch"}, err, nil)
		}
	}
}
