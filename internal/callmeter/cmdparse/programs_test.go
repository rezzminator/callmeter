package cmdparse

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The command lines a Python snippet runs, in the order written, whatever way
// they are put together; what is no literal reads `$_`.
func TestThePythonScanFindsTheCommandLinesASnippetRuns(t *testing.T) {
	code := `import subprocess, os
where = "/work"
line = f"cd {where} && make"
sh("one two")
r = await sh("cd %s; three" % where)
print(sh(line).strip())
subprocess.run(["go", "test", where, "a b"], check=True)
os.system("four " + where + " five")
await tool.bash({"command": "six"})
subprocess.run(unknown())
finish("sh no")
`
	results, err := Python3{}.Analyze(context.Background(), []Snippet{{ID: "a", Code: code}, {ID: "b", Code: "x = 1"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"one two", "cd %s; three", "cd $_ && make", "go test $_ 'a b'", "four /work five", "six"}
	if got := results[0].Shell; !slices.Equal(got, want) {
		t.Errorf("command lines = %q, want %q", got, want)
	}
	if got := results[1].Shell; len(got) != 0 {
		t.Errorf("command lines of a snippet that runs none = %q", got)
	}
}

// A hook asks for the programs of a command before it stores the call: no
// command may take it more than a moment or more than a little memory.
func TestNoCommandMakesTheHookPathGrow(t *testing.T) {
	lines := func(line string, n int) string { return strings.Repeat(line, n) }
	fill := func(unit string) string { return strings.Repeat(unit, maxCommandBytes/len(unit)-1) }
	for name, command := range map[string]string{
		"a doubled variable":    "a=0123456789\n" + lines("a=$a$a\n", 60) + "go test $a",
		"a doubled quote":       "a=0123456789\n" + lines("a=\"$a$a\"\n", 60) + "go test $a",
		"a doubled array":       "a=(x y)\n" + lines("a=(\"${a[@]}\" \"${a[@]}\")\n", 60) + "go test",
		"many uses of a long":   "a=" + strings.Repeat("x", 30000) + "\n" + lines("echo b$a\n", 3000) + "go test",
		"a long inner script":   "a='" + strings.Repeat("ls;", 9000) + "'\n" + lines("bash -c \"$a\"\n", 2000),
		"nested loops":          lines("for a in 1 2 3 4 5 6 7 8; do ", 200) + "echo $a$a$a" + lines("; done", 200),
		"deep subshells":        fill("("),
		"deep substitutions":    fill("$("),
		"deep closed subshells": strings.Repeat("( ", 9000) + "go test" + strings.Repeat(" )", 9000),
		"many wrappers":         fill("env ") + "go test",
		"many braces":           "echo " + fill("{a,b}"),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		began := time.Now()
		Programs(command)
		took := time.Since(began)
		runtime.ReadMemStats(&after)
		grown := (after.TotalAlloc - before.TotalAlloc) >> 20
		t.Logf("%-22s %8d KB  %v %d MB", name, len(command)>>10, took, grown)
		if grown > 400 {
			t.Errorf("%s: %d MB allocated", name, grown)
		}
	}
}

// A variable is what it held where the command ran, and nothing where that
// depends on the way the snippet took.
func TestAPythonVariableIsReadWhereTheCommandRuns(t *testing.T) {
	doubled := "a = 'x' * 1\na = 'echo 0123456789'\n" + strings.Repeat("a = a + a\n", 60) + "sh(a)\nsh('after')\n"
	for code, want := range map[string]string{
		"c = 'go test'\nsh(c)\nc = 'git log'\nsh(c)":                "go test|git log",
		"sh(c)\nc = 'late'":                                         "",
		"c = 'a'\nif x:\n  c = 'b'\n  sh(c)\nelse:\n  sh(c)\nsh(c)": "b|a",
		"c = 'a'\nif x:\n  y = 1\nsh(c)":                            "a",
		"c = 'a'\nfor c in names:\n  sh(c)\nsh(c)":                  "",
		"c = 'a'\nwhile x:\n  sh(c)\n  c = 'b'\n  sh(c)":            "b",
		"c = 'a'\ntry:\n  c = 'b'\nexcept E:\n  sh(c)\nsh(c)":       "",
		"c = 'a'\nwith open(p) as f:\n  c = 'b'\nsh(c)":             "b",
		"c = 'one'\ndef f(d):\n  sh(c)\n  sh(d)\nf('x')":            "one",
		"c = 'one'\ndef f():\n  sh(c)\nc = 'two'\nf()":              "",
		"d = 'out'\ndef f():\n  d = 'in'\n  sh(d)\nsh(d)":           "in|out",
		"c = 'a'\n[sh(c) for c in names]\nsh(c)":                    "a",
		"c = 'cd x'\nc += ' && ls'\nsh(c)":                          "cd x && ls",
		"where = '/w'\nc = f'cd {where}; ls'\nwhere = '/v'\nsh(c)":  "cd $_; ls",
		doubled: "after",
	} {
		results, err := Python3{}.Analyze(context.Background(), []Snippet{{ID: "a", Code: code}})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(results[0].Shell, "|"); got != want || results[0].Error != "" {
			t.Errorf("%.70q runs %.80q (%s), want %q", code, got, results[0].Error, want)
		}
	}
}
