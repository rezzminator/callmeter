package cmdparse

import (
	"fmt"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// shellArgs scans the flags of bash, sh and zsh: -c alone or inside a flag
// cluster (-lc, -ec) makes the first operand a command string; -s makes every
// operand a positional parameter of a script read from stdin; -n reads a
// script without running it; -o/-O and
// --rcfile/--init-file take the next word as their value. first is the index
// of the first operand, len(rest) when there is none.
func shellArgs(rest []arg) (first int, command, stdin, noexec bool) {
	for i := 0; i < len(rest); i++ {
		a := rest[i].text
		switch {
		case a == "--" || a == "-":
			return i + 1, command, stdin, noexec
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			if a[0] == '-' && strings.ContainsRune(a[1:], 'c') {
				command = true
			}
			if a[0] == '-' && strings.ContainsRune(a[1:], 's') {
				stdin = true
			}
			if a[0] == '-' && strings.ContainsRune(a[1:], 'n') {
				noexec = true
			}
			if strings.ContainsAny(a[1:], "oO") {
				i++
			}
		default:
			return i, command, stdin, noexec
		}
	}
	return len(rest), command, stdin, noexec
}

func isShell(base string) bool {
	return base == "bash" || base == "sh" || base == "zsh"
}

// shellScript finds the -c STRING of bash, sh and zsh, the first operand
// after the flags.
func shellScript(base string, rest []arg) (arg, bool) {
	if !isShell(base) {
		return arg{}, false
	}
	first, command, _, _ := shellArgs(rest)
	if !command || first >= len(rest) {
		return arg{}, false
	}
	return rest[first], true
}

// shellFile finds the script file bash, sh and zsh run (never under -c, -s
// or -n):
// the first operand after the flags, its index in rest.
func shellFile(base string, rest []arg) (int, bool) {
	if !isShell(base) {
		return 0, false
	}
	first, command, stdin, noexec := shellArgs(rest)
	if command || stdin || noexec || first >= len(rest) {
		return 0, false
	}
	return first, true
}

// innerShell handles `bash -c STRING`. A literal STRING is parsed as shell
// in place: the bash part itself stays (its program file and redirections,
// never the string as a file), then the string's own parts follow at the
// same conditional depth, starting in the current directory. The inner shell
// is a child process: its `cd` and its variables end with it, and it sees no
// unexported variable of the outer one. A STRING the parse cannot know
// stays an ordinary part; one that does not parse is one error part, and one
// nested deeper than maxShellDepth is one unparsed part.
func (p *callParser) innerShell(program string, rest []arg, script arg, lead []FileRef, redirs []*syntax.Redirect) {
	if !script.resolved {
		files := append(append(lead, p.attribute(filepath.Base(program), rest)...), p.redirFiles(redirs)...)
		p.emit(Part{Lang: LangSh, Program: program, Args: argTexts(rest), Files: files})
		return
	}
	p.emit(Part{Lang: LangSh, Program: program, Args: argTexts(rest), Files: append(lead, p.redirFiles(redirs)...)})
	if p.shellDepth >= maxShellDepth {
		p.emit(Part{Lang: LangSh, Status: StatusUnparsed, Error: fmt.Sprintf("shell -c nested over %d levels", maxShellDepth)})
		return
	}
	if !p.expand(len(script.text) * parseCost) {
		p.emit(Part{Lang: LangSh, Status: StatusUnparsed, Error: fmt.Sprintf("shell -c strings over %d bytes in all", maxExpandedBytes/parseCost)})
		return
	}
	file, err := parseShell(script.text, filepath.Base(program) == "zsh")
	if err != nil {
		p.emit(Part{Lang: LangSh, Status: StatusError, Error: fmt.Sprintf("%s -c: %v", filepath.Base(program), err)})
		return
	}
	dir, vars, unmatched, arrays := p.dir, p.vars, p.unmatched, p.arrays
	p.vars, p.unmatched, p.arrays = map[string][]string{}, map[string][]bool{}, map[string][]string{}
	p.shellDepth++
	defer func() {
		p.dir, p.vars, p.unmatched, p.arrays = dir, vars, unmatched, arrays
		p.shellDepth--
	}()
	syntax.Walk(file, p.visit)
}

// cd moves the directory later parts resolve against. A literal relative
// target joins the current directory, an absolute one replaces it; `cd`
// alone, `cd -`, `cd ~…` and a target the parse cannot know leave the
// directory unknown until a later literal absolute `cd` or the end of the
// enclosing subshell.
func (p *callParser) cd(rest []arg) {
	ops := operands(rest)
	if len(ops) != 1 || !ops[0].resolved || ops[0].text == "" || strings.HasPrefix(ops[0].text, "~") {
		p.dir = ""
		return
	}
	target := ops[0].text
	switch {
	case filepath.IsAbs(target):
		p.dir = filepath.Clean(target)
	case p.dir != "":
		p.dir = filepath.Join(p.dir, target)
	}
}

// remoteRun reports a program whose arguments name paths on another machine
// or inside a container: ssh and mosh, and the exec (or run) verb of docker,
// podman, kubectl and oc.
func remoteRun(base string, rest []arg) bool {
	switch base {
	case "ssh", "mosh":
		return true
	case "docker", "podman", "kubectl", "oc":
		for _, a := range rest {
			switch {
			case a.text == "--":
				return false
			case a.text == "exec", a.text == "run" && (base == "docker" || base == "podman"):
				return true
			}
		}
	}
	return false
}
