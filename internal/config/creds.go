package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// CredStore persists credentials that providers rotate at runtime (OAuth
// refresh tokens). Environment variables always win over the file; the file is
// only used for values the service itself obtained or for credentials copied
// out of an official CLI.
//
// File format:
//
//	{"version":1,"providers":{"codex":{"personal":{"access_token":"..."}}}}
type CredStore struct {
	mu   sync.Mutex
	path string
	data credFile
}

type credFile struct {
	Version   int                                     `json:"version"`
	Providers map[string]map[string]map[string]string `json:"providers"`
}

// OpenCredStore loads (or initializes) the credential file at path.
func OpenCredStore(path string) (*CredStore, error) {
	cs := &CredStore{path: path, data: credFile{Version: 1, Providers: map[string]map[string]map[string]string{}}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: read credentials file: %w", err)
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &cs.data); err != nil {
			return nil, fmt.Errorf("config: parse credentials file %s: %w", path, err)
		}
	}
	if cs.data.Providers == nil {
		cs.data.Providers = map[string]map[string]map[string]string{}
	}
	if cs.data.Version == 0 {
		cs.data.Version = 1
	}
	return cs, nil
}

// Fields returns the stored credential fields for a provider account.
func (c *CredStore) Fields(providerID, accountID string) map[string]string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	if byAcct, ok := c.data.Providers[providerID]; ok {
		for k, v := range byAcct[accountID] {
			out[k] = v
		}
	}
	return out
}

// Save merges fields into the stored credentials and rewrites the file with
// mode 0600. The write is atomic (temp file + rename).
func (c *CredStore) Save(providerID, accountID string, fields map[string]string) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	byAcct, ok := c.data.Providers[providerID]
	if !ok {
		byAcct = map[string]map[string]string{}
		c.data.Providers[providerID] = byAcct
	}
	acct, ok := byAcct[accountID]
	if !ok {
		acct = map[string]string{}
		byAcct[accountID] = acct
	}
	for k, v := range fields {
		if v == "" {
			continue
		}
		acct[k] = v
	}
	b, err := json.MarshalIndent(c.data, "", "  ")
	if err != nil {
		return fmt.Errorf("config: encode credentials: %w", err)
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create credentials dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create credentials temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("config: chmod credentials: %w", err)
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("config: write credentials: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("config: sync credentials: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close credentials: %w", err)
	}
	if err := os.Rename(tmpName, c.path); err != nil {
		return fmt.Errorf("config: replace credentials: %w", err)
	}
	return nil
}

// Path returns the credential file path.
func (c *CredStore) Path() string {
	if c == nil {
		return ""
	}
	return c.path
}
