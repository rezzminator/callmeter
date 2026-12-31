package omp

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// toolNames are omp's tools that have a Claude Code twin, under the twin's
// name; every other tool keeps its own.
var toolNames = map[string]string{
	"bash": "Bash", "read": "Read", "edit": "Edit", "write": "Write", "grep": "Grep", "glob": "Glob",
	"task": "Agent", "web_search": "WebSearch", "eval": "Eval",
}

// ToolName is the name the store keeps for omp's tool name.
func ToolName(name string) string {
	if twin, ok := toolNames[name]; ok {
		return twin
	}
	return name
}

// Call is one tool call of an answer.
type Call struct {
	ID   string
	Name string // omp's
	Args json.RawMessage
}

// Calls lists the tool calls of an answer, in order.
func (m *Message) Calls() []Call {
	var calls []Call
	for _, block := range m.Blocks() {
		if block.Type == "toolCall" && block.ID != "" {
			calls = append(calls, Call{ID: block.ID, Name: block.Name, Args: block.Arguments})
		}
	}
	return calls
}

// Result is what a call returned: a toolResult message, or the job_result of a
// call that went on in the background.
type Result struct {
	CallID  string
	Name    string // omp's
	Content json.RawMessage
	IsError bool
	Details Details
}

// Details is the part of a result's details callmeter reads, over all tools.
type Details struct {
	// edit: one file, or several
	Path     string       `json:"path"`
	Move     string       `json:"move"`
	Diff     string       `json:"diff"`
	Rejected string       `json:"rejected"`
	PerFile  []FileResult `json:"perFileResults"`
	// read and write
	ResolvedPath   string          `json:"resolvedPath"`
	TouchesNoFiles bool            `json:"touchesNoFiles"`
	IsDirectory    bool            `json:"isDirectory"`
	FileSize       *int64          `json:"fileSize"`
	TotalLines     *int64          `json:"totalLines"`
	DisplayContent json.RawMessage `json:"displayContent"` // an object for read, text for grep
	// bash and eval
	ExitCode   *int64   `json:"exitCode"`
	WallTimeMS *float64 `json:"wallTimeMs"`
	TimedOut   bool     `json:"timedOut"`
	Changes    []struct {
		Tool  string     `json:"tool"`
		Inner FileResult `json:"inner"`
	} `json:"changes"`
	ChangesOmitted int64 `json:"changesOmitted"`
	Cells          []struct {
		Events []struct {
			Op     string `json:"op"`
			Cmd    string `json:"cmd"`
			Output string `json:"output"` // its first 500 characters
		} `json:"statusEvents"`
	} `json:"cells"`
	// task
	Progress []struct {
		ID    string `json:"id"`
		Agent string `json:"agent"`
	} `json:"progress"`
	Async *struct {
		State string `json:"state"`
		JobID string `json:"jobId"`
		Type  string `json:"type"`
	} `json:"async"`
	// web_search
	Response *struct {
		Model string `json:"model"`
		Usage *struct {
			Input  int64 `json:"inputTokens"`
			Output int64 `json:"outputTokens"`
		} `json:"usage"`
	} `json:"response"`
	Meta struct {
		Truncation *spill `json:"truncation"`
		Minimized  *spill `json:"minimized"`
	} `json:"meta"`
}

// spill is how much a tool put out before omp cut it, and the file that holds it.
type spill struct {
	TotalBytes int64  `json:"totalBytes"`
	InputBytes int64  `json:"inputBytes"`
	ArtifactID string `json:"artifactId"`
}

// FileResult is one file of an edit's result, or one a command changed.
type FileResult struct {
	Path         string `json:"path"`
	ResolvedPath string `json:"resolvedPath"`
	Move         string `json:"move"`
	Diff         string `json:"diff"`
	Rejected     string `json:"rejected"`
}

// Running reports whether the call went on in the background after this result.
func (r *Result) Running() bool { return r.Details.Async != nil && r.Details.Async.State == "running" }

// ResultOf is the result an entry carries, nil for any other entry.
func ResultOf(e *Entry) *Result {
	var r Result
	var details json.RawMessage
	switch {
	case e.Type == typeMessage && e.Message.Role == "toolResult":
		m := e.Message
		r = Result{CallID: m.ToolCallID, Name: m.ToolName, Content: m.Content, IsError: m.IsError}
		details = m.Details
	case e.Type == typeCustom && e.CustomType == customJob:
		var job struct {
			CallID string `json:"toolCallId"`
			Name   string `json:"toolName"`
			Result struct {
				Content json.RawMessage `json:"content"`
				Details json.RawMessage `json:"details"`
				IsError bool            `json:"isError"`
			} `json:"result"`
		}
		if json.Unmarshal(e.Data, &job) != nil {
			return nil
		}
		r = Result{CallID: job.CallID, Name: job.Name, Content: job.Result.Content, IsError: job.Result.IsError}
		details = job.Result.Details
	default:
		return nil
	}
	// A field of another type leaves only itself empty (encoding/json reads on).
	if err := json.Unmarshal(details, &r.Details); err != nil && !errors.As(err, new(*json.UnmarshalTypeError)) {
		r.Details = Details{}
	}
	if e.Type == typeCustom && r.Details.Async != nil && r.Details.Async.State == "failed" {
		r.IsError = true
	}
	return &r
}

// selectorPart is the range or mode omp's read takes at the end of a path.
const selectorPart = `:(?:raw|conflicts|-?\d+(?:[-+]\d*)?(?:,-?\d+(?:[-+]\d*)?)*)`

var (
	readSelector = regexp.MustCompile(`^(.*?)((?:` + selectorPart + `)+)$`)
	firstRange   = regexp.MustCompile(`:(\d+)(?:([-+])(\d*))?(?:$|[:,])`)
)

// virtual reports whether a path names no file: a URL or one of omp's own
// addresses (local://, agent://, proc://…).
func virtual(path string) bool { return strings.Contains(path, "://") }

// filePath is a file as a tool named it, made absolute against cwd.
func filePath(path, cwd string) string {
	if path == "" || filepath.IsAbs(path) || strings.HasPrefix(path, "~") || cwd == "" {
		return path
	}
	return filepath.Join(cwd, path)
}

// Input is a call's arguments under the names Claude Code's tools give them, so
// the sanitizer, the file columns and the reports read both alike; result, nil
// before it is known, says whether a read named a file at all. omp's intent `i`
// is Claude Code's description.
func (c Call) Input(cwd string, result *Result) json.RawMessage {
	args := map[string]json.RawMessage{}
	if json.Unmarshal(c.Args, &args) != nil || args == nil {
		return json.RawMessage(`{}`) // arguments cut off mid-stream
	}
	for name, value := range args {
		if string(value) == "null" {
			delete(args, name)
		}
	}
	rename := func(from, to string) {
		if value, ok := args[from]; ok {
			delete(args, from)
			args[to] = value
		}
	}
	text := func(name string) string {
		var s string
		_ = json.Unmarshal(args[name], &s) // of another type: no text
		return s
	}
	set := func(name string, value any) {
		encoded, err := json.Marshal(value)
		if err == nil {
			args[name] = encoded
		}
	}
	rename("i", "description")
	switch c.Name {
	case "read":
		path, selector := text("path"), ""
		if match := readSelector.FindStringSubmatch(path); match != nil {
			path, selector = match[1], match[2]
		}
		switch {
		case strings.HasPrefix(path, "http://"), strings.HasPrefix(path, "https://"):
			delete(args, "path")
			set("url", path)
		case path == "", virtual(path), result != nil && result.Details.IsDirectory:
		default:
			delete(args, "path")
			set("file_path", filePath(path, cwd))
			if match := firstRange.FindStringSubmatch(selector); match != nil {
				start, _ := strconv.ParseInt(match[1], 10, 64)
				set("offset", start)
				end, err := strconv.ParseInt(match[3], 10, 64)
				switch {
				case match[2] == "":
					set("limit", 1)
				case err != nil: // to the end
				case match[2] == "+":
					set("limit", end)
				default:
					set("limit", max(end-start+1, 0))
				}
			}
		}
	case "write":
		if path := text("path"); path != "" && !virtual(path) {
			delete(args, "path")
			set("file_path", filePath(path, cwd))
		}
	case "edit":
		if files := editedFiles(text("input"), result); len(files) > 0 {
			set("file_path", filePath(files[0], cwd))
			set("files", len(files))
		}
	case "glob":
		if _, ok := args["pattern"]; !ok {
			rename("path", "pattern")
		}
	case "task":
		var tasks []struct {
			Agent string `json:"agent"`
			Task  string `json:"task"`
		}
		if json.Unmarshal(args["tasks"], &tasks) == nil {
			var types []string
			prompts := 0
			for _, task := range tasks {
				if task.Agent == "" {
					task.Agent = "task" // omp's default agent
				}
				if !slices.Contains(types, task.Agent) {
					types = append(types, task.Agent)
				}
				prompts += len(task.Task)
			}
			set("subagent_type", strings.Join(types, ","))
			set("agents", len(tasks))
			set("prompt_bytes", prompts)
		}
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

// scriptFile are the lines of an edit script that name the file it edits, over
// the forms omp's edit tool takes.
var scriptFile = regexp.MustCompile(`(?m)^(?:@@:open (.+)|\*\*\* (?:Update|Add|Delete) File: (.+)|\[([^\]#]+)(?:#\w+)?\])\s*$`)

// editedFiles are the files of an edit, by its result, else by its script.
func editedFiles(script string, result *Result) (files []string) {
	if result != nil {
		for _, file := range result.edited() {
			files = append(files, file.Path)
		}
	}
	if len(files) > 0 {
		return files
	}
	for _, match := range scriptFile.FindAllStringSubmatch(script, -1) {
		if path := match[1] + match[2] + match[3]; !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	return files
}

// edited are the files an edit's result names, the refused ones left out.
func (r *Result) edited() (files []FileResult) {
	all := r.Details.PerFile
	if len(all) == 0 {
		all = []FileResult{{Path: r.Details.Path, Move: r.Details.Move, Diff: r.Details.Diff, Rejected: r.Details.Rejected}}
	}
	for _, file := range all {
		if file.Move != "" {
			file.Path = file.Move
		}
		if file.Path != "" && file.Rejected == "" {
			files = append(files, file)
		}
	}
	return files
}

// FileChange is one file a call changed. A count that is not known is nil.
type FileChange struct {
	Tool           string // Edit or Write
	Path           string
	Added, Removed *int64 // lines
	Before, After  *int64 // bytes; Before 0 for a file the call created
}

// Changes lists the files the call changed, each once, with the line counts
// its result shows: an edit's files, a write's, and those a command or an eval
// cell changed, which omp lists in their details.
func (r *Result) Changes(input json.RawMessage) (changes []FileChange) {
	add := func(tool string, file FileResult) {
		path := file.Path
		if file.ResolvedPath != "" {
			path = file.ResolvedPath
		}
		if file.Move != "" {
			path = file.Move
		}
		if path == "" || slices.ContainsFunc(changes, func(c FileChange) bool { return c.Path == path }) {
			return
		}
		change := FileChange{Tool: tool, Path: path}
		if file.Diff != "" {
			added, removed := diffLines(file.Diff)
			change.Added, change.Removed = &added, &removed
		}
		changes = append(changes, change)
	}
	switch r.Name {
	case "edit":
		for _, file := range r.edited() {
			add("Edit", file)
		}
	case "write":
		if r.IsError || r.Details.TouchesNoFiles {
			break
		}
		var named struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(input, &named) // Input wrote it
		if named.FilePath != "" {
			add("Write", FileResult{Path: named.FilePath, ResolvedPath: r.Details.ResolvedPath})
		}
	case "bash", "eval":
		for _, change := range r.Details.Changes {
			add(ToolName(change.Tool), change.Inner)
		}
	}
	return changes
}

// diffLines counts the added and removed lines of omp's diff text, whose every
// line opens with its sign and its number.
func diffLines(diff string) (added, removed int64) {
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			removed++
		}
	}
	return added, removed
}

// Response is the result in the shape Claude Code gives that tool's
// tool_response: what callmeter measures the real output, the read range, the
// spill file and a commit from. chat is the main transcript, whose folder holds
// the spilled outputs.
func (r *Result) Response(chat string) json.RawMessage {
	response := map[string]any{}
	if size, id := r.spilled(); size > 0 {
		response["persistedOutputSize"] = size
		if id != "" && chat != "" {
			response["persistedOutputPath"] = filepath.Join(chatFolder(chat), "local", id+".log")
		}
	}
	switch r.Name {
	case "bash":
		response["stdout"] = TextOf(r.Content)
	case "edit", "write":
		// The files and their lines are Changes.
		response["structuredPatch"] = []int{}
	case "read":
		var shown struct {
			Text  *string  `json:"text"`
			Start *int64   `json:"startLine"`
			Lines []*int64 `json:"lineNumbers"`
		}
		if json.Unmarshal(r.Details.DisplayContent, &shown) != nil || shown.Text == nil {
			response["content"] = r.Content
			break
		}
		lines := int64(strings.Count(strings.TrimSuffix(*shown.Text, "\n"), "\n") + 1)
		if shown.Lines != nil { // a nil number is a line that stands for some left out
			lines = int64(len(shown.Lines))
			for _, number := range shown.Lines {
				if number == nil {
					lines--
				}
			}
		}
		file := map[string]any{"content": *shown.Text, "numLines": lines}
		if shown.Start != nil {
			file["startLine"] = *shown.Start
		}
		if r.Details.TotalLines != nil {
			file["totalLines"] = *r.Details.TotalLines
		}
		response["file"] = file
	default:
		if len(response) == 0 {
			if len(r.Content) == 0 {
				return json.RawMessage(`[]`)
			}
			return r.Content
		}
		response["content"] = r.Content
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return encoded
}

// spilled is how many bytes the tool put out when omp cut its output, and the
// id of the file that holds them; 0 for an output shown whole.
func (r *Result) spilled() (size int64, id string) {
	if cut := r.Details.Meta.Truncation; cut != nil && cut.TotalBytes > 0 {
		return cut.TotalBytes, cut.ArtifactID
	}
	if cut := r.Details.Meta.Minimized; cut != nil && cut.InputBytes > 0 {
		return cut.InputBytes, cut.ArtifactID
	}
	return 0, ""
}

// failureOpenings are what omp writes in place of the output of a call that did
// not run, or was stopped, and the opening Claude Code gives the same end.
var failureOpenings = []struct{ omp, claude string }{
	{"Tool call denied by user", "Claude requested permissions to "},
	{"Tool call denied by extension", "PreToolUse:"},
	{"Tool execution was aborted", interrupted},
	{"Operation aborted", interrupted},
	{"Tool was not executed because the run was aborted", interrupted},
	{"Permission request superseded by user steering", interrupted},
	{"Skipped due to ", refused},
	{"Tool call was not executed because ", refused},
}

const (
	interrupted = "The user doesn't want to proceed with this tool use."
	refused     = "<tool_use_error>"
)

// Failure is the text of a failed call as Claude Code would open it, which is
// all its class is read from: `Exit code N` for a command, the opening of a
// denial, an interruption or a refusal, else omp's own text.
func (r *Result) Failure() string {
	text := TextOf(r.Content)
	for _, opening := range failureOpenings {
		if strings.HasPrefix(text, opening.omp) {
			return opening.claude
		}
	}
	if r.Details.ExitCode != nil && *r.Details.ExitCode != 0 {
		return "Exit code " + itoa(*r.Details.ExitCode)
	}
	return text
}

// Interrupted reports whether the call was stopped by the person.
func (r *Result) Interrupted() bool { return r.IsError && r.Failure() == interrupted }
