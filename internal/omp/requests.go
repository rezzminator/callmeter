package omp

import (
	"errors"
	"fmt"
	"os"
	"slices"
)

// Request is one model request of a chat.
type Request struct {
	ID, APIRequestID           string // the store's request_id and api_request_id
	Session, Agent             string // Agent "" for the main chat
	TS                         int64  // Unix ms
	Provider, Model            string
	StopReason                 string // in Claude Code's words; aborted and error stay
	Account                    string // "" unknown
	Purpose                    string // what a side call was for, "" for a request of the conversation
	Input                      int64  // uncached
	CacheRead, CacheWrite      int64
	CacheWrite5m, CacheWrite1h *int64 // nil where the provider reports no split
	Output                     int64
	Thinking                   *int64
	CostMicros                 *int64 // omp's price; nil where it has none
}

func requestOf(id string, e *Entry, u *Usage) Request {
	r := Request{ID: id, TS: int64(e.Timestamp)}
	if u != nil {
		r.Input, r.CacheRead, r.CacheWrite, r.Output, r.Thinking = u.Input, u.CacheRead, u.CacheWrite, u.Output, u.Reasoning
		r.CacheWrite5m, r.CacheWrite1h = u.CacheSplit()
		r.CostMicros = u.CostMicros()
	}
	return r
}

// purposeSearch is the purpose of the model call a web search makes.
const purposeSearch = "web-search"

// PurposeDiscarded is the purpose of a side call that was an answer: omp took
// it out of the chat and wrote what it used again under a new id, with the time,
// the model and the tokens it had.
const PurposeDiscarded = "discarded-turn"

// Spending follows a session file and turns each entry that spent into its
// request: an answer, a side call (a model_usage entry: a caption, a title, a
// recap, a compaction…) or a web search whose own model call no such entry
// holds. Its fields are its whole state.
type Spending struct {
	Payers   Payers  `json:"payers"`
	Searches []int64 `json:"searches,omitempty"` // the input tokens of the web-search side calls no search has claimed
}

// Step is the request of e, nil for an entry that spent nothing. header is its
// file's.
func (s *Spending) Step(a *Accounts, header Header, e *Entry) *Request {
	switch {
	case e.Reply():
		m := e.Message
		r := requestOf(RequestID(header.ID, e), e, m.Usage)
		r.APIRequestID, r.Provider, r.Model, r.StopReason = m.RequestID, m.Provider, m.Model, stopReason(m.StopReason)
		r.Account = s.Payers.Answered(a, r.Provider, m.CredentialID, r.ID, m.Usage != nil && m.Usage.Tokens() > 0)
		return &r
	case e.Type == typeUsage:
		r := requestOf(key(header.ID, e.ID), e, e.Usage)
		r.Provider, r.Model, r.StopReason, r.Purpose = e.Provider, e.Model, stopReason(e.StopReason), e.Purpose
		r.Account = s.Payers.Aside(a, r.Provider, r.ID)
		if e.Purpose == purposeSearch {
			s.Searches = append(s.Searches, r.Input)
		}
		return &r
	}
	result := ResultOf(e)
	if result == nil || result.Details.Response == nil || result.Details.Response.Usage == nil {
		return nil
	}
	used := result.Details.Response.Usage
	if i := slices.Index(s.Searches, used.Input); i >= 0 {
		s.Searches = slices.Delete(s.Searches, i, i+1)
		return nil
	}
	r := requestOf(key(header.ID, e.ID), e, &Usage{Input: used.Input, Output: used.Output})
	r.Model, r.Purpose = result.Details.Response.Model, purposeSearch
	return &r
}

// Requests lists every request of the chat in main and its sub-agents, side
// calls included and the history copied from a parent chat left out. home names
// the accounts. Lines that do not decode are left out, their error returned
// beside the rest.
func Requests(home, main string) ([]Request, error) {
	header, err := ReadHeader(main)
	if err != nil {
		return nil, err
	}
	accounts, failed := LoadAccounts(homesOf(home)...)
	var all []Request
	for _, file := range append([]Agent{{Path: main}}, Agents(main)...) {
		own, err := ReadHeader(file.Path)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		inherited, err := inheritedIn(file.Path, own, header.CopiedBefore())
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		var spending Spending
		index := map[string]int{}
		err = eachEntry(file.Path, func(e *Entry, at int64) {
			if at < inherited {
				spending.Payers.Inherit(accounts, e)
				return
			}
			if e.Type == typePin {
				account, ids := spending.Payers.Pin(accounts, e.Provider, e.Hash)
				for _, id := range ids {
					if i, ok := index[id]; ok {
						all[i].Account = account
					}
				}
				return
			}
			if r := spending.Step(accounts, own, e); r != nil {
				r.Session, r.Agent = header.ID, file.ID
				index[r.ID] = len(all)
				all = append(all, *r)
			}
		})
		failed = errors.Join(failed, err)
	}
	return all, failed
}

// inheritedIn is InheritedEnd of the file at path.
func inheritedIn(path string, own Header, before int64) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("read omp session: %w", err)
	}
	defer func() { _ = file.Close() }()
	return InheritedEnd(file, own, before)
}

// eachEntry hands each entry of the file at path to take, with its offset.
func eachEntry(path string, take func(e *Entry, at int64)) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read omp session: %w", err)
	}
	defer func() { _ = file.Close() }()
	var bad error
	err = EachLine(file, func(raw []byte, at int64) bool {
		e, err := ParseEntry(raw)
		if err != nil {
			bad = errors.Join(bad, fmt.Errorf("omp session %s: %w", path, err))
		} else if e != nil {
			take(e, at)
		}
		return true
	})
	return errors.Join(bad, err)
}
