package outcome

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// missed.count holds how many losses were ever announced, raised before each
// missed.log line is written: a line a full disk refused or cut short is the
// difference to the lines read. Its size is fixed, so raising it takes no
// disk space, and the numbers only grow, so no reader ever resets one.
//
// It is countSlots lines of countDigits digits. A process raises the slot of
// its pid (pid modulo countSlots); the sh wrapper does the same
// (plugins/callmeter/libexec/callmeter, raise_missed), which has no lock to
// take on macOS: two processes meet in one slot only when their pids lie a
// multiple of countSlots apart in the same millisecond.
//
// shortcut: on a copy-on-write file system a full disk can refuse the raise
// too; the loss is then an error row alone, take a second place if one is seen.
const (
	countSlots  = 1024
	countDigits = 7
	countWidth  = countDigits + 1
)

// CountPath is missed.count in the plugin log directory logs.
func CountPath(logs string) string { return filepath.Join(logs, "missed.count") }

// MissedPath is missed.log in the plugin log directory logs.
func MissedPath(logs string) string { return filepath.Join(logs, "missed.log") }

// makeCount creates missed.count, whole or not at all, when it is not there.
func makeCount(logs string) error {
	path := CountPath(logs)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return fmt.Errorf("create the directory of %s: %w", path, err)
	}
	scratch, err := os.CreateTemp(logs, ".missed.count.tmp-*") // 0600
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	_, writeErr := scratch.WriteString(strings.Repeat(strings.Repeat("0", countDigits)+"\n", countSlots))
	err = errors.Join(writeErr, scratch.Close())
	if err == nil {
		// Never over another run's: its slots may be raised already.
		if err = os.Link(scratch.Name(), path); errors.Is(err, fs.ErrExist) {
			err = nil
		}
	}
	if err = errors.Join(err, os.Remove(scratch.Name())); err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return nil
}

// raise adds one to this process's slot of missed.count, in place.
func raise(logs string) error {
	if err := makeCount(logs); err != nil {
		return err
	}
	path := CountPath(logs)
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	err = func() error {
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
			return fmt.Errorf("lock %s: %w", path, err)
		}
		at := int64(os.Getpid()%countSlots) * countWidth
		slot := make([]byte, countDigits)
		if _, err := file.ReadAt(slot, at); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		n, err := strconv.Atoi(string(slot))
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if _, err := file.WriteAt([]byte(fmt.Sprintf("%0*d", countDigits, n+1)), at); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return nil
	}()
	return errors.Join(err, file.Close())
}

// Raised is how many losses were ever announced under logs and when the last
// one was; no file is none.
func Raised(logs string) (n int64, last time.Time, err error) {
	path := CountPath(logs)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("callmeter missed count: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("callmeter missed count: %w", err)
	}
	// The file is created whole (makeCount): an empty one lost its count.
	if len(strings.Fields(string(data))) == 0 {
		return 0, time.Time{}, fmt.Errorf("callmeter missed count: %s is empty", path)
	}
	for _, slot := range strings.Fields(string(data)) {
		raised, err := strconv.ParseInt(slot, 10, 64)
		if err != nil {
			return 0, time.Time{}, fmt.Errorf("callmeter missed count: %s: %w", path, err)
		}
		n += raised
	}
	return n, info.ModTime(), nil
}
