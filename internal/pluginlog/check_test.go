package pluginlog

import (
	"maps"
	"os"
	"path/filepath"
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
