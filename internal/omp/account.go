package omp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// AgentDB is home's agent.db: omp's credentials, encrypted, and the usage
// meters it read (usage_history).
func AgentDB(home string) string { return filepath.Join(home, "agent.db") }

// agentDBWait bounds the wait for a write of omp's own.
const agentDBWait = 2 * time.Second

// Accounts names the account behind each credential of a chat's home, and
// behind each credential pin of any home it knows. omp keeps a credential's
// account id only in its encrypted data, so the id is taken from the usage
// meters omp read with it, which name the account in the clear. No secret is
// read, and the e-mail addresses read to match the two stay in memory.
type Accounts struct {
	rows map[int64]string           // auth_credentials.id of the chat's home
	keys map[int64]bool             // auth_credentials.id -> an API key in every home that has the row
	pins map[string]string          // credential_pin hash
	all  map[string]map[string]bool // provider -> the accounts its credentials name, "" for an API key's none
}

// LoadAccounts reads the agent.db of each of homes, the chat's own first; one
// that does not exist holds no account.
func LoadAccounts(homes ...string) (*Accounts, error) {
	a := &Accounts{rows: map[int64]string{}, keys: map[int64]bool{}, pins: map[string]string{}, all: map[string]map[string]bool{}}
	var failed []error
	for i, home := range homes {
		if err := a.load(home, i == 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, err)
		}
	}
	return a, errors.Join(failed...)
}

// identity is one account as usage_history names it.
type identity struct {
	provider, account, email string
	parts                    []string // of account_key: `oauth|account:…|email:…|org:…|project:…`
}

func (id identity) part(name string) string {
	for _, part := range id.parts {
		if value, ok := strings.CutPrefix(part, name+":"); ok {
			return value
		}
	}
	return ""
}

// pin is the hash omp's credential_pin entries give the account: SHA-256 over
// provider, account, e-mail, organization and project, NUL between them.
func (id identity) pin(email string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{id.provider, id.part("account"), email, id.part("org"), id.part("project")}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func (a *Accounts) load(home string, own bool) (err error) {
	path := AgentDB(home)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("omp accounts: %w", err)
	}
	db, err := sqlitedb.OpenReadWrite(path, agentDBWait)
	if err != nil {
		return fmt.Errorf("omp accounts: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return fmt.Errorf("omp accounts of %s: %w", path, err)
	}
	var known []identity
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT provider, account_key, COALESCE(account_id, ''), COALESCE(email, '') FROM usage_history`)
	if err != nil {
		return fmt.Errorf("omp accounts of %s: %w", path, err)
	}
	for rows.Next() {
		var id identity
		var accountKey string
		if err := rows.Scan(&id.provider, &accountKey, &id.account, &id.email); err != nil {
			return errors.Join(fmt.Errorf("omp accounts of %s: %w", path, err), rows.Close())
		}
		id.parts = strings.Split(accountKey, "|")
		if id.account == "" {
			id.account = id.part("account")
		}
		if id.account == "" {
			continue
		}
		known = append(known, id)
		a.pins[id.pin(id.email)] = id.account
		a.pins[id.pin(id.part("email"))] = id.account
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("omp accounts of %s: %w", path, err)
	}
	credentials, err := db.QueryContext(ctx, `SELECT id, provider, credential_type, COALESCE(identity_key, '') FROM auth_credentials`)
	if err != nil {
		return fmt.Errorf("omp accounts of %s: %w", path, err)
	}
	for credentials.Next() {
		var row int64
		var provider, kind, identityKey string
		if err := credentials.Scan(&row, &provider, &kind, &identityKey); err != nil {
			return errors.Join(fmt.Errorf("omp accounts of %s: %w", path, err), credentials.Close())
		}
		key, seen := a.keys[row]
		a.keys[row] = kind != credentialOAuth && (key || !seen)
		account := ""
		if kind == credentialOAuth {
			if account = accountOf(known, provider, identityKey); account == "" {
				continue
			}
		}
		if own && account != "" {
			a.rows[row] = account
		}
		if a.all[provider] == nil {
			a.all[provider] = map[string]bool{}
		}
		a.all[provider][account] = true
	}
	if err := errors.Join(credentials.Err(), credentials.Close()); err != nil {
		return fmt.Errorf("omp accounts of %s: %w", path, err)
	}
	return nil
}

// credentialOAuth is the credential_type of a login; any other is an API key,
// which is billed by itself and belongs to no subscription.
const credentialOAuth = "oauth"

// accountOf is the account of the credential identityKey names
// (`email:…|org:…`, or `account:…`): that of the one identity holding every
// part of it.
func accountOf(known []identity, provider, identityKey string) string {
	if identityKey == "" {
		return ""
	}
	parts := strings.Split(identityKey, "|")
	for _, id := range known {
		if id.provider == provider && !slices.ContainsFunc(parts, func(part string) bool { return !slices.Contains(id.parts, part) }) {
			return id.account
		}
	}
	return identity{parts: parts}.part("account")
}

// Credential is the account of credential row id of the chat's home, "" unknown.
func (a *Accounts) Credential(id int64) string { return a.rows[id] }

// Key reports whether credential row id is an API key.
func (a *Accounts) Key(id int64) bool { return a.keys[id] }

// Pin is the account a credential_pin hash names, "" unknown.
func (a *Accounts) Pin(hash string) string { return a.pins[hash] }

// Only is provider's account where the homes hold just one and no API key, else
// "".
func (a *Accounts) Only(provider string) string {
	if len(a.all[provider]) == 1 {
		for account := range a.all[provider] {
			return account
		}
	}
	return ""
}

// Account is the account id behind credential in home: a credential row of its
// agent.db (its id in digits) or a credential_pin hash, looked up in every home
// of the same sessions folder. "" when nothing names it.
func Account(home, credential string) (string, error) {
	accounts, err := LoadAccounts(homesOf(home)...)
	if row, parseErr := strconv.ParseInt(credential, 10, 64); parseErr == nil {
		return accounts.Credential(row), err
	}
	return accounts.Pin(credential), err
}

// homesOf is home, then the other homes of its sessions folder.
func homesOf(home string) []string {
	dirs := []string{home}
	for _, h := range Homes(os.Getenv) {
		if all := h.Dirs(); slices.Contains(all, home) {
			for _, dir := range all {
				if dir != home {
					dirs = append(dirs, dir)
				}
			}
		}
	}
	return dirs
}

// Payers follows a session file and says which account paid each request. omp
// writes a credential_pin after the first answer an account served and after
// each move to another one, so an answer is the pinned account's until a pin
// right behind it says otherwise. Its fields are its whole state.
type Payers struct {
	Pinned  map[string]string   `json:"pinned,omitempty"`  // provider -> the hash of its last pin
	Last    map[string]string   `json:"last,omitempty"`    // provider -> the request of its last answer
	Unknown map[string][]string `json:"unknown,omitempty"` // provider -> requests with no account yet
	Keyed   map[string]bool     `json:"keyed,omitempty"`   // provider -> its last answer was an API key's
	Signed  bool                `json:"signed,omitempty"`  // an answer has named its credential: this omp writes it
}

// unknownKept bounds the requests kept for an account still to be named: a
// provider with no account at all never names one.
const unknownKept = 200

// Answered is the account of an answer of provider, "" for an API key's and for
// one unknown so far. used is false for one that failed before it cost anything.
// omp names the stored credential that served an answer; one it names none for
// came from a key of the environment or the settings.
func (p *Payers) Answered(a *Accounts, provider string, credential *int64, requestID string, used bool) string {
	keyed := credential != nil && a.Key(*credential) || credential == nil && used && p.Signed
	p.Signed = p.Signed || credential != nil
	set(&p.Keyed, provider, keyed)
	if keyed {
		delete(p.Last, provider) // no pin behind it is meant for it
		return ""
	}
	set(&p.Last, provider, requestID)
	if credential == nil && used && p.Pinned[provider] == "" {
		return "" // unless a pin follows
	}
	return p.of(a, provider, credential, requestID)
}

// Aside is the account of a side call of provider, "" for one unknown so far:
// omp does not say what served it, so it is the last answer's.
func (p *Payers) Aside(a *Accounts, provider, requestID string) string {
	if p.Keyed[provider] {
		return ""
	}
	return p.of(a, provider, nil, requestID)
}

func (p *Payers) of(a *Accounts, provider string, credential *int64, requestID string) string {
	account := a.Pin(p.Pinned[provider])
	if account == "" && credential != nil {
		account = a.Credential(*credential)
	}
	if account == "" {
		account = a.Only(provider)
	}
	if account == "" {
		p.wait(provider, requestID)
	}
	return account
}

func (p *Payers) wait(provider, requestID string) {
	waiting := append(p.Unknown[provider], requestID)
	set(&p.Unknown, provider, waiting[max(len(waiting)-unknownKept, 0):])
}

// Inherit takes an entry of the history a fork copied: the account it left the
// chat with pays on, as omp pins one again only when it changes.
func (p *Payers) Inherit(a *Accounts, e *Entry) {
	if e.Type == typePin {
		p.Pin(a, e.Provider, e.Hash)
	}
}

// Pin takes a credential_pin entry and returns the account it names and the
// requests to give it: the answer before it, and those that waited.
func (p *Payers) Pin(a *Accounts, provider, hash string) (account string, requests []string) {
	set(&p.Pinned, provider, hash)
	if last := p.Last[provider]; last != "" {
		requests = append(requests, last)
	}
	account = a.Pin(hash)
	if account == "" {
		return "", nil
	}
	for _, id := range p.Unknown[provider] {
		if !slices.Contains(requests, id) {
			requests = append(requests, id)
		}
	}
	delete(p.Unknown, provider)
	return account, requests
}

// Named are the requests whose account a pin named before omp's meters did.
func (p *Payers) Named(a *Accounts) map[string][]string {
	named := map[string][]string{}
	for provider, requests := range p.Unknown {
		if account := a.Pin(p.Pinned[provider]); account != "" {
			named[account] = append(named[account], requests...)
			delete(p.Unknown, provider)
		}
	}
	return named
}

func set[V any](m *map[string]V, key string, value V) {
	if *m == nil {
		*m = map[string]V{}
	}
	(*m)[key] = value
}
