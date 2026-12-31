package callmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// How far each omp session file was read (omp_files), and the writes an omp
// chat makes that no Claude Code hook does.

// OmpFile is one omp session file as its last ingest left it.
type OmpFile struct {
	ID      string // the session id of a main chat, a sub-agent's agent id
	Session string
	Path    string
	Size    int64 // of the file when it was read, and its mtime (Unix ns)
	MTime   int64
	ReadTo  int64 // the end of the last line taken
	// LastEntry is the id of that line's entry, State what its reader needs to go
	// on, JSON without any text of the chat.
	LastEntry string
	State     string
}

const ompFileColumns = "file_id, session_id, path, size, mtime, read_to, last_entry, state"

// OmpFiles lists the files read of chat session.
func (s *Store) OmpFiles(ctx context.Context, session string) (map[string]OmpFile, error) {
	files := map[string]OmpFile{}
	err := s.eachOmpFile(ctx, "WHERE session_id = ?", []any{session}, func(f OmpFile) { files[f.ID] = f })
	return files, err
}

// OmpFileStats lists every file read by its path, without its state.
func (s *Store) OmpFileStats(ctx context.Context) (map[string]OmpFile, error) {
	files := map[string]OmpFile{}
	err := s.eachOmpFile(ctx, "", nil, func(f OmpFile) {
		f.State = ""
		files[f.Path] = f
	})
	return files, err
}

func (s *Store) eachOmpFile(ctx context.Context, where string, args []any, take func(OmpFile)) error {
	return each(ctx, s.db, s.path, "list the omp files", "SELECT "+ompFileColumns+" FROM omp_files "+where, args, func(scan func(...any) error) error {
		var f OmpFile
		if err := scan(&f.ID, &f.Session, &f.Path, &f.Size, &f.MTime, &f.ReadTo, &f.LastEntry, &f.State); err != nil {
			return err
		}
		take(f)
		return nil
	})
}

// PutOmpFile stores how far f was read.
func (t *Tx) PutOmpFile(ctx context.Context, f OmpFile) error {
	_, err := t.exec(ctx, "keep the place in omp file "+f.ID, "INSERT OR REPLACE INTO omp_files ("+ompFileColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		f.ID, f.Session, bound{column: "omp_files.path", value: f.Path}, f.Size, f.MTime, f.ReadTo, f.LastEntry, f.State)
	return err
}

// CallFile is one file a call changed beyond the one its own row names: a row
// of call_files. A nil count is not known.
type CallFile struct {
	Tool                     string // Edit or Write
	Path                     string
	Bytes, BytesBefore       *int64
	LinesAdded, LinesRemoved *int64
}

// PutCallFiles replaces the call_files rows of call toolUseID, made at ts.
func (t *Tx) PutCallFiles(ctx context.Context, toolUseID string, ts int64, files []CallFile) error {
	if !t.complete {
		return nil
	}
	if other, err := t.othersCall(ctx, toolUseID); other || err != nil {
		return err
	}
	if _, err := t.exec(ctx, "clear the files of call "+toolUseID, "DELETE FROM call_files WHERE tool_use_id = ?", toolUseID); err != nil {
		return err
	}
	for i, f := range files {
		if _, err := t.exec(ctx, "keep a file of call "+toolUseID, `INSERT INTO call_files
			(tool_use_id, seq, ts, tool, file_path, file_bytes, file_bytes_before, lines_added, lines_removed) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			toolUseID, i+1, ts, f.Tool, bound{column: "call_files.file_path", value: f.Path}, f.Bytes, f.BytesBefore, f.LinesAdded, f.LinesRemoved); err != nil {
			return err
		}
	}
	return nil
}

// PutCallCommits replaces the call_commits rows of call toolUseID, made at ts:
// the commits it made beyond the one its own row names.
func (t *Tx) PutCallCommits(ctx context.Context, toolUseID string, ts int64, commits []Commit) error {
	if !t.complete {
		return nil
	}
	if other, err := t.othersCall(ctx, toolUseID); other || err != nil {
		return err
	}
	if _, err := t.exec(ctx, "clear the commits of call "+toolUseID, "DELETE FROM call_commits WHERE tool_use_id = ?", toolUseID); err != nil {
		return err
	}
	for i, commit := range commits {
		if _, err := t.exec(ctx, "keep a commit of call "+toolUseID,
			"INSERT INTO call_commits (tool_use_id, seq, ts, commit_sha, commit_branch) VALUES (?, ?, ?, ?, ?)",
			toolUseID, i+1, ts, commit.SHA, commit.Branch); err != nil {
			return err
		}
	}
	return nil
}

// SetRequestAccount says that account paid each of requests.
func (t *Tx) SetRequestAccount(ctx context.Context, account string, requests []string) error {
	if !t.complete {
		return nil
	}
	for _, id := range requests {
		if other, err := t.othersRequest(ctx, id); err != nil {
			return err
		} else if other {
			continue
		}
		if _, err := t.exec(ctx, "name the account of request "+id,
			"UPDATE requests SET account_uuid = ?1 WHERE request_id = ?2 AND account_uuid IS NOT ?1", account, id); err != nil {
			return err
		}
	}
	return nil
}

// PutSideCall writes r, a model call outside the conversation that its own
// program recorded and priced, as a side call row (SourceLedger).
func (t *Tx) PutSideCall(ctx context.Context, r Request) error {
	r.Source, r.Pending = Ptr(SourceLedger), Ptr(false)
	return t.UpsertRequest(ctx, r, Overwrite)
}

// DropDiscarded removes the answer that r, its usage written again under a new
// id, stands for: the one of the same loop, time, model and tokens. Its calls
// stay, of a request not known.
func (t *Tx) DropDiscarded(ctx context.Context, r Request) error {
	rows, err := t.tx.QueryContext(ctx, `SELECT request_id FROM requests WHERE session_id = ? AND agent_id IS ? AND ts = ? AND model IS ? AND request_id != ?
		AND source IS NOT ? AND input_tokens IS ? AND cache_read_tokens IS ? AND cache_creation_tokens IS ? AND output_tokens IS ?`,
		r.SessionID, r.AgentID, r.TS, r.Model, r.RequestID, SourceLedger, r.InputTokens, r.CacheReadTokens, r.CacheCreationTokens, r.OutputTokens)
	if err != nil {
		return fmt.Errorf("callmeter store %s: look for the answer %q discards: %w", t.path, r.RequestID, err)
	}
	var id string
	for rows.Next() && err == nil {
		err = rows.Scan(&id)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("callmeter store %s: look for the answer %q discards: %w", t.path, r.RequestID, err)
	}
	if id == "" {
		return nil
	}
	for _, statement := range []string{
		"DELETE FROM requests WHERE request_id = ?",
		"DELETE FROM request_iterations WHERE request_id = ?",
		"UPDATE calls SET request_id = NULL, result_tokens = NULL, result_basis = NULL, result_write_micros = NULL WHERE request_id = ?",
	} {
		if _, err := t.exec(ctx, "drop the discarded answer "+id, statement, id); err != nil {
			return err
		}
	}
	return nil
}

// SessionEventNear reports whether the store holds an event of the kind of
// session within slack ms of ts: the same start or end, told by another source.
func (s *Store) SessionEventNear(ctx context.Context, session, event string, ts, slack int64) (bool, error) {
	var near bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM events WHERE session_id = ? AND "+SessionEventIs("event", "?")+
		" AND ts BETWEEN ? AND ?)", session, event, ts-slack, ts+slack).Scan(&near)
	if err != nil {
		return false, fmt.Errorf("callmeter store %s: look for a %s of session %q: %w", s.path, event, session, err)
	}
	return near, nil
}

// OmpSessionCost is the running cost of an omp chat, in the place of the
// cost-state Claude Code writes: what its requests stored so far sum to, side
// calls and sub-agents included, with the times its reader summed.
func (t *Tx) OmpSessionCost(ctx context.Context, session string, cost CostState) (*CostState, error) {
	rows, err := t.tx.QueryContext(ctx,
		"SELECT COALESCE(model, ''), SUM(cost_usd_micros) FROM requests WHERE session_id = ? AND cost_usd_micros IS NOT NULL GROUP BY 1", session)
	fail := func(err error) error {
		return fmt.Errorf("callmeter store %s: sum the cost of session %q: %w", t.path, session, err)
	}
	if err != nil {
		return nil, fail(err)
	}
	total := 0.0
	cost.ModelCosts = map[string]float64{}
	for rows.Next() {
		var model string
		var micros sql.NullInt64
		if err := rows.Scan(&model, &micros); err != nil {
			return nil, fail(errors.Join(err, rows.Close()))
		}
		usd := float64(micros.Int64) / 1e6
		total += usd
		if model = strings.TrimSpace(model); modelCostKey.MatchString(model) {
			cost.ModelCosts[model] += usd
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fail(err)
	}
	cost.SessionID, cost.CostUSD = session, &total
	return &cost, nil
}
