// Package provider defines the adapter contract. Provider-specific logic lives
// inside adapter implementations and nowhere else; adapters translate external
// data into model.Snapshot and never touch the database, Telegram, or scheduler
// state.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"monAI/internal/model"
)

// Canonical display order. Every user-facing surface (API listings, Telegram
// messages, documentation) uses this order so providers never appear in an
// arbitrary or alphabetical sequence.
var displayOrder = []string{"codex", "gemini", "claude", "zai", "opencode"}

// Order returns the canonical position of a provider ID. Unknown providers sort
// after the known ones.
func Order(providerID string) int {
	for i, id := range displayOrder {
		if id == providerID {
			return i
		}
	}
	return len(displayOrder)
}

// SortProviderIDs orders provider IDs by the canonical provider sequence.
func SortProviderIDs(ids []string) []string {
	out := make([]string, len(ids))
	copy(out, ids)
	sort.SliceStable(out, func(i, j int) bool {
		return Order(out[i]) < Order(out[j])
	})
	return out
}

// Account is one configured account handed to an adapter.
type Account struct {
	ProviderID  string
	AccountID   string
	Name        string
	BaseURL     string // adapter default when empty
	Credentials map[string]string
}

// Credential returns a trimmed credential value.
func (a Account) Credential(name string) string {
	return strings.TrimSpace(a.Credentials[strings.ToLower(name)])
}

// FetchRequest is the full input of one adapter fetch.
type FetchRequest struct {
	Account Account
	Client  *http.Client
	Now     time.Time
	// SaveCredentials persists rotated credentials (e.g. OAuth refresh tokens)
	// outside the database. Nil means "keep in memory only".
	SaveCredentials func(fields map[string]string) error
	// AllowRefresh authorises adapters to redeem a refresh token. It is off by
	// default: refreshing rotates single-use tokens and would invalidate the
	// copy held by the official CLI, so operators opt in explicitly.
	AllowRefresh bool
}

// Adapter is implemented once per provider.
type Adapter interface {
	// ID is the stable, lowercase provider identifier (e.g. "zai").
	ID() string
	// Name is the human-readable provider name (e.g. "GLM Coding Plan").
	Name() string
	// RequiredCredentials lists the credential keys an enabled account must
	// provide. Values are stored lowercase.
	RequiredCredentials() []string
	// Fetch retrieves and normalizes the account's quota/usage windows.
	// Errors must be wrapped without including credential values.
	Fetch(ctx context.Context, req FetchRequest) (*model.Snapshot, error)
}

// AccountValidator optionally overrides the required-field check when an
// adapter accepts alternative credential keys.
type AccountValidator interface {
	ValidateAccount(a Account) error
}

var slug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Registry holds the registered adapters.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{adapters: map[string]Adapter{}} }

// Register adds an adapter. IDs must be unique lowercase slugs.
func (r *Registry) Register(a Adapter) error {
	if a == nil {
		return errors.New("provider: nil adapter")
	}
	id := a.ID()
	if !slug.MatchString(id) {
		return fmt.Errorf("provider: invalid adapter id %q", id)
	}
	if strings.TrimSpace(a.Name()) == "" {
		return fmt.Errorf("provider %q: empty name", id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.adapters[id]; exists {
		return fmt.Errorf("provider: adapter %q already registered", id)
	}
	r.adapters[id] = a
	return nil
}

// Get returns an adapter by ID.
func (r *Registry) Get(id string) (Adapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[id]
	return a, ok
}

// All returns adapters in canonical display order.
func (r *Registry) All() []Adapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Adapter, 0, len(r.adapters))
	for _, a := range r.adapters {
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return Order(out[i].ID()) < Order(out[j].ID()) })
	return out
}

// IDs returns registered adapter IDs in canonical display order.
func (r *Registry) IDs() []string {
	out := make([]string, 0)
	for _, a := range r.All() {
		out = append(out, a.ID())
	}
	return out
}

// ValidateCredentials reports missing required credential keys, using the
// env-var style name so operators can fix their .env.
func ValidateCredentials(a Adapter, acct Account) error {
	if v, ok := a.(AccountValidator); ok {
		return v.ValidateAccount(acct)
	}
	var missing []string
	for _, field := range a.RequiredCredentials() {
		if acct.Credential(field) == "" {
			missing = append(missing, fmt.Sprintf("%s_%s_%s",
				strings.ToUpper(a.ID()), strings.ToUpper(acct.AccountID), strings.ToUpper(field)))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("provider %s account %s: missing credentials: %s",
		a.ID(), acct.AccountID, strings.Join(missing, ", "))
}
