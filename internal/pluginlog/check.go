package pluginlog

import (
	"bufio"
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
var Marks = []string{"@", "sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "xox", "AKIA", "eyJ"}

// Sensitive names the kinds of value in text that no log line may hold.
func Sensitive(text string) []string {
	var kinds []string
	if email.MatchString(text) {
		kinds = append(kinds, KindEmail)
	}
	if secret.MatchString(text) {
		kinds = append(kinds, KindSecret)
	}
	return kinds
}

// StoreSensitive names the kinds of value in a stored text that the store may
// not hold: a secret of the strict shape (CutStoreSecrets), and an email
// address unless the text is a command or a path, which are stored as typed.
func StoreSensitive(text string, commandOrPath bool) []string {
	var kinds []string
	if !commandOrPath && email.MatchString(text) {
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
func Check(dir string) (found map[[2]string]int64, err error) {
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
		path := filepath.Join(dir, entry.Name())
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open log %s: %w", path, err)
		}
		lines := bufio.NewReader(file)
		for {
			line, readErr := lines.ReadString('\n')
			if line = strings.TrimSuffix(line, "\n"); line != "" {
				for _, kind := range lineKinds(line) {
					found[[2]string{entry.Name(), kind}]++
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					return nil, errors.Join(fmt.Errorf("read log %s: %w", path, readErr), file.Close())
				}
				break
			}
		}
		if err := file.Close(); err != nil {
			return nil, fmt.Errorf("close log %s: %w", path, err)
		}
	}
	return found, nil
}

func lineKinds(line string) []string {
	kinds := Sensitive(line)
	var row struct {
		Detail map[string]any `json:"detail"`
	}
	if json.Unmarshal([]byte(line), &row) == nil {
		for key, value := range row.Detail {
			if !declared[Field(key)] && value != undeclared {
				return append(kinds, KindUndeclared)
			}
		}
	}
	return kinds
}
