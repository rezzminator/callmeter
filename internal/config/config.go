// Package config reads callmeter's one optional settings file,
// {CALLMETER_HOME}/config.json (paths.Config). No file means the defaults:
// callmeter keeps every row it ever wrote.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rezzminator/callmeter/internal/paths"
)

// MaxRetentionDays bounds retention_days at 100 years, far inside what a
// time.Duration holds.
const MaxRetentionDays = 36500

// Config is the settings file. The zero value of every field is its default.
type Config struct {
	// RetentionDays is how many days of rows the store keeps: each report run
	// first prunes older rows, archiving them to archive.db. 0, and a missing
	// file, keep every row forever.
	RetentionDays int `json:"retention_days"`
	// Hosts are the other machines the weekly-limit report reads over ssh, as
	// ssh names them. None, the default, reads this machine alone.
	Hosts []string `json:"hosts"`
	// UnhookedRoots are directories the weekly-limit report searches for config
	// homes the hooks do not cover, beside the user's home and the temp
	// directories. Each is an absolute path.
	UnhookedRoots []string `json:"unhooked_roots"`
	// CoverageSkipFolders are folders whose chats are unrecorded on purpose:
	// doctor's coverage check counts a chat run in one, or anywhere under it,
	// as skipped instead of missing. Each is an absolute path.
	CoverageSkipFolders []string `json:"coverage_skip_folders"`
}

// validate refuses a value out of an option's range.
func (c Config) validate() error {
	if c.RetentionDays < 0 || c.RetentionDays > MaxRetentionDays {
		return fmt.Errorf("retention_days %d is outside 0 (keep forever) to %d", c.RetentionDays, MaxRetentionDays)
	}
	for _, host := range c.Hosts {
		if err := ValidHost(host); err != nil {
			return fmt.Errorf("hosts: %w", err)
		}
	}
	for _, root := range c.UnhookedRoots {
		if !filepath.IsAbs(root) {
			return fmt.Errorf("unhooked_roots: %q is not an absolute path", root)
		}
	}
	for _, folder := range c.CoverageSkipFolders {
		if !filepath.IsAbs(folder) {
			return fmt.Errorf("coverage_skip_folders: %q is not an absolute path", folder)
		}
	}
	return nil
}

// ValidHost refuses a name ssh would read as an option, that is no one word, or
// that holds a character OpenSSH refuses in a host name since a ProxyCommand's
// shell would read it: the name is handed to ssh as its destination.
func ValidHost(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, "'`\"$\\;&<>|(){}") ||
		strings.ContainsFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%q is not an ssh host name", host)
	}
	return nil
}

// Retention is RetentionDays as a duration; 0 keeps every row forever.
func (c Config) Retention() time.Duration {
	return time.Duration(c.RetentionDays) * 24 * time.Hour
}

// Load reads the settings file at path. A file that does not exist is the zero
// Config. A file that cannot be read, is empty, is not one JSON object, names a
// field this version does not know (a misspelled key would otherwise keep or
// drop rows by silence) or holds a value out of range is an error naming path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("callmeter config %s: read: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return Config{}, fmt.Errorf(`callmeter config %s: the file is empty; want a JSON object such as {"retention_days": 90}`, path)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("callmeter config %s: %w", path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("callmeter config %s: more than one JSON value in the file", path)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("callmeter config %s: %w", path, err)
	}
	return cfg, nil
}

// Resolve is the settings a report runs under: the file at path (Load), then
// each option's variable over its key. A variable is absent when
// unset or blank; its grammar is the file's, one JSON integer from 0 to
// MaxRetentionDays, save that a JSON null, which the file's key takes as 0, is
// a bad value here; a list is the file's JSON array of strings. A bad value is
// joined into envErr, naming the variable and the default that stands instead,
// neither the file's value nor an error that stops the report. err is Load's: a
// file the report cannot trust stays an error whatever a variable says.
func Resolve(path string, getenv paths.Getenv) (cfg Config, envErr error, err error) {
	cfg, err = Load(path)
	if err != nil {
		return Config{}, nil, err
	}
	if raw := strings.TrimSpace(getenv(paths.EnvRetentionDays)); raw != "" {
		days, err := parseRetentionDays(raw)
		if err != nil {
			envErr = fmt.Errorf("%s %q: %w; using the default, keeping every row", paths.EnvRetentionDays, raw, err)
		}
		cfg.RetentionDays = days
	}
	for _, list := range []struct {
		name, fallback string
		value          *[]string
	}{
		{paths.EnvHosts, "this machine alone", &cfg.Hosts},
		{paths.EnvUnhookedRoots, "no added root", &cfg.UnhookedRoots},
		{paths.EnvCoverageSkipFolders, "no folder skipped", &cfg.CoverageSkipFolders},
	} {
		raw := strings.TrimSpace(getenv(list.name))
		if raw == "" {
			continue
		}
		*list.value = nil
		err := json.Unmarshal([]byte(raw), list.value)
		if err == nil && *list.value == nil {
			err = errors.New("want a JSON array of strings")
		}
		if err == nil {
			err = cfg.validate()
		}
		if err != nil {
			*list.value = nil
			envErr = errors.Join(envErr, fmt.Errorf("%s %q: %w; using the default, %s", list.name, raw, err, list.fallback))
		}
	}
	return cfg, envErr, nil
}

// parseRetentionDays reads raw as the file reads the key: one JSON integer in
// range. Decoding through a pointer tells a JSON null, which an int would take
// as 0, from a number.
func parseRetentionDays(raw string) (int, error) {
	var days *int
	if err := json.Unmarshal([]byte(raw), &days); err != nil || days == nil {
		return 0, errors.New("want an integer from 0 (keep forever) to " + strconv.Itoa(MaxRetentionDays))
	}
	if *days < 0 || *days > MaxRetentionDays {
		return 0, fmt.Errorf("outside 0 (keep forever) to %d", MaxRetentionDays)
	}
	return *days, nil
}
