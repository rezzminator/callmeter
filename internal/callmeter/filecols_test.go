package callmeter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// fileColsCell renders one pointer column for the table: <NULL> when absent.
func fileColsCell[T any](p *T) string {
	if p == nil {
		return "<NULL>"
	}
	return fmt.Sprint(*p)
}

func TestFileColumns(t *testing.T) {
	cases := []struct {
		name, tool, input, cwd, result string
		// path start lines total before, space-joined
		want, err string
	}{
		{
			"absolute read, no result", "Read", `{"file_path":"/tmp/demo-proj/a.md"}`, "/tmp/demo-proj", "",
			"/tmp/demo-proj/a.md 1 <NULL> <NULL> <NULL>", "",
		},
		{
			"relative ranged read, no result", "Read", `{"file_path":"a.md","offset":7,"limit":3}`,
			"/tmp/demo-proj", "", "/tmp/demo-proj/a.md 7 3 <NULL> <NULL>", "",
		},
		{
			"ranged read, the result wins field by field", "Read",
			`{"file_path":"/tmp/demo-proj/a.md","offset":7,"limit":3}`, "",
			`{"type":"text","file":{"startLine":4,"totalLines":9}}`, "/tmp/demo-proj/a.md 4 3 9 <NULL>", "",
		},
		{
			"read result without file keeps the input", "Read", `{"file_path":"/tmp/demo-proj/a.md","limit":5}`, "",
			`{"type":"text"}`, "/tmp/demo-proj/a.md 1 5 <NULL> <NULL>", "",
		},
		{
			"offset 0 reads from line 1, a fraction truncates", "Read",
			`{"file_path":"/tmp/demo-proj/a.md","offset":0,"limit":2.9}`, "", "",
			"/tmp/demo-proj/a.md 1 2 <NULL> <NULL>", "",
		},
		{
			"relative with no cwd stays relative", "Write", `{"file_path":"a.md","content":"x"}`, "", "",
			"a.md <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			"write create with null originalFile", "Write", `{"file_path":"/tmp/demo-proj/out.md","content":"x"}`, "",
			`{"type":"create","originalFile":null}`, "/tmp/demo-proj/out.md <NULL> <NULL> <NULL> 0", "",
		},
		{
			"write update", "Write", `{"file_path":"/tmp/demo-proj/out.md","content":"x"}`, "",
			`{"type":"update","originalFile":"abcd"}`, "/tmp/demo-proj/out.md <NULL> <NULL> <NULL> 4", "",
		},
		{
			"edit with originalFile", "Edit", `{"file_path":"n.md","old_string":"a","new_string":"b"}`,
			"/tmp/demo-proj", `{"filePath":"/tmp/demo-proj/n.md","originalFile":"ab"}`,
			"/tmp/demo-proj/n.md <NULL> <NULL> <NULL> 2", "",
		},
		{
			"edit without originalFile", "Edit", `{"file_path":"/tmp/demo-proj/n.md"}`, "",
			`{"filePath":"/tmp/demo-proj/n.md"}`, "/tmp/demo-proj/n.md <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			"multi edit", "MultiEdit", `{"file_path":"/tmp/demo-proj/a.md","edits":[]}`, "",
			`{"originalFile":"abc"}`, "/tmp/demo-proj/a.md <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			"notebook", "NotebookEdit", `{"notebook_path":"n.ipynb","new_source":""}`, "/tmp/demo-proj", "",
			"/tmp/demo-proj/n.ipynb <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			"not a file tool", "Bash", `{"file_path":"/tmp/demo-proj/a.md"}`, "", `{"originalFile":"ab"}`,
			"<NULL> <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			// A call naming no path is one Claude Code refused: nothing to read.
			"no path", "Edit", `{"old_string":"a"}`, "/tmp/demo-proj", "",
			"<NULL> <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			"notebook naming file_path only", "NotebookEdit", `{"file_path":"n.ipynb"}`, "", "",
			"<NULL> <NULL> <NULL> <NULL> <NULL>", "",
		},
		{
			"undecodable input", "Read", `{"file_path":7}`, "", "",
			"<NULL> <NULL> <NULL> <NULL> <NULL>", "decode Read input",
		},
		{
			"empty input", "Write", ``, "", "",
			"<NULL> <NULL> <NULL> <NULL> <NULL>", "decode Write input",
		},
		{
			// Claude Code's Read takes a number sent as a string and runs it.
			"a range sent as numeric strings is read as numbers", "Read",
			`{"file_path":"/tmp/demo-proj/a.md","offset":"7","limit":" 3 "}`, "", "",
			"/tmp/demo-proj/a.md 7 3 <NULL> <NULL>", "",
		},
		{
			"a mistyped offset leaves only the start unknown", "Read",
			`{"file_path":"/tmp/demo-proj/a.md","offset":"seven","limit":3}`, "", "",
			"/tmp/demo-proj/a.md <NULL> 3 <NULL> <NULL>",
			"decode Read input (62 bytes): offset: a string that holds no number",
		},
		{
			"a string naming no finite number stays unknown", "Read",
			`{"file_path":"/tmp/demo-proj/a.md","limit":"NaN"}`, "", "",
			"/tmp/demo-proj/a.md 1 <NULL> <NULL> <NULL>",
			"decode Read input (49 bytes): limit: a string that holds no number",
		},
		{
			"a range of another JSON type stays unknown", "Read",
			`{"file_path":"/tmp/demo-proj/a.md","limit":true}`, "", "",
			"/tmp/demo-proj/a.md 1 <NULL> <NULL> <NULL>",
			"decode Read input (48 bytes): limit: json: cannot unmarshal bool into Go value of type float64",
		},
		{
			"a mistyped result field keeps the others", "Read", `{"file_path":"/tmp/demo-proj/a.md"}`, "",
			`{"file":{"startLine":"x","numLines":2,"totalLines":9}}`, "/tmp/demo-proj/a.md 1 2 9 <NULL>",
			"decode Read result (54 bytes): startLine: json: cannot unmarshal string into Go value of type float64",
		},
		{
			"a mistyped write type keeps the prior size", "Write", `{"file_path":"/tmp/demo-proj/out.md","content":"x"}`, "",
			`{"type":7,"originalFile":"abcd"}`, "/tmp/demo-proj/out.md <NULL> <NULL> <NULL> 4",
			"decode Write result (32 bytes): type: json: cannot unmarshal number into Go value of type string",
		},
	}
	for _, tc := range cases {
		var c Call
		err := FileColumnsFromInput(&c, tc.tool, json.RawMessage(tc.input), tc.cwd)
		if err == nil && tc.result != "" {
			err = FileColumnsFromResult(&c, tc.tool, json.RawMessage(tc.result))
		}
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
		}
		got := strings.Join([]string{
			fileColsCell(c.FilePath), fileColsCell(c.ReadStart), fileColsCell(c.ReadLines),
			fileColsCell(c.ReadTotalLines), fileColsCell(c.FileBytesBefore),
		}, " ")
		if got != tc.want {
			t.Errorf("%s: path/start/lines/total/before = %s, want %s", tc.name, got, tc.want)
		}
		if c.FileBytes != nil {
			t.Errorf("%s: file_bytes = %d, want <NULL>: the caller stats the file", tc.name, *c.FileBytes)
		}
	}
}
