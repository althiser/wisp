package apitest

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"wisp/internal/store"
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

// UpdateSetting updates an existing value.
func (s *Store) UpdateSetting(ctx context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; !ok {
		return store.ErrNotFound
	}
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

// SetupAuth sets the first password and creates its session.
func (s *Store) SetupAuth(ctx context.Context, password, sessionKey, sessionValue string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[store.AuthPasswordKey]; ok {
		return store.ErrConflict
	}
	s.deleteSessionsLocked("")
	s.m[store.AuthPasswordKey] = password
	s.m[sessionKey] = sessionValue
	return nil
}

// CreateAuthSession checks the password hash and replaces the old session.
func (s *Store) CreateAuthSession(ctx context.Context, password, key, value, replaceKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.m[store.AuthPasswordKey]; !ok || current != password {
		return store.ErrNotFound
	}
	if _, ok := s.m[key]; ok {
		return store.ErrConflict
	}
	delete(s.m, replaceKey)
	s.m[key] = value
	return nil
}

// ChangeAuthPassword replaces the password hash and revokes other sessions.
func (s *Store) ChangeAuthPassword(ctx context.Context, current, next, keepKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if password, ok := s.m[store.AuthPasswordKey]; !ok || password != current {
		return store.ErrNotFound
	}
	s.m[store.AuthPasswordKey] = next
	s.deleteSessionsLocked(keepKey)
	return nil
}

// DeleteAuthSessions removes every session.
func (s *Store) DeleteAuthSessions(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteSessionsLocked("")
	return nil
}

func (s *Store) deleteSessionsLocked(keepKey string) {
	for key := range s.m {
		if key != keepKey && strings.HasPrefix(key, store.AuthSessionPrefix) {
			delete(s.m, key)
		}
	}
}
