package apitest

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"nextserver/internal/store"
)

// Store is an in-memory auth.SettingsStore.
type Store struct {
	mu sync.Mutex
	m  map[string]string
}

// NewStore returns an empty Store.
func NewStore() *Store { return &Store{m: map[string]string{}} }

// GetSetting returns the value or an error wrapping store.ErrNotFound.
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	if !ok {
		return "", fmt.Errorf("get setting %q: %w", key, store.ErrNotFound)
	}
	return v, nil
}

// SetSetting stores a value.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = value
	return nil
}

// DeleteSetting removes a key.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
	return nil
}

// ListSettings returns a copy of everything.
func (s *Store) ListSettings(ctx context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.m), nil
}
