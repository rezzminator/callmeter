package callmeter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Account is the signed-in Claude account of a seat, read from its account file
// (paths.AccountFile): its ids and rate-limit tier, never its name or email.
// A zero Account is a seat with no subscription sign-in (an API key, or the
// file absent).
type Account struct {
	UUID             string
	OrganizationUUID string
	RateLimitTier    string
}

// ReadAccount reads the oauthAccount of a Claude Code account file. An absent
// file is the zero Account and no error: a seat that never signed in.
func ReadAccount(path string) (Account, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Account{}, nil
	}
	if err != nil {
		return Account{}, fmt.Errorf("callmeter: read account file %s: %w", path, err)
	}
	var file struct {
		OAuthAccount *struct {
			AccountUUID               string `json:"accountUuid"`
			OrganizationUUID          string `json:"organizationUuid"`
			OrganizationRateLimitTier string `json:"organizationRateLimitTier"`
			UserRateLimitTier         string `json:"userRateLimitTier"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(content, &file); err != nil {
		return Account{}, fmt.Errorf("callmeter: decode account file %s (%d bytes): %w", path, len(content), err)
	}
	if file.OAuthAccount == nil {
		return Account{}, nil
	}
	a := file.OAuthAccount
	tier := a.OrganizationRateLimitTier
	if tier == "" {
		tier = a.UserRateLimitTier
	}
	return Account{UUID: a.AccountUUID, OrganizationUUID: a.OrganizationUUID, RateLimitTier: tier}, nil
}

// Reading is one meter_readings row: one usage meter's percentage as Claude
// Code reported it to the status line.
type Reading struct {
	TS             int64 // Unix ms the reading was first seen
	Meter          string
	UsedPercentage float64
	ResetsAt       int64 // Unix ms
	Account        Account
	SeatDir        *string
	Host           *string
	SessionID      *string
}

// key is the reading's identity: one account's (else one seat's) meter at one
// percentage within one reset window. A redraw repeats it; it is stored once,
// at the time it was first seen.
func (r Reading) key() string {
	owner := r.Account.UUID
	if owner == "" && r.SeatDir != nil {
		owner = "seat:" + *r.SeatDir
	}
	return owner + "|" + r.Meter + "|" + strconv.FormatInt(r.ResetsAt, 10) + "|" +
		strconv.FormatFloat(r.UsedPercentage, 'g', -1, 64)
}

// ParseMeters reads the usage meters of a status line payload: every window of
// its rate_limits object (five_hour, seven_day, seven_day_fable, …: a
// used_percentage and a resets_at in Unix seconds), plus each entry of its
// model-scoped `limits` array, named `{kind}:{model}` in lower case
// (weekly_scoped:fable), whose resets_at is RFC 3339. A window lacking either
// value, or with a percentage that is negative or not a number, is skipped and
// named in the returned error; the rest are returned. A payload with no
// rate_limits (an API-key seat) has no meters and no error. The readings carry
// Meter, UsedPercentage and ResetsAt only.
func ParseMeters(payload []byte) (readings []Reading, sessionID string, err error) {
	var status struct {
		SessionID  string                     `json:"session_id"`
		RateLimits map[string]json.RawMessage `json:"rate_limits"`
	}
	if err := json.Unmarshal(payload, &status); err != nil {
		return nil, "", fmt.Errorf("callmeter: decode status line payload (%d bytes): %w", len(payload), err)
	}
	var skipped []string
	for name, raw := range status.RateLimits {
		if name == "limits" || string(raw) == "null" {
			continue
		}
		var window struct {
			UsedPercentage *float64 `json:"used_percentage"`
			ResetsAt       *float64 `json:"resets_at"`
		}
		if json.Unmarshal(raw, &window) != nil || window.ResetsAt == nil || !validPercent(window.UsedPercentage) {
			skipped = append(skipped, name)
			continue
		}
		readings = append(readings, Reading{
			Meter: name, UsedPercentage: *window.UsedPercentage, ResetsAt: int64(math.Round(*window.ResetsAt * 1000)),
		})
	}
	if raw, ok := status.RateLimits["limits"]; ok && string(raw) != "null" {
		var scoped []struct {
			Kind  string `json:"kind"`
			Scope struct {
				Model struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
			Percent  *float64 `json:"percent"`
			ResetsAt string   `json:"resets_at"`
		}
		if err := json.Unmarshal(raw, &scoped); err != nil {
			skipped = append(skipped, "limits")
		}
		for _, limit := range scoped {
			name := strings.ToLower(strings.TrimSpace(limit.Kind))
			if model := strings.ToLower(strings.TrimSpace(limit.Scope.Model.DisplayName)); model != "" {
				name += ":" + model
			}
			resets, parseErr := time.Parse(time.RFC3339, limit.ResetsAt)
			if name == "" || parseErr != nil || !validPercent(limit.Percent) {
				skipped = append(skipped, "limits["+name+"]")
				continue
			}
			readings = append(readings, Reading{Meter: name, UsedPercentage: *limit.Percent, ResetsAt: resets.UnixMilli()})
		}
	}
	if len(skipped) > 0 {
		err = fmt.Errorf("callmeter: status line meters skipped, malformed: %s", strings.Join(skipped, ", "))
	}
	return readings, status.SessionID, err
}

func validPercent(p *float64) bool { return p != nil && !math.IsNaN(*p) && *p >= 0 }

// InsertReading stores r unless a reading with its key is stored already: the
// first sighting keeps its ts. A store whose schema is incomplete holds no
// meter_readings table yet: the reading is refused with an error, never
// dropped in silence.
func (t *Tx) InsertReading(ctx context.Context, r Reading) error {
	if !t.complete {
		return fmt.Errorf("callmeter store %s: meter reading %s not stored: the schema is incomplete", t.path, r.Meter)
	}
	if _, err := t.tx.ExecContext(ctx, `INSERT OR IGNORE INTO meter_readings
		(reading_id, ts, meter, used_percentage, resets_at, account_uuid, organization_uuid, rate_limit_tier, seat_dir, host, session_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.key(), r.TS, r.Meter, r.UsedPercentage, r.ResetsAt, nullable(r.Account.UUID), nullable(r.Account.OrganizationUUID),
		nullable(r.Account.RateLimitTier), r.SeatDir, r.Host, r.SessionID); err != nil {
		return fmt.Errorf("callmeter store %s: insert meter reading %s: %w", t.path, r.Meter, err)
	}
	return nil
}
