package meterentry

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/faultlog"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// importLine is one past reading of the import format: one JSON object a line.
type importLine struct {
	Time           time.Time `json:"time"`
	Account        string    `json:"account"`
	Meter          string    `json:"meter"`
	UsedPercentage *float64  `json:"used_percentage"`
	ResetsAt       time.Time `json:"resets_at"`
	Host           string    `json:"host"`
}

// ImportUsage is the import action's usage text.
const ImportUsage = `usage: callmeter import-readings [FILE]
  stores past usage-meter readings, one JSON object a line, from FILE or stdin; a repeat adds nothing:
  {"time":"2026-09-01T10:00:00Z","account":"{account uuid}","meter":"seven_day","used_percentage":42,"resets_at":"2026-09-04T06:00:00Z","host":"{optional host name}"}`

// Import is `callmeter import-readings`: args are the words after the
// action. One bad line refuses the whole input, naming the line, so a file is
// stored whole or not at all. It returns 0, 1 (a read or store error, a bad
// line) or 2 (usage).
func Import(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "callmeter import-readings: %v\n", err)
		faultlog.Level(stderr, faultlog.ResolveSink(getenv), pluginlog.Row{Level: "error", Event: "import-failed",
			Msg: "meter readings not imported: " + err.Error(), Where: "internal/meterentry/import.go#Import"})
		return 1
	}
	if len(args) > 1 || (len(args) == 1 && len(args[0]) > 1 && args[0][0] == '-') {
		fmt.Fprintln(stderr, ImportUsage)
		return 2
	}
	input := stdin
	if len(args) == 1 && args[0] != "-" {
		file, err := os.Open(args[0])
		if err != nil {
			return fail(err)
		}
		defer file.Close() // read only: nothing to lose
		input = file
	}
	readings, err := parseImport(input)
	if err != nil {
		return fail(err)
	}
	added, err := storeImport(context.Background(), readings, getenv)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "callmeter: %d readings read, %d new\n", len(readings), added)
	return 0
}

// parseImport reads every line, oldest reading first.
func parseImport(input io.Reader) ([]callmeter.Reading, error) {
	var readings []callmeter.Reading
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, payloadLimit)
	n := 1
	for ; scanner.Scan(); n++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var line importLine
		if err := decoder.Decode(&line); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		_, tail := decoder.Token()
		switch {
		case !errors.Is(tail, io.EOF):
			return nil, fmt.Errorf("line %d: more than one JSON value", n)
		case line.Time.IsZero() || line.ResetsAt.IsZero():
			return nil, fmt.Errorf("line %d: time and resets_at are both required, in RFC 3339", n)
		case line.Account == "" || line.Meter == "":
			return nil, fmt.Errorf("line %d: account and meter are both required", n)
		case line.UsedPercentage == nil || math.IsNaN(*line.UsedPercentage) || *line.UsedPercentage < 0:
			return nil, fmt.Errorf("line %d: used_percentage must be a number of zero or more", n)
		case line.Time.After(line.ResetsAt):
			return nil, fmt.Errorf("line %d: time is after resets_at", n)
		}
		reading := callmeter.Reading{TS: line.Time.UnixMilli(), Meter: line.Meter, UsedPercentage: *line.UsedPercentage,
			ResetsAt: line.ResetsAt.UnixMilli(), Account: callmeter.Account{UUID: line.Account}}
		if line.Host != "" {
			reading.Host = &line.Host
		}
		readings = append(readings, reading)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("line %d: %w", n, err)
	}
	sort.SliceStable(readings, func(i, j int) bool { return readings[i].TS < readings[j].TS })
	return readings, nil
}

func storeImport(ctx context.Context, readings []callmeter.Reading, getenv paths.Getenv) (added int, err error) {
	home, err := paths.Home(getenv)
	if err != nil {
		return 0, err
	}
	store, err := callmeter.OpenDB(ctx, paths.Store(home))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	err = store.Batch(ctx, func(tx *callmeter.Tx) error {
		for _, reading := range readings {
			isNew, err := tx.InsertReading(ctx, reading)
			if err != nil {
				return err
			}
			if isNew {
				added++
			}
		}
		return nil
	})
	return added, err
}
