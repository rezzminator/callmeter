package ingest

import (
	"strings"
	"testing"
)

func TestOnlyTheCommandsAJavaScriptCellRunsAreTaken(t *testing.T) {
	for code, want := range map[string]string{
		"await sh`git status`; const r = await sh(\"go test ./...\", {cwd})":   "git status|go test ./...",
		"await Bun.$`ls ${dir}`.quiet()\nawait $`pwd`":                         "ls $_|pwd",
		"// sh(\"echo private\")\n/* sh`echo private` */ sh('ls')":             "ls",
		"const doc = 'call sh(\"echo private\") here'; sh(`pwd`)":              "pwd",
		"const doc = `like sh(\"echo private\") or \\`sh\\``; sh('pwd')":       "pwd",
		"log(`${await sh('date')} // ${x}`); sh('ls')":                         "date|ls",
		"const re = /['\"`]sh\\(/g; sh('ls')":                                  "ls",
		"a = b / c; sh('ls')":                                                  "ls",
		"sh('ls'); if (x) /'/.test(y); const d = 'sh(\"echo private\")'":       "ls",
		"other.sh('echo private'); push('echo private'); sh(cmd); sh('a' + b)": "",
		"function sh(x) { return x }\nsh('echo private')":                      "",
		"sh(run('x')); sh('ls')":                                               "ls",
		"sh('never closed":                                                     "",
	} {
		if got := strings.Join(jsShells(code), "|"); got != want {
			t.Errorf("%s\n runs %q, want %q", code, got, want)
		}
	}
}
