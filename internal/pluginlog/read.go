package pluginlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// Read returns the rows under dir, every level and rotation, whose line holds
// needle, in no order; unread counts such lines that did not decode. A file
// that cannot be read is an error beside the rows of the others; an absent one
// holds nothing.
func Read(dir, needle string) (rows []Row, unread int, err error) {
	var failed []error
	for _, name := range levelFiles {
		for generation := 0; generation <= Keep; generation++ {
			path := filepath.Join(dir, name)
			if generation > 0 {
				path += "." + strconv.Itoa(generation)
			}
			file, openErr := os.Open(path)
			if errors.Is(openErr, fs.ErrNotExist) {
				continue
			}
			if openErr != nil {
				failed = append(failed, openErr)
				continue
			}
			lines := bufio.NewScanner(file)
			lines.Buffer(make([]byte, 0, 64<<10), 1<<20)
			for lines.Scan() {
				if !bytes.Contains(lines.Bytes(), []byte(needle)) {
					continue
				}
				var row Row
				if json.Unmarshal(lines.Bytes(), &row) != nil {
					unread++
					continue
				}
				rows = append(rows, row)
			}
			if scanErr := errors.Join(lines.Err(), file.Close()); scanErr != nil {
				failed = append(failed, fmt.Errorf("read %s: %w", path, scanErr))
			}
		}
	}
	return rows, unread, errors.Join(failed...)
}
