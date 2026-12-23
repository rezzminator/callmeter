// Command fulldisk is `callmeter hook` on a store that can take no new page:
// SQLite answers every write past its present size with SQLITE_FULL, as it
// does on a full disk.
package main

import (
	"context"
	"os"

	"modernc.org/sqlite"

	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

func main() {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		_, err := conn.ExecContext(context.Background(), "PRAGMA max_page_count = 1", nil) // never below the present size
		return err
	})
	pluginlog.Open("dev", os.Getenv, os.Stderr)
	os.Exit(hookentry.Callmeter(os.Stdin, os.Stderr, os.Getenv))
}
