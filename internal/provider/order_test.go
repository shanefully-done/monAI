package provider

import (
	"context"
	"testing"

	"monAI/internal/model"
)

type stubAdapter struct{ id string }

func (s stubAdapter) ID() string                    { return s.id }
func (s stubAdapter) Name() string                  { return s.id }
func (s stubAdapter) RequiredCredentials() []string { return nil }
func (s stubAdapter) Fetch(context.Context, FetchRequest) (*model.Snapshot, error) {
	return nil, nil
}

// TestRegistryCanonicalOrder is the single source of truth for how providers
// appear everywhere: API listings, Telegram messages and documentation.
func TestRegistryCanonicalOrder(t *testing.T) {
	want := []string{"codex", "gemini", "claude", "zai", "opencode"}
	// Register in deliberately scrambled order.
	for _, id := range []string{"opencode", "claude", "zai", "codex", "gemini"} {
		if err := NewRegistry().Register(stubAdapter{id: id}); err != nil {
			t.Fatal(err)
		}
	}
	reg := NewRegistry()
	for _, id := range []string{"opencode", "claude", "zai", "codex", "gemini"} {
		if err := reg.Register(stubAdapter{id: id}); err != nil {
			t.Fatal(err)
		}
	}
	got := reg.IDs()
	if len(got) != len(want) {
		t.Fatalf("got %d providers, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestOrderPlacesUnknownLast(t *testing.T) {
	if Order("codex") != 0 {
		t.Fatalf("codex should be first, got %d", Order("codex"))
	}
	if Order("unknown") <= Order("opencode") {
		t.Fatal("unknown providers must sort after known ones")
	}
}

func TestSortProviderIDs(t *testing.T) {
	got := SortProviderIDs([]string{"zai", "codex", "opencode", "claude", "gemini"})
	want := []string{"codex", "gemini", "claude", "zai", "opencode"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestMissingCredentialNamesTheEnvVar(t *testing.T) {
	err := ValidateCredentials(stubAdapterWithCreds{"codex", []string{"access_token"}},
		Account{ProviderID: "codex", AccountID: "personal"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !contains(err.Error(), "CODEX_PERSONAL_ACCESS_TOKEN") {
		t.Fatalf("error should name the env var to set, got: %v", err)
	}
}

type stubAdapterWithCreds struct {
	id    string
	creds []string
}

func (s stubAdapterWithCreds) ID() string                    { return s.id }
func (s stubAdapterWithCreds) Name() string                  { return s.id }
func (s stubAdapterWithCreds) RequiredCredentials() []string { return s.creds }
func (s stubAdapterWithCreds) Fetch(context.Context, FetchRequest) (*model.Snapshot, error) {
	return nil, nil
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
