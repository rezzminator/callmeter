package ingest

import "strings"

// jsShells lists the command lines a JavaScript cell runs: sh`…`, Bun.$`…`,
// $`…`, sh("…"), with `$_` for a value put into one. It reads the code's own
// marks, so a comment or a text that only shows such a call is none, and it
// stops at the first place where a slash could open a regular expression or
// divide: past a wrong guess text would read as code.
func jsShells(code string) []string {
	s := jsScan{code: code}
	s.run(false)
	return s.found
}

type jsScan struct {
	code  string
	at    int
	last  string // the word or mark before at, "" at the start
	prior string // the one before it
	found []string
	lost  bool // the rest cannot be told
}

func (s *jsScan) see(token string) { s.prior, s.last = s.last, token }

// run reads code to its end, or in a template's hole to the brace that closes it.
func (s *jsScan) run(hole bool) {
	depth := 0
	for s.at < len(s.code) && !s.lost {
		c := s.code[s.at]
		rest := s.code[s.at:]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			s.at++
		case strings.HasPrefix(rest, "//"):
			end := strings.IndexByte(rest, '\n')
			if end < 0 {
				return
			}
			s.at += end
		case strings.HasPrefix(rest, "/*"):
			end := strings.Index(rest[2:], "*/")
			if end < 0 {
				return
			}
			s.at += end + 4
		case c == '/':
			s.slash()
		case c == '"' || c == '\'' || c == '`':
			s.text()
			s.see(`""`)
		case wordByte(c):
			end := s.at
			for end < len(s.code) && wordByte(s.code[end]) {
				end++
			}
			word := s.code[s.at:end]
			s.at = end
			s.see(word)
			if word == "sh" || word == "$" {
				s.shell(word)
			}
		default:
			s.at++
			switch c {
			case '{':
				depth++
			case '}':
				if depth--; depth < 0 && hole {
					return
				}
			}
			s.see(string(c))
		}
	}
}

func wordByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// slash passes a division or a regular expression.
func (s *jsScan) slash() {
	switch last := s.last; {
	case last == ")" || last == "}" || jsKeyword[last]:
		s.lost = true
		return
	case last == "]" || last == `""` || last != "" && wordByte(last[0]):
		s.at++
		s.see("/")
		return
	}
	class := false
	for s.at++; s.at < len(s.code); s.at++ {
		switch c := s.code[s.at]; {
		case c == '\n':
			s.lost = true
			return
		case c == '\\':
			s.at++
		case c == '[':
			class = true
		case c == ']':
			class = false
		case c == '/' && !class:
			s.at++
			s.see(`""`)
			return
		}
	}
	s.lost = true
}

// jsKeyword are the words a regular expression may follow; any of them ends the
// reading, for some may also be a name.
var jsKeyword = map[string]bool{"return": true, "typeof": true, "case": true, "in": true, "of": true, "delete": true, "void": true,
	"throw": true, "new": true, "else": true, "do": true, "instanceof": true, "yield": true, "await": true}

// text passes the string or template at at and returns what it holds, a hole of
// a template as `$_`.
func (s *jsScan) text() string {
	quote := s.code[s.at]
	var b strings.Builder
	for s.at++; s.at < len(s.code); s.at++ {
		c := s.code[s.at]
		switch {
		case c == quote:
			s.at++
			return b.String()
		case c == '\n' && quote != '`':
			s.lost = true
			return ""
		case c == '\\' && s.at+1 < len(s.code):
			s.at++
			switch c = s.code[s.at]; c {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case '\n':
			default:
				b.WriteByte(c)
			}
		case quote == '`' && strings.HasPrefix(s.code[s.at:], "${"):
			s.at += 2
			s.see("{")
			s.run(true)
			s.at-- // on the brace that closed it
			b.WriteString("$_")
		default:
			b.WriteByte(c)
		}
	}
	s.lost = true
	return ""
}

// shell takes the command line behind the name of a shell, when a whole text is
// there: the template it tags, or its first argument.
func (s *jsScan) shell(name string) {
	switch before := s.prior; {
	case before == "." && !(name == "$" && strings.HasSuffix(strings.TrimRight(s.code[:s.at-len(name)], " \n\t"), "Bun.")):
		return // a method of something else
	case before == "function" || before == "const" || before == "let" || before == "var" || before == "class":
		s.lost = true // the cell's own
		return
	}
	at := s.at
	for at < len(s.code) && (s.code[at] == ' ' || s.code[at] == '\n' || s.code[at] == '\t') {
		at++
	}
	if at < len(s.code) && s.code[at] == '`' {
		s.at = at
		s.keep(s.text())
		return
	}
	if name != "sh" || at >= len(s.code) || s.code[at] != '(' {
		return
	}
	for at++; at < len(s.code) && (s.code[at] == ' ' || s.code[at] == '\n' || s.code[at] == '\t'); {
		at++
	}
	if at >= len(s.code) || !strings.ContainsRune("\"'`", rune(s.code[at])) {
		s.see("(") // the scan goes on behind the bracket
		s.at = strings.IndexByte(s.code[s.at:], '(') + s.at + 1
		return
	}
	s.at = at
	line := s.text()
	next := strings.TrimLeft(s.code[s.at:], " \n\t")
	if strings.HasPrefix(next, ")") || strings.HasPrefix(next, ",") {
		s.keep(line)
	}
}

func (s *jsScan) keep(line string) {
	s.see(`""`)
	if !s.lost && strings.TrimSpace(line) != "" {
		s.found = append(s.found, line)
	}
}
