package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/store"
)

type memStore struct {
	mu sync.Mutex
	m  map[string]string
}

func newMem() *memStore { return &memStore{m: map[string]string{}} }

func (s *memStore) GetSetting(_ context.Context, k string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[k]
	if !ok {
		return "", fmt.Errorf("get %q: %w", k, store.ErrNotFound)
	}
	return v, nil
}
func (s *memStore) SetSetting(_ context.Context, k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	return nil
}
func (s *memStore) DeleteSetting(_ context.Context, k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, k)
	return nil
}
func (s *memStore) ListSettings(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.m), nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newSvc(t *testing.T, st SettingsStore, c *clock) *Service {
	t.Helper()
	s, err := New(context.Background(), st, Options{Now: c.Now, HashMemoryKiB: 1024, HashTime: 1, HashThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var ctx = context.Background()

func TestSetupLoginChange(t *testing.T) {
	st := newMem()
	c := &clock{t: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)}
	s := newSvc(t, st, c)

	if req, _ := s.SetupRequired(ctx); !req {
		t.Fatal("fresh store should require setup")
	}
	if _, err := s.Login(ctx, "k", "whatever1"); !errors.Is(err, ErrSetupRequired) {
		t.Fatalf("login before setup: %v", err)
	}
	if _, err := s.Setup(ctx, "short"); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("short password: %v", err)
	}
	tok1, err := s.Setup(ctx, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Setup(ctx, "another password"); !errors.Is(err, ErrSetupDone) {
		t.Fatalf("second setup: %v", err)
	}
	enc := st.m[SettingPassword]
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=1024,t=1,p=1$") || strings.Contains(enc, "correct horse") {
		t.Fatalf("stored hash looks wrong: %q", enc)
	}
	for k := range st.m {
		if strings.Contains(k, tok1) {
			t.Fatal("raw session token stored")
		}
	}
	if !s.Authenticate(ctx, tok1) {
		t.Fatal("setup session should be valid")
	}
	if _, err := s.Login(ctx, "k", "wrong password"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	tok2, err := s.Login(ctx, "k", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	tok3, _ := s.Login(ctx, "k", "correct horse")

	if err := s.ChangePassword(ctx, "k", tok2, "nope nope", "new password"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("change with wrong current: %v", err)
	}
	if err := s.ChangePassword(ctx, "k", tok2, "correct horse", "tiny"); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("change to short: %v", err)
	}
	if err := s.ChangePassword(ctx, "k", tok2, "correct horse", "new password"); err != nil {
		t.Fatal(err)
	}
	if s.Valid(tok1) || s.Valid(tok3) || !s.Valid(tok2) {
		t.Fatalf("after change: tok1 %v tok2 %v tok3 %v", s.Valid(tok1), s.Valid(tok2), s.Valid(tok3))
	}
	if _, err := s.Login(ctx, "k", "correct horse"); !errors.Is(err, ErrWrongPassword) {
		t.Fatal("old password still works")
	}
	if _, err := s.Login(ctx, "k", "new password"); err != nil {
		t.Fatal(err)
	}
	s.Logout(ctx, tok2)
	if s.Valid(tok2) {
		t.Fatal("logout did not end the session")
	}

	// Sessions survive a restart (new Service on the same store).
	tok4, _ := s.Login(ctx, "k", "new password")
	s2 := newSvc(t, st, c)
	if !s2.Valid(tok4) || s2.Valid(tok2) {
		t.Fatal("persisted sessions not reloaded correctly")
	}
}

func TestSessionExpiry(t *testing.T) {
	st := newMem()
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := newSvc(t, st, c)
	tok, _ := s.Setup(ctx, "password1")

	// Idle: used every 6 days, it stays alive...
	for i := 0; i < 4; i++ {
		c.Add(6 * 24 * time.Hour)
		if !s.Authenticate(ctx, tok) {
			t.Fatalf("session expired after %d sliding uses", i+1)
		}
	}
	// ...until the absolute limit (30 days) passes.
	c.Add(6*24*time.Hour + time.Second) // idle 6 days, age 30 days + 1 s
	if s.Authenticate(ctx, tok) {
		t.Fatal("session outlived the absolute limit")
	}

	tok2, _ := s.Login(ctx, "k", "password1")
	c.Add(7*24*time.Hour + time.Second)
	if s.Valid(tok2) || s.Authenticate(ctx, tok2) {
		t.Fatal("idle session should have expired")
	}
	// Expired sessions are not reloaded.
	s3 := newSvc(t, st, c)
	if s3.Valid(tok2) {
		t.Fatal("expired session reloaded")
	}
	if s.Valid("") || s.Valid("garbage") || s.Valid(strings.Repeat("A", 43)) {
		t.Fatal("bogus tokens accepted")
	}
}

func TestThrottle(t *testing.T) {
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := newSvc(t, newMem(), c)
	if _, err := s.Setup(ctx, "password1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		c.Add(10 * time.Second)
		if _, err := s.Login(ctx, "lan", "bad"); !errors.Is(err, ErrWrongPassword) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	_, err := s.Login(ctx, "lan", "password1")
	var te *ThrottledError
	if !errors.As(err, &te) {
		t.Fatalf("6th attempt should be throttled even with the right password, got %v", err)
	}
	// First failure was at +10s; window 5 min; now +50s => wait 4m20s.
	if te.RetryAfter != 4*time.Minute+20*time.Second {
		t.Fatalf("RetryAfter = %v", te.RetryAfter)
	}
	// Another client is unaffected.
	if _, err := s.Login(ctx, "loopback", "password1"); err != nil {
		t.Fatalf("other client blocked: %v", err)
	}
	// The lock-out ends by itself.
	c.Add(te.RetryAfter)
	if _, err := s.Login(ctx, "lan", "password1"); err != nil {
		t.Fatalf("still blocked after the window: %v", err)
	}
	// Success cleared the counter.
	for i := 0; i < 4; i++ {
		s.Login(ctx, "lan", "bad")
	}
	if _, err := s.Login(ctx, "lan", "password1"); err != nil {
		t.Fatalf("4 failures should not block: %v", err)
	}
	// ChangePassword counts too.
	for i := 0; i < 5; i++ {
		s.ChangePassword(ctx, "x", "", "bad", "new password")
	}
	if err := s.ChangePassword(ctx, "x", "", "password1", "new password"); !errors.As(err, &te) {
		t.Fatalf("change password not throttled: %v", err)
	}
}

func TestParsePHCRejectsHostileParams(t *testing.T) {
	for _, enc := range []string{
		"", "$argon2i$v=19$m=1,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=99999999,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=1024,t=1000,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=1024,t=1,p=1$!!$a2V5",
	} {
		if _, err := parsePHC(enc); err == nil {
			t.Errorf("accepted %q", enc)
		}
	}
}
