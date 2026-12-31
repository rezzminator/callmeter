package omp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const session = "01aaaaaa-0000-7000-8000-000000000001"

func put(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func head(id string) string {
	return `{"type":"title","v":1,"title":"a name"}` + "\n" + `{"type":"session","id":"` + id + `","timestamp":"2026-10-01T10:00:00.000Z","cwd":"/work"}` + "\n"
}

func TestAChatsAgentsAreFoundByTheirPlace(t *testing.T) {
	folder := t.TempDir()
	main := put(t, filepath.Join(folder, "2026-10-01T10-00-00-000Z_"+session+".jsonl"), head(session))
	below := strings.TrimSuffix(main, ".jsonl")
	put(t, filepath.Join(below, "Anna.jsonl"), head("a")+`{"type":"session_init","id":"00000001","agent":"scout","parentToolCallId":"toolu_1"}`+"\n")
	put(t, filepath.Join(below, "Anna", "Anna.Bob.jsonl"), head("b"))
	put(t, filepath.Join(below, "__advisor.jsonl"), head("c"))
	put(t, filepath.Join(below, "changes.jsonl"), `{"type":"change"}`+"\n")
	var ids []string
	for _, agent := range Agents(main) {
		ids = append(ids, strings.TrimPrefix(agent.ID, session))
		if got := AgentPath(main, agent.ID); got != agent.Path {
			t.Errorf("AgentPath(%s) = %s, want %s", agent.ID, got, agent.Path)
		}
	}
	if got := strings.Join(ids, " "); got != "/Anna /Anna/Anna.Bob /__advisor" {
		t.Errorf("agents = %s", got)
	}
	if got := AgentIDOf(session, "Anna.Bob"); got != session+"/Anna/Anna.Bob" {
		t.Errorf("the id of a nested agent = %s", got)
	}
	for name, want := range map[string]string{"Anna": "scout toolu_1", "__advisor": "advisor "} {
		kind, parent, err := ReadAgentMeta(filepath.Join(below, name+".jsonl"))
		if kind+" "+parent != want || err != nil {
			t.Errorf("ReadAgentMeta(%s) = %s %s, %v, want %s", name, kind, parent, err, want)
		}
	}
	// omp is still writing the agent's first lines.
	put(t, filepath.Join(below, "New.jsonl"), head("d")+`{"type":"session_init","id":"00000001","agent":"sco`)
	if kind, _, err := ReadAgentMeta(filepath.Join(below, "New.jsonl")); kind != "" || err != nil {
		t.Errorf("ReadAgentMeta of a half-written head = %q, %v", kind, err)
	}
}

func TestOnlyAnOmpFileIsOne(t *testing.T) {
	folder := t.TempDir()
	for text, want := range map[string]bool{
		head(session): true,
		`{"type":"user","uuid":"x","message":{}}`: false,
		"": false,
	} {
		if got := IsSession(put(t, filepath.Join(folder, "f.jsonl"), text)); got != want {
			t.Errorf("IsSession(%.40q) = %v, want %v", text, got, want)
		}
	}
	if IsSession(filepath.Join(folder, "none.jsonl")) {
		t.Error("a missing file is a session")
	}
}

// The path of a read tells its range; what is no file has no file_path.
func TestAReadsRangeComesFromItsPath(t *testing.T) {
	for path, want := range map[string]string{
		"a.go":                `{"file_path":"/work/a.go"}`,
		"a.go:50-59":          `{"file_path":"/work/a.go","limit":10,"offset":50}`,
		"/x/a.go:50+5":        `{"file_path":"/x/a.go","limit":5,"offset":50}`,
		"https://example.com": `{"url":"https://example.com"}`,
		"local://notes.md":    `{"path":"local://notes.md"}`,
	} {
		args, err := json.Marshal(map[string]string{"path": path})
		if err != nil {
			t.Fatal(err)
		}
		if got := string(Call{Name: "read", Args: args}.Input("/work", nil)); got != want {
			t.Errorf("read %s = %s, want %s", path, got, want)
		}
	}
}
