// Package model holds the provider-independent normalized representation that
// every adapter must produce. The engine, scheduler, notifier, REST API and
// Telegram bot operate exclusively on these types.
package model

import (
	"sort"
	"strings"
	"time"
)

// QuotaStatus describes the state of a single quota/usage entry.
type QuotaStatus string

const (
	// StatusAvailable means the provider returned usable information.
	StatusAvailable QuotaStatus = "available"
	// StatusUnavailable means the provider has the window but did not return
	// usable data for it in this fetch.
	StatusUnavailable QuotaStatus = "unavailable"
	// StatusUnsupported means the provider does not expose this information.
	StatusUnsupported QuotaStatus = "unsupported"
	// StatusError means the provider response for this entry could not be
	// parsed or was rejected.
	StatusError QuotaStatus = "error"
)

// Valid reports whether s is one of the defined statuses.
func (s QuotaStatus) Valid() bool {
	switch s {
	case StatusAvailable, StatusUnavailable, StatusUnsupported, StatusError:
		return true
	}
	return false
}

// Kind distinguishes a provider-enforced allowance from measured consumption
// and local capacity. Only KindQuota participates in quota alerts.
type Kind string

const (
	// KindQuota is a provider-enforced allowance (remaining percentage/amount).
	KindQuota Kind = "quota"
	// KindUsage is consumption over a period without a provider-enforced cap.
	KindUsage Kind = "usage"
	// KindCapacity is local/runtime resource information (never a subscription
	// quota).
	KindCapacity Kind = "capacity"
)

// Quota types. Adapters may use additional free-form values; these are the
// recognized windows used for display ordering.
const (
	TypeRolling = "rolling"
	TypeHourly  = "hourly"
	TypeDaily   = "daily"
	TypeWeekly  = "weekly"
	TypeMonthly = "monthly"
	TypeOther   = "other"
)

// Units. Percentage entries carry RemainingPercent; absolute entries carry
// Remaining/Total/Used.
const (
	UnitPercentage = "percentage"
	UnitTokens     = "tokens"
	UnitRequests   = "requests"
	UnitCredits    = "credits"
	UnitCount      = "count"
	UnitBytes      = "bytes"
	UnitMS         = "milliseconds"
)

// Quota is one normalized quota/usage window.
//
// Optional numeric fields are pointers: nil means "the provider did not
// report this value" and must never be rendered or compared as zero.
type Quota struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Kind             Kind           `json:"kind"`
	Type             string         `json:"type"`
	WindowSeconds    int64          `json:"window_seconds"`
	RemainingPercent *float64       `json:"remaining_percent"`
	Remaining        *float64       `json:"remaining"`
	Total            *float64       `json:"total"`
	Used             *float64       `json:"used"`
	Unit             string         `json:"unit"`
	ResetsAt         *time.Time     `json:"resets_at"`
	Status           QuotaStatus    `json:"status"`
	Metadata         map[string]any `json:"metadata"`
}

// Snapshot is the normalized result of one adapter fetch for one account.
type Snapshot struct {
	ProviderID   string    `json:"provider"`
	ProviderName string    `json:"provider_name"`
	AccountID    string    `json:"account_id"`
	AccountName  string    `json:"account_name"`
	FetchedAt    time.Time `json:"fetched_at"`
	Quotas       []Quota   `json:"quotas"`
	// Notes carries non-fatal adapter observations (e.g. "token refreshed",
	// "project auto-discovered"). Notes must never contain secrets.
	Notes []string `json:"notes,omitempty"`
}

// Percent returns remaining/total*100 when both are known and total > 0.
func Percent(remaining, total *float64) *float64 {
	if remaining == nil || total == nil || *total <= 0 {
		return nil
	}
	p := *remaining / *total * 100
	return &p
}

// TotalFrom returns remaining+used when both are known.
func TotalFrom(remaining, used *float64) *float64 {
	if remaining == nil || used == nil {
		return nil
	}
	t := *remaining + *used
	return &t
}

// SortedQuotas returns a copy ordered by window length, then type, then ID.
// This gives stable Telegram/API output independent of adapter ordering.
func SortedQuotas(in []Quota) []Quota {
	out := make([]Quota, len(in))
	copy(out, in)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.WindowSeconds != b.WindowSeconds {
			// zero window (unknown) sorts last
			if a.WindowSeconds == 0 {
				return false
			}
			if b.WindowSeconds == 0 {
				return true
			}
			return a.WindowSeconds < b.WindowSeconds
		}
		if ta, tb := typeRank(a.Type), typeRank(b.Type); ta != tb {
			return ta < tb
		}
		return strings.ToLower(a.ID) < strings.ToLower(b.ID)
	})
	return out
}

func typeRank(t string) int {
	switch strings.ToLower(t) {
	case TypeRolling, TypeHourly:
		return 0
	case TypeDaily:
		return 1
	case TypeWeekly:
		return 2
	case TypeMonthly:
		return 3
	case TypeOther:
		return 4
	default:
		return 5
	}
}

// AccountKey is the stable address of an account: provider/account.
func AccountKey(providerID, accountID string) string {
	return providerID + "/" + accountID
}
