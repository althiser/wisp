package auth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wisp/internal/store"
)

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	return openStore(t, filepath.Join(t.TempDir(), "state.db"))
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
	st := newStore(t)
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
	all, err := st.ListSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enc := all[SettingPassword]
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=1024,t=1,p=1$") || strings.Contains(enc, "correct horse") {
		t.Fatalf("stored hash looks wrong: %q", enc)
	}
	for k := range all {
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
	if err := s.Logout(ctx, tok2); err != nil {
		t.Fatal(err)
	}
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
	st := newStore(t)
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
	s := newSvc(t, newStore(t), c)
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

func TestSessionRevocationRollbackAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	st := openStore(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	c := &clock{t: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)}
	s := newSvc(t, st, c)
	keep, err := s.Setup(ctx, "password1")
	if err != nil {
		t.Fatal(err)
	}
	logout, err := s.Login(ctx, "k", "password1")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.Login(ctx, "k", "password1")
	if err != nil {
		t.Fatal(err)
	}

	// A persisted session absent from this Service's cache must also be revoked.
	uncached, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	uncachedKey := sessionPrefix + tokenHash(uncached)
	if err := st.SetSetting(ctx, uncachedKey, s.freshSession().encode()); err != nil {
		t.Fatal(err)
	}
	if !newSvc(t, st, c).Valid(uncached) {
		t.Fatal("persisted session was not loaded")
	}

	if _, err := raw.Exec(`CREATE TRIGGER prevent_session_delete BEFORE DELETE ON settings
		WHEN OLD.key GLOB 'auth.session.*'
		BEGIN SELECT RAISE(ABORT, 'session deletion failed'); END`); err != nil {
		t.Fatal(err)
	}
	oldHash, err := st.GetSetting(ctx, SettingPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Logout(ctx, logout); err == nil {
		t.Fatal("logout succeeded despite delete failure")
	}
	if err := s.RevokeAll(ctx); err == nil {
		t.Fatal("revoke all succeeded despite delete failure")
	}
	if err := s.ChangePassword(ctx, "k", keep, "password1", "password2"); err == nil {
		t.Fatal("password change succeeded despite delete failure")
	}
	if got, err := st.GetSetting(ctx, SettingPassword); err != nil || got != oldHash {
		t.Fatalf("failed password change did not roll back: %v", err)
	}
	restarted := newSvc(t, st, c)
	for _, token := range []string{keep, logout, other} {
		if !s.Valid(token) || !restarted.Valid(token) {
			t.Error("session lost after failed revocation")
		}
	}

	if _, err := raw.Exec(`DROP TRIGGER prevent_session_delete`); err != nil {
		t.Fatal(err)
	}
	if err := s.Logout(ctx, logout); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangePassword(ctx, "k", keep, "password1", "password2"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, path)
	restarted = newSvc(t, st, c)
	if !restarted.Valid(keep) || restarted.Valid(logout) || restarted.Valid(other) || restarted.Valid(uncached) {
		t.Fatal("unexpected sessions after reopening the database")
	}
	if _, err := restarted.Login(ctx, "k", "password1"); !errors.Is(err, ErrWrongPassword) {
		t.Fatalf("old password after restart: %v", err)
	}
	if _, err := restarted.Login(ctx, "k", "password2"); err != nil {
		t.Fatal(err)
	}
	if err := restarted.RevokeAll(ctx); err != nil {
		t.Fatal(err)
	}
	for key := range mustListSettings(t, st) {
		if strings.HasPrefix(key, sessionPrefix) {
			t.Fatal("session record remained after revoke all")
		}
	}
	if restarted.Valid(keep) || newSvc(t, st, c).Valid(keep) {
		t.Fatal("revoked session remained valid")
	}
}

func mustListSettings(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	all, err := st.ListSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

type pausedPasswordStore struct {
	*store.Store
	armed  atomic.Bool
	read   chan struct{}
	resume chan struct{}
}

func (st *pausedPasswordStore) GetSetting(ctx context.Context, key string) (string, error) {
	value, err := st.Store.GetSetting(ctx, key)
	if key == SettingPassword && st.armed.CompareAndSwap(true, false) {
		close(st.read)
		select {
		case <-st.resume:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return value, err
}

func TestConcurrentPasswordChangeRejectsStaleVerification(t *testing.T) {
	for _, action := range []string{"login", "password change"} {
		t.Run(action, func(t *testing.T) {
			st := &pausedPasswordStore{Store: newStore(t), read: make(chan struct{}), resume: make(chan struct{})}
			c := &clock{t: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)}
			s := newSvc(t, st, c)
			keep, err := s.Setup(ctx, "password1")
			if err != nil {
				t.Fatal(err)
			}
			testCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			st.armed.Store(true)
			done := make(chan error, 1)
			go func() {
				if action == "login" {
					_, err := s.Login(testCtx, "other client", "password1")
					done <- err
				} else {
					done <- s.ChangePassword(testCtx, "other client", keep, "password1", "password3")
				}
			}()
			select {
			case <-st.read:
			case <-testCtx.Done():
				t.Fatal(testCtx.Err())
			}
			if err := s.ChangePassword(testCtx, "k", keep, "password1", "password2"); err != nil {
				t.Fatal(err)
			}
			close(st.resume)
			if err := <-done; !errors.Is(err, ErrWrongPassword) {
				t.Fatalf("stale %s: %v", action, err)
			}
			if all := mustListSettings(t, st.Store); len(all) != 2 {
				t.Fatalf("expected just the password and kept session, got %d settings", len(all))
			}
			if _, err := s.Login(ctx, "k", "password2"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSessionTouchDoesNotRecreateDeletedRecord(t *testing.T) {
	st := newStore(t)
	c := &clock{t: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)}
	s := newSvc(t, st, c)
	token, err := s.Setup(ctx, "password1")
	if err != nil {
		t.Fatal(err)
	}
	// Another operation removed the persisted session before this cache
	// tried to refresh its idle expiry.
	if err := st.DeleteSetting(ctx, sessionPrefix+tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	c.Add(touchInterval)
	if s.Authenticate(ctx, token) || s.Valid(token) || newSvc(t, st, c).Valid(token) {
		t.Fatal("refresh revived a deleted session")
	}
}
