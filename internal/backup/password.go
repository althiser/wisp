package backup

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/argon2"

	"nextserver/internal/secrets"
	"nextserver/internal/store"
)

// The backup password seals the settings part of every backup (package
// secrets' export format: argon2id, AES-256-GCM). It is set once, kept
// sealed with the secrets box like every other secret, and used unattended
// by scheduled backups. It is never returned, logged or written into a
// backup.
//
// Each backup records a key identifier instead: a salt and
// argon2id(password, salt) truncated to 16 bytes. The salt is made when the
// password is set, so every backup made with it carries the same pair and
// "made with the password set now" is a string compare. A file from
// another PC (another salt) is checked by deriving once more with its salt.

const passwordKey = "backups.password"

var passwordAAD = []byte("backups/password")

type storedPassword struct {
	Sealed string    `json:"sealed"` // base64 of the sealed password
	Salt   string    `json:"salt"`   // hex, 16 bytes
	KeyID  string    `json:"keyId"`  // hex, keyID(password, salt)
	SetAt  time.Time `json:"setAt"`
}

// PasswordState is what the API shows about the backup password.
type PasswordState struct {
	Set   bool
	SetAt time.Time
}

// keyID is the salted fingerprint of a backup password.
func keyID(password string, salt []byte) string {
	return hex.EncodeToString(argon2.IDKey([]byte(password), salt, 2, 32*1024, 2, 16))
}

func (m *Manager) loadPassword(ctx context.Context) (storedPassword, bool, error) {
	v, err := m.o.Store.GetSetting(ctx, passwordKey)
	if errors.Is(err, store.ErrNotFound) {
		return storedPassword{}, false, nil
	}
	if err != nil {
		return storedPassword{}, false, err
	}
	var sp storedPassword
	if err := json.Unmarshal([]byte(v), &sp); err != nil {
		return storedPassword{}, false, fmt.Errorf("read the backup password: %w", err)
	}
	return sp, true, nil
}

// Password reports whether a backup password is set.
func (m *Manager) Password(ctx context.Context) (PasswordState, error) {
	sp, ok, err := m.loadPassword(ctx)
	if err != nil || !ok {
		return PasswordState{}, err
	}
	return PasswordState{Set: true, SetAt: sp.SetAt}, nil
}

// SetPassword sets (or replaces) the backup password. New backups use it;
// earlier backups keep needing the password they were made with.
func (m *Manager) SetPassword(ctx context.Context, password string) (PasswordState, error) {
	if err := secrets.CheckPassphrase(password); err != nil {
		return PasswordState{}, invalidInput(map[string]string{"password": fmt.Sprintf("Use at least %d characters.", secrets.MinPassphraseLength)})
	}
	if len(password) > 1024 {
		return PasswordState{}, invalidInput(map[string]string{"password": "Use a password of at most 1024 characters."})
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return PasswordState{}, err
	}
	sealed, err := m.o.Secrets.Seal([]byte(password), passwordAAD)
	if err != nil {
		return PasswordState{}, err
	}
	sp := storedPassword{Sealed: base64.StdEncoding.EncodeToString(sealed), Salt: hex.EncodeToString(salt), KeyID: keyID(password, salt), SetAt: m.now().UTC()}
	b, _ := json.Marshal(sp)
	if err := m.o.Store.SetSetting(ctx, passwordKey, string(b)); err != nil {
		return PasswordState{}, err
	}
	m.keyMu.Lock()
	m.keyCache = map[string]string{}
	m.keyMu.Unlock()
	m.log.Info("backup password set")
	m.publishAll(ctx)
	return PasswordState{Set: true, SetAt: sp.SetAt}, nil
}

// password opens the stored password ("" and false when none is set).
// Never log it.
func (m *Manager) password(ctx context.Context) (string, storedPassword, bool, error) {
	sp, ok, err := m.loadPassword(ctx)
	if err != nil || !ok {
		return "", sp, false, err
	}
	ct, err := base64.StdEncoding.DecodeString(sp.Sealed)
	if err != nil {
		return "", sp, false, fmt.Errorf("read the backup password: %w", err)
	}
	pt, err := m.o.Secrets.Open(ct, passwordAAD)
	if err != nil {
		return "", sp, false, fmt.Errorf("read the backup password: %w", err)
	}
	return string(pt), sp, true, nil
}

// storedMatches reports whether the password set now is the one a backup
// with this key identifier was made with (false when none is set).
func (m *Manager) storedMatches(ctx context.Context, salt, id string) (bool, error) {
	if salt == "" || id == "" {
		return false, nil
	}
	pw, sp, ok, err := m.password(ctx)
	if err != nil || !ok {
		return false, err
	}
	if salt == sp.Salt {
		return id == sp.KeyID, nil
	}
	m.keyMu.Lock()
	got, cached := m.keyCache[salt]
	m.keyMu.Unlock()
	if !cached {
		raw, err := hex.DecodeString(salt)
		if err != nil || len(raw) != 16 {
			return false, nil
		}
		got = keyID(pw, raw)
		m.keyMu.Lock()
		if m.keyCache == nil {
			m.keyCache = map[string]string{}
		}
		m.keyCache[salt] = got
		m.keyMu.Unlock()
	}
	return got == id, nil
}
