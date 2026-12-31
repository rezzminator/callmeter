package pluginlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The kinds of value Check and Sensitive name.
const (
	KindEmail      = "an email address"
	KindSecret     = "a secret's shape"
	KindUndeclared = "a field never declared"
)

// Marks are the texts a value must hold to be able to match Sensitive or StoreSensitive: a
// scan's cheap first filter.
var Marks = append([]string{"@"}, secretMarks...)

// secretMarks are the Marks of a secret.
var secretMarks = []string{"sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "xox", "AKIA", "eyJ"}

// Sensitive names the kinds of value in text that no log line may hold.
func Sensitive(text string) []string {
	var kinds []string
	if len(addresses(text)) > 0 {
		kinds = append(kinds, KindEmail)
	}
	if secret.MatchString(text) {
		kinds = append(kinds, KindSecret)
	}
	return kinds
}

// StoreSensitive names the kinds of value in a stored text that the store may
// not hold: a secret of the strict shape (storeSecret), and an email
// address unless the text is a command or a path, which are stored as typed.
func StoreSensitive(text string, commandOrPath bool) []string {
	var kinds []string
	if !marked(text) {
		return nil
	}
	if !commandOrPath && len(addresses(text)) > 0 {
		kinds = append(kinds, KindEmail)
	}
	if storeSecret.MatchString(text) {
		kinds = append(kinds, KindSecret)
	}
	return kinds
}

// Check counts, per file name and kind, the lines of every file in dir that
// hold what no log may: a Sensitive value, or the value of an undeclared
// field. An absent dir holds nothing; a file that cannot be read is an error.
func Check(dir string) (found map[[2]string]int64, err error) { return scan(dir, false) }

// Cut removes what Check finds and returns the same counts. Each value is
// overwritten where it stands, in as many bytes, so no byte of a file moves:
// a line another process appends meanwhile, or a rotation, loses nothing.
func Cut(dir string) (cut map[[2]string]int64, err error) { return scan(dir, true) }

// Fit is line, one or more lines about to be written to a file of a log folder,
// with every value Check would find there overwritten: AppendLine passes each
// line through it, so none is ever written.
func Fit(file string, line []byte) []byte {
	found := spots(string(line), kept(file))
	if len(found) == 0 {
		return line
	}
	line = bytes.Clone(line)
	for _, spot := range found {
		copy(line[spot.from:], spot.blank)
	}
	return line
}

// KeptFile holds rows of the store on their way to it (callmeter.KeepReadings):
// a path in one is needed as typed.
const KeptFile = "readings.kept"

func kept(file string) bool { return strings.HasPrefix(filepath.Base(file), KeptFile) }

func scan(dir string, cut bool) (found map[[2]string]int64, err error) {
	found = map[[2]string]int64{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the logs in %s: %w", dir, err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		err := scanFile(filepath.Join(dir, entry.Name()), cut, func(kind string) { found[[2]string{entry.Name(), kind}]++ })
		if errors.Is(err, fs.ErrNotExist) {
			continue // rotated away or taken in since it was listed
		}
		if err != nil {
			return nil, fmt.Errorf("log %w", err)
		}
	}
	return found, nil
}

// scanFile hands each every kind a line of the file holds, once a line, and
// overwrites the values when cut.
func scanFile(path string, cut bool, each func(kind string)) (err error) {
	flag := os.O_RDONLY
	if cut {
		flag = os.O_RDWR
	}
	file, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	lines := bufio.NewReader(file)
	for at := int64(0); ; {
		line, readErr := lines.ReadString('\n')
		last := ""
		for _, spot := range spots(line, kept(path)) {
			if spot.kind != last {
				each(spot.kind)
				last = spot.kind
			}
			if cut {
				if _, err := file.WriteAt([]byte(spot.blank), at+int64(spot.from)); err != nil {
					return err
				}
			}
		}
		at += int64(len(line))
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// spot is one value a log line may not hold: where it starts, and what is
// written over it, as many bytes long.
type spot struct {
	kind, blank string
	from        int
}

// spots is every spot of line, those of one kind together; paths leaves out an
// address in a JSON string that is a path.
func spots(line string, paths bool) []spot {
	line = strings.TrimSuffix(line, "\n")
	var found []spot
	if marked(line) {
		for _, m := range addresses(line) {
			if start := strings.LastIndexByte(line[:m[0]], '"') + 1; paths && strings.HasPrefix(line[start:], "/") {
				continue
			}
			found = append(found, spot{KindEmail, strings.Repeat("*", m[1]-m[0]), m[0]})
		}
		for _, m := range secret.FindAllStringIndex(line, -1) {
			found = append(found, spot{KindSecret, strings.Repeat("*", m[1]-m[0]), m[0]})
		}
	}
	members(line, func(name, value string, from int) {
		if name != "detail" {
			return
		}
		members(value, func(name, value string, at int) {
			blank := "0" // of a single digit
			if len(value) > 1 {
				blank = `""` + strings.Repeat(" ", len(value)-2)
			}
			if !declared[Field(name)] && value != `"`+undeclared+`"` && value != strings.TrimSpace(blank) {
				found = append(found, spot{KindUndeclared, blank, from + at})
			}
		})
	})
	return found
}

// members hands each every member of the JSON object text, its value as
// written and where that starts; a text that is none has no members.
func members(text string, each func(name, value string, from int)) {
	if !strings.HasPrefix(text, "{") || !json.Valid([]byte(text)) {
		return
	}
	in := json.NewDecoder(strings.NewReader(text))
	_, _ = in.Token() // the object's start: text is valid
	for in.More() {
		name, _ := in.Token()
		var value json.RawMessage
		if in.Decode(&value) != nil {
			return
		}
		from := int(in.InputOffset()) - len(value)
		each(fmt.Sprint(name), string(value), from)
	}
}
