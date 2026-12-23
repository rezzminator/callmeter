// Package sqlitedb is the one SQLite opener. callmeter's own database opens
// through OpenStore with one pragma set; a database another program owns opens
// through OpenReadWrite, which never changes its settings.
package sqlitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// driverName is the pure-Go SQLite driver the whole binary uses.
const driverName = "sqlite"

// OpenStore opens one of callmeter's own databases, creating it (0600) and its
// directory (0700): one connection, a busy timeout of busy (how long a
// statement waits on a concurrent writer before it fails; the driver does not
// stop that wait on a ctx deadline, so busy is the caller's whole bound), WAL
// — verified, since a store that silently stayed in rollback mode would make
// concurrent hooks erase one another's writes — synchronous=NORMAL and foreign
// keys on. Every BeginTx transaction opens with BEGIN IMMEDIATE: it takes the
// write lock at its start, so its busy wait happens there, before any of its
// statements, and never at a later write.
func OpenStore(ctx context.Context, path string, busy time.Duration) (*sql.DB, error) {
	if err := MakePrivate(path); err != nil {
		return nil, err
	}
	database, err := sql.Open(driverName, fileURI(path, "_txlock=immediate"))
	if err != nil {
		return nil, fmt.Errorf("open sqlite database %s: %w", path, err)
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	if err := storePragmas(ctx, database, busy); err != nil {
		return nil, errors.Join(fmt.Errorf("configure sqlite database %s: %w", path, err), database.Close())
	}
	return database, nil
}

// MakePrivate creates the database file at path, empty and 0600, and its
// directory, 0700, where they are not there: SQLite would make the file, and
// its -wal and -shm after its mode, as wide as the umask lets it.
func MakePrivate(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil // no write open of a file another process may hold: closing it would drop that process's POSIX locks
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create database directory for %s: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create database %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("create database %s: %w", path, err)
	}
	return nil
}

// Tighten takes every right of the group and the others off the database at
// path, its -wal and -shm and its directory, and returns each that kept one: a
// store an older release made is as wide as the umask left it.
func Tighten(path string) (failed []error) {
	for _, name := range []string{filepath.Dir(path), path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			err = os.Chmod(name, info.Mode().Perm()&0o700)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("make %s private: %w", name, err))
		}
	}
	return failed
}

func storePragmas(ctx context.Context, database *sql.DB, busy time.Duration) error {
	if _, err := database.ExecContext(
		ctx,
		fmt.Sprintf("PRAGMA busy_timeout=%d", busy.Milliseconds()),
	); err != nil {
		return fmt.Errorf("set busy_timeout: %w", err)
	}
	if _, err := database.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("enable foreign keys: %w", err)
	}
	var journalMode string
	if err := database.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		return fmt.Errorf("enable WAL: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("enable WAL: journal_mode is %q", journalMode)
	}
	if _, err := database.ExecContext(ctx, "PRAGMA synchronous=NORMAL"); err != nil {
		return fmt.Errorf("set synchronous mode: %w", err)
	}
	return nil
}

// OpenReadWrite opens a database another program owns for a write, on one
// connection, without changing its journal or sync settings. busy bounds how
// long a statement waits on the owner's writer.
func OpenReadWrite(path string, busy time.Duration) (*sql.DB, error) {
	return openAsIs(path, fmt.Sprintf("_pragma=busy_timeout(%d)", busy.Milliseconds()))
}

// OpenImmediate is OpenReadWrite whose every BeginTx transaction takes the
// write lock at its start, as OpenStore's do: for callmeter's archive, rewritten
// in the journal mode it already has.
func OpenImmediate(path string, busy time.Duration) (*sql.DB, error) {
	return openAsIs(path, fmt.Sprintf("_pragma=busy_timeout(%d)&_txlock=immediate", busy.Milliseconds()))
}

// openAsIs opens one connection with the DSN query, setting nothing else.
func openAsIs(path, query string) (*sql.DB, error) {
	database, err := sql.Open(driverName, fileURI(path, query))
	if err != nil {
		return nil, fmt.Errorf("open sqlite database %s: %w", path, err)
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	return database, nil
}

// uriPath escapes the characters SQLite's URI parser (and the driver's own
// split at the first "?") would read as syntax, so a directory holding "?",
// "#" or "%" opens the file it names.
var uriPath = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// fileURI is the one DSN shape: a file: URI over the escaped path, with the
// query appended when there is one.
func fileURI(path, query string) string {
	uri := "file:" + uriPath.Replace(path)
	if query != "" {
		uri += "?" + query
	}
	return uri
}
