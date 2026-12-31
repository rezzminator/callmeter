package omp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// customImport marks the end of a conversation taken over from another
// program (`omp session import-claude`, a resumed Claude Code chat): the entries
// before it are that program's, with its own request and call ids.
const customImport = "foreign_session_import"

// EachLine hands each line of content to take with its offset, the line end
// left out, and stops when take returns false. A last line with no end is one
// omp is still writing: it is not handed on.
func EachLine(content io.Reader, take func(raw []byte, at int64) bool) error {
	reader := bufio.NewReaderSize(content, 1<<16)
	for at := int64(0); ; {
		raw, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read omp session at byte %d: %w", at, err)
		}
		if !take(raw[:len(raw)-1], at) {
			return nil
		}
		at += int64(len(raw))
	}
}

// InheritedEnd is the offset behind the entries of a session file that are not
// its chat's own: a fork's copy of its parent's history, the parent's own file
// holding it, or a conversation imported from another program. 0 for a file
// that inherits nothing. own is the file's header, before the chat's
// CopiedBefore. omp's own mark (inheritedThroughEntryId) stands for what the
// parent had inherited itself in a plain fork, so the farther of the mark and
// the times counts.
func InheritedEnd(content io.Reader, own Header, before int64) (int64, error) {
	var end int64
	copied := before > 0
	marked := own.InheritedThrough != ""
	latest := max(before, int64(own.Timestamp))
	err := EachLine(content, func(raw []byte, at int64) bool {
		var entry struct {
			Type       string `json:"type"`
			ID         string `json:"id"`
			Timestamp  Time   `json:"timestamp"`
			CustomType string `json:"customType"`
		}
		if json.Unmarshal(raw, &entry) != nil || entry.Type == typeTitle || entry.Type == typeSession {
			return true
		}
		behind := at + int64(len(raw)) + 1
		copied = copied && int64(entry.Timestamp) < before
		if copied || entry.CustomType == customImport {
			end = behind
		}
		if marked && entry.ID == own.InheritedThrough {
			end, marked = behind, false
		}
		// An import is written at once, its mark before the header is made.
		return copied || marked || int64(entry.Timestamp) <= latest
	})
	return end, err
}

// Contains reports whether content holds pattern, reading a window at a time.
func Contains(content io.Reader, pattern []byte) (bool, error) {
	window := make([]byte, 1<<16)
	held := 0
	for {
		n, err := content.Read(window[held:])
		if bytes.Contains(window[:held+n], pattern) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read omp session: %w", err)
		}
		kept := min(len(pattern)-1, held+n)
		copy(window, window[held+n-kept:held+n])
		held = kept
	}
}
