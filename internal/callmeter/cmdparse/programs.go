package cmdparse

import (
	"path/filepath"
	"strings"
	"time"
)

// Programs lists the words of each program a command runs, in the order
// written: past its wrappers, and inside subshells, loops, functions and a
// literal `bash -c`. A program that is a variable set to several words
// (`T="nice go test"; $T ./...`) is those words. It reads no file.
func Programs(command string) [][]string {
	p := newCallParser(Call{Command: command})
	p.globDeadline = time.Unix(1, 0) // spent: no glob, no stat
	p.parse()
	var programs [][]string
	for _, part := range p.parts {
		var words []arg
		for _, word := range append(strings.Fields(part.Program), part.Args...) {
			words = append(words, arg{text: word})
		}
		if len(words) == 0 {
			continue
		}
		words, _ = unwrapProgram(words)
		texts := argTexts(words)
		texts[0] = filepath.Base(texts[0])
		programs = append(programs, texts)
	}
	return programs
}
