package pluginlog

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckCountsLinesNoLogMayHold(t *testing.T) {
	dir := t.TempDir()
	lines := `{"msg":"fine","detail":{"path":"/tmp/demo"}}
{"msg":"to demo@` + `example.test"}
{"detail":{"prompt":"invented"}}
{"detail":{"prompt":"[undeclared]"}}
ghp_inventedinvented
`
	if err := os.WriteFile(filepath.Join(dir, "info.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Check(dir)
	want := map[[2]string]int64{{"info.jsonl", KindEmail}: 1, {"info.jsonl", KindUndeclared}: 1, {"info.jsonl", KindSecret}: 1}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("got %v err=%v, want %v", got, err, want)
	}
	if got, err := Check(filepath.Join(dir, "absent")); err != nil || len(got) != 0 {
		t.Fatalf("absent dir: %v %v", got, err)
	}
	// A log that cannot be listed is never "nothing found".
	if got, err := Check(filepath.Join(dir, "info.jsonl")); err == nil {
		t.Fatalf("a file read as a log folder: %v", got)
	}
}

// Cut leaves every line a line of the same length and the same JSON around
// what it removed, and a line another writer appends meanwhile whole.
func TestCutOverwritesInPlaceWhileALogGrows(t *testing.T) {
	const address, key = "demo@" + "example.test", "ghp_" + "inventedinvented"
	dir := t.TempDir()
	path := filepath.Join(dir, "info.jsonl")
	dirty := `{"msg":"a\n` + address + ` \u001b` + address + ` ` + key + `","detail":{"path":"/tmp","prompt": {"a":1} ,"n":7,"rows":3}}` + "\n"
	if err := os.WriteFile(path, []byte(strings.Repeat(dirty, 3000)), 0o600); err != nil {
		t.Fatal(err)
	}
	const appended = 2000
	done := make(chan error, 1)
	go func() {
		for i := range appended {
			if err := AppendLine(path, fmt.Appendf(nil, `{"msg":"line %d to %s"}`+"\n", i, address)); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	cut, err := Cut(dir)
	if err != nil || cut[[2]string{"info.jsonl", KindEmail}] < 3000 || cut[[2]string{"info.jsonl", KindSecret}] != 3000 || cut[[2]string{"info.jsonl", KindUndeclared}] != 3000 {
		t.Fatalf("Cut = %v, %v; want the 3000 lines of each kind", cut, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := Cut(dir); err != nil { // the lines that came behind the first pass
		t.Fatal(err)
	}
	if left, err := Check(dir); err != nil || len(left) != 0 {
		t.Fatalf("left after Cut: %v, %v", left, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(string(raw), "\n"), "\n")
	stars := func(text string) string { return strings.Repeat("*", len(text)) }
	want := `{"msg":"a\n` + stars(address) + ` \u001b` + stars(address) + ` ` + stars(key) + `","detail":{"path":"/tmp","prompt": ""      ,"n":0,"rows":3}}` + "\n"
	if len(lines) != 3000+appended || lines[0] != want || lines[2999] != want {
		t.Fatalf("%d lines, want %d; the first is %s want %s", len(lines), 3000+appended, lines[0], want)
	}
	for i, line := range lines[3000:] {
		if !json.Valid([]byte(line)) || !strings.HasPrefix(line, fmt.Sprintf(`{"msg":"line %d to *`, i)) {
			t.Fatalf("appended line %d = %s", i, line)
		}
	}
}

// The end of a JSON escape before an @ is no address.
func TestAnEscapeIsNoAddress(t *testing.T) {
	if kinds := Sensitive(`{"msg":"a\n@` + `scope.test"}`); kinds != nil {
		t.Errorf("found %v", kinds)
	}
}
