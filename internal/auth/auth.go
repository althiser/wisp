package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"wisp/internal/store"
)

// SettingPassword is the store setting that holds the password hash.
const SettingPassword = store.AuthPasswordKey

// sessionPrefix prefixes the store settings that persist sessions.
const sessionPrefix = store.AuthSessionPrefix

// Password length limits, counted in characters (runes).
const (
	MinPasswordLen = 8
	MaxPasswordLen = 256
)

var (
	// ErrSetupDone: Setup was called but a password already exists.
	ErrSetupDone = errors.New("auth: a password is already set")
	// ErrSetupRequired: Login or ChangePassword before any password exists.
	ErrSetupRequired = errors.New("auth: no password is set yet")
	// ErrWrongPassword: the password does not match.
	ErrWrongPassword = errors.New("auth: wrong password")
	// ErrInvalidPassword: a new password fails [ValidatePassword].
	ErrInvalidPassword = errors.New("auth: invalid password")
	// ErrSessionEnded: the caller's session ended before its password change.
	ErrSessionEnded = errors.New("auth: session ended")
)

// ThrottledError is returned while a client is blocked after too many wrong
// passwords. RetryAfter is how long until the next attempt is allowed.
type ThrottledError struct{ RetryAfter time.Duration }

func (e *ThrottledError) Error() string {
	return "auth: too many wrong passwords; retry in " + e.RetryAfter.Round(time.Second).String()
}

// SettingsStore is the subset of [store.Store] the service needs. Writers
// must preserve the atomicity and error behavior of the corresponding store
// methods.
type SettingsStore interface {
	GetSetting(ctx context.Context, key string) (string, error)
	UpdateSetting(ctx context.Context, key, value string) error
	DeleteSetting(ctx context.Context, key string) error
	ListSettings(ctx context.Context) (map[string]string, error)
	SetupAuth(ctx context.Context, password, sessionKey, sessionValue string) error
	CreateAuthSession(ctx context.Context, password, key, value, replaceKey string) error
	ChangeAuthPassword(ctx context.Context, current, next, keepKey string) error
	DeleteAuthSessions(ctx context.Context) error
}

// Options tune the service. Zero values take the documented defaults.
type Options struct {
	IdleTimeout     time.Duration // default 7 days
	AbsoluteTimeout time.Duration // default 30 days
	MaxFailures     int           // default 5
	FailureWindow   time.Duration // default 5 minutes
	Logger          *slog.Logger
	Now             func() time.Time

	// Argon2id cost. Tests lower it; production keeps the defaults
	// (64 MiB, 3 passes, 2 lanes).
	HashMemoryKiB uint32
	HashTime      uint32
	HashThreads   uint8
}

func (o *Options) defaults() {
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 7 * 24 * time.Hour
	}
	if o.AbsoluteTimeout <= 0 {
		o.AbsoluteTimeout = 30 * 24 * time.Hour
	}
	if o.MaxFailures <= 0 {
		o.MaxFailures = 5
	}
	if o.FailureWindow <= 0 {
		o.FailureWindow = 5 * time.Minute
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.HashMemoryKiB == 0 {
		o.HashMemoryKiB = 64 * 1024
	}
	if o.HashTime == 0 {
		o.HashTime = 3
	}
	if o.HashThreads == 0 {
		o.HashThreads = 2
	}
}

// touchInterval bounds how often a session's last use is written to disk.
const touchInterval = time.Minute

type session struct {
	created   time.Time
	lastSeen  time.Time
	persisted time.Time // lastSeen value last written to the store
}

type persistedSession struct {
	Created  int64 `json:"c"`
	LastSeen int64 `json:"s"`
}

// Service implements authentication. It is safe for concurrent use.
type Service struct {
	st   SettingsStore
	opts Options
	log  *slog.Logger

	// hashSem limits concurrent argon2 computations.
	hashSem chan struct{}

	// mu orders session mutations through their storage writes and guards
	// the in-memory session and throttle tables.
	mu       sync.Mutex
	sessions map[string]*session // key: hex SHA-256 of the token
	failures map[string][]time.Time
}

// New loads persisted sessions (dropping expired ones) and returns the
// service.
func New(ctx context.Context, st SettingsStore, opts Options) (*Service, error) {
	opts.defaults()
	s := &Service{
		st:       st,
		opts:     opts,
		log:      opts.Logger,
		hashSem:  make(chan struct{}, 2),
		sessions: map[string]*session{},
		failures: map[string][]time.Time{},
	}
	all, err := st.ListSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("auth: load sessions: %w", err)
	}
	now := opts.Now()
	for k, v := range all {
		h, ok := strings.CutPrefix(k, sessionPrefix)
		if !ok {
			continue
		}
		var p persistedSession
		if json.Unmarshal([]byte(v), &p) != nil || len(h) != 64 {
			s.cleanupSession(ctx, k)
			continue
		}
		ss := &session{created: time.UnixMilli(p.Created), lastSeen: time.UnixMilli(p.LastSeen)}
		ss.persisted = ss.lastSeen
		if s.expired(ss, now) {
			s.cleanupSession(ctx, k)
			continue
		}
		s.sessions[h] = ss
	}
	return s, nil
}

// PasswordError is returned by [ValidatePassword]. Message is one plain
// sentence for the user; errors.Is(err, ErrInvalidPassword) is true.
type PasswordError struct{ Message string }

func (e *PasswordError) Error() string        { return "auth: invalid password: " + e.Message }
func (e *PasswordError) Is(target error) bool { return target == ErrInvalidPassword }

// ValidatePassword checks a new password's length.
func ValidatePassword(pw string) error {
	if !utf8.ValidString(pw) || strings.ContainsRune(pw, 0) {
		return &PasswordError{"Use only ordinary text characters."}
	}
	n := utf8.RuneCountInString(pw)
	if n < MinPasswordLen {
		return &PasswordError{fmt.Sprintf("Use at least %d characters.", MinPasswordLen)}
	}
	if n > MaxPasswordLen {
		return &PasswordError{fmt.Sprintf("Use at most %d characters.", MaxPasswordLen)}
	}
	return nil
}

// SetupRequired reports whether no admin password exists yet.
func (s *Service) SetupRequired(ctx context.Context) (bool, error) {
	_, err := s.st.GetSetting(ctx, SettingPassword)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// Setup sets the first password and returns a new session token. It fails
// with [ErrSetupDone] once a password exists.
func (s *Service) Setup(ctx context.Context, password string) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	required, err := s.SetupRequired(ctx)
	if err != nil {
		return "", err
	}
	if !required {
		return "", ErrSetupDone
	}
	enc, err := s.hash(ctx, password)
	if err != nil {
		return "", err
	}
	token, err := newToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ss := tokenHash(token), s.freshSession()
	err = s.st.SetupAuth(ctx, enc, sessionPrefix+h, ss.encode())
	if errors.Is(err, store.ErrConflict) {
		return "", ErrSetupDone
	}
	if err != nil {
		return "", err
	}
	clear(s.sessions)
	s.sessions[h] = ss
	s.log.Info("admin password set (first run)")
	return token, nil
}

// Login checks the password for clientKey (the remote IP) and returns a new
// session token. Errors: [ErrSetupRequired], [ErrWrongPassword],
// *[ThrottledError].
func (s *Service) Login(ctx context.Context, clientKey, password string) (string, error) {
	return s.LoginReplacing(ctx, clientKey, password, "")
}

// LoginReplacing signs in and revokes the previous session, if any, in the
// same write that creates the new session.
func (s *Service) LoginReplacing(ctx context.Context, clientKey, password, previousToken string) (string, error) {
	enc, err := s.checkPassword(ctx, clientKey, password)
	if err != nil {
		return "", err
	}
	token, err := newToken()
	if err != nil {
		return "", err
	}
	previousHash, replace := s.lookup(previousToken)
	previousKey := ""
	if replace {
		previousKey = sessionPrefix + previousHash
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	h, ss := tokenHash(token), s.freshSession()
	err = s.st.CreateAuthSession(ctx, enc, sessionPrefix+h, ss.encode(), previousKey)
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrWrongPassword
	}
	if err != nil {
		return "", err
	}
	delete(s.sessions, previousHash)
	s.sessions[h] = ss
	s.pruneLocked(ss.created)
	return token, nil
}

// ChangePassword verifies current (throttled like Login), sets next and
// deletes every session except keepToken (which must still be live if present).
func (s *Service) ChangePassword(ctx context.Context, clientKey, keepToken, current, next string) error {
	// Validating the new value reveals nothing about the old one, so it is
	// reported before (and without) checking current.
	if err := ValidatePassword(next); err != nil {
		return err
	}
	enc, err := s.checkPassword(ctx, clientKey, current)
	if err != nil {
		return err
	}
	newHash, err := s.hash(ctx, next)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := ""
	keepKey := ""
	if keepToken != "" {
		h, ok := s.lookup(keepToken)
		ss := s.sessions[h]
		if !ok || ss == nil || s.expired(ss, s.opts.Now()) {
			return ErrSessionEnded
		}
		keep = h
		keepKey = sessionPrefix + keep
	}
	err = s.st.ChangeAuthPassword(ctx, enc, newHash, keepKey)
	if errors.Is(err, store.ErrNotFound) {
		return ErrWrongPassword
	}
	if err != nil {
		return err
	}
	for h := range s.sessions {
		if h != keep {
			delete(s.sessions, h)
		}
	}
	s.log.Info("admin password changed; other sessions ended")
	return nil
}

// RevokeAll deletes every session.
func (s *Service) RevokeAll(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.st.DeleteAuthSessions(ctx); err != nil {
		return err
	}
	clear(s.sessions)
	return nil
}

// Authenticate reports whether token names a live session and, if so,
// records the use (sliding the idle expiry).
func (s *Service) Authenticate(ctx context.Context, token string) bool {
	h, ok := s.lookup(token)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[h]
	if !ok {
		return false
	}
	now := s.opts.Now()
	if s.expired(ss, now) {
		delete(s.sessions, h)
		s.cleanupSession(ctx, sessionPrefix+h)
		return false
	}
	ss.lastSeen = now
	if now.Sub(ss.persisted) >= touchInterval {
		err := s.st.UpdateSetting(ctx, sessionPrefix+h, ss.encode())
		switch {
		case errors.Is(err, store.ErrNotFound):
			delete(s.sessions, h)
			return false
		case err != nil:
			s.log.Warn("persist session", "err", err)
		default:
			ss.persisted = now
		}
	}
	return true
}

// Valid reports whether token names a live session without recording a use.
// Long-lived streams poll it.
func (s *Service) Valid(token string) bool {
	h, ok := s.lookup(token)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[h]
	return ok && !s.expired(ss, s.opts.Now())
}

// Logout deletes the session named by token, if any.
func (s *Service) Logout(ctx context.Context, token string) error {
	h, ok := s.lookup(token)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.st.DeleteSetting(ctx, sessionPrefix+h); err != nil {
		return err
	}
	delete(s.sessions, h)
	return nil
}

func (s *Service) expired(ss *session, now time.Time) bool {
	return now.Sub(ss.lastSeen) >= s.opts.IdleTimeout || now.Sub(ss.created) >= s.opts.AbsoluteTimeout
}

// lookup validates a token's shape and returns its hash.
func (s *Service) lookup(token string) (string, bool) {
	if len(token) != base64.RawURLEncoding.EncodedLen(32) {
		return "", false
	}
	if _, err := base64.RawURLEncoding.DecodeString(token); err != nil {
		return "", false
	}
	return tokenHash(token), true
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *Service) freshSession() *session {
	now := s.opts.Now()
	return &session{created: now, lastSeen: now, persisted: now}
}

// pruneLocked forgets expired sessions in memory; their store records are
// removed lazily (here, asynchronously, best effort).
func (s *Service) pruneLocked(now time.Time) {
	var gone []string
	for h, ss := range s.sessions {
		if s.expired(ss, now) {
			delete(s.sessions, h)
			gone = append(gone, h)
		}
	}
	if len(gone) > 0 {
		go func() {
			for _, h := range gone {
				s.cleanupSession(context.Background(), sessionPrefix+h)
			}
		}()
	}
}

// cleanupSession removes a record the service has already rejected.
func (s *Service) cleanupSession(ctx context.Context, key string) {
	if err := s.st.DeleteSetting(ctx, key); err != nil {
		s.log.Warn("clean up invalid session record", "err", err)
	}
}

func (ss *session) encode() string {
	b, err := json.Marshal(persistedSession{Created: ss.created.UnixMilli(), LastSeen: ss.lastSeen.UnixMilli()})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ---- password checking and throttling ------------------------------------

func (s *Service) checkPassword(ctx context.Context, clientKey, password string) (string, error) {
	if wait := s.blockedFor(clientKey); wait > 0 {
		return "", &ThrottledError{RetryAfter: wait}
	}
	enc, err := s.st.GetSetting(ctx, SettingPassword)
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrSetupRequired
	}
	if err != nil {
		return "", err
	}
	ok, err := s.verify(ctx, enc, password)
	if err != nil {
		return "", err
	}
	if !ok {
		s.recordFailure(clientKey)
		return "", ErrWrongPassword
	}
	s.mu.Lock()
	delete(s.failures, clientKey)
	s.mu.Unlock()
	return enc, nil
}

// recentLocked returns clientKey's failures still inside the window.
func (s *Service) recentLocked(clientKey string, now time.Time) []time.Time {
	f := s.failures[clientKey]
	i := 0
	for i < len(f) && now.Sub(f[i]) >= s.opts.FailureWindow {
		i++
	}
	f = f[i:]
	if len(f) == 0 {
		delete(s.failures, clientKey)
		return nil
	}
	s.failures[clientKey] = f
	return f
}

func (s *Service) blockedFor(clientKey string) time.Duration {
	now := s.opts.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.recentLocked(clientKey, now)
	if len(f) < s.opts.MaxFailures {
		return 0
	}
	// Blocked until enough failures age out to drop below the limit.
	oldest := f[len(f)-s.opts.MaxFailures]
	wait := oldest.Add(s.opts.FailureWindow).Sub(now)
	if wait < time.Second {
		wait = time.Second
	}
	return wait
}

// maxClients bounds the throttle table.
const maxClients = 10000

func (s *Service) recordFailure(clientKey string) {
	now := s.opts.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.failures[clientKey]; !ok && len(s.failures) >= maxClients {
		for k := range s.failures {
			s.recentLocked(k, now)
		}
		if len(s.failures) >= maxClients {
			// Still full of live entries: evict an arbitrary one rather than
			// grow without bound.
			for k := range s.failures {
				delete(s.failures, k)
				break
			}
		}
	}
	f := append(s.failures[clientKey], now)
	if len(f) > s.opts.MaxFailures {
		f = f[len(f)-s.opts.MaxFailures:]
	}
	s.failures[clientKey] = f
	s.log.Warn("wrong admin password", "client", clientKey, "recentFailures", len(f))
}

// ---- argon2id --------------------------------------------------------------

const (
	saltLen = 16
	keyLen  = 32
)

func (s *Service) acquire(ctx context.Context) error {
	select {
	case s.hashSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) release() { <-s.hashSem }

func (s *Service) hash(ctx context.Context, password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	if err := s.acquire(ctx); err != nil {
		return "", err
	}
	defer s.release()
	o := s.opts
	key := argon2.IDKey([]byte(password), salt, o.HashTime, o.HashMemoryKiB, o.HashThreads, keyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, o.HashMemoryKiB, o.HashTime, o.HashThreads, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

type phc struct {
	memory  uint32
	time    uint32
	threads uint8
	salt    []byte
	key     []byte
}

func parsePHC(enc string) (phc, error) {
	var p phc
	parts := strings.Split(enc, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, key
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return p, errors.New("auth: unsupported password hash format")
	}
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return p, errors.New("auth: malformed password hash parameters")
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 {
			return p, errors.New("auth: malformed password hash parameters")
		}
		switch k {
		case "m":
			p.memory = uint32(n)
		case "t":
			p.time = uint32(n)
		case "p":
			if n > 255 {
				return p, errors.New("auth: malformed password hash parameters")
			}
			p.threads = uint8(n)
		}
	}
	if p.memory == 0 || p.time == 0 || p.threads == 0 || p.memory > 4*1024*1024 || p.time > 100 {
		return p, errors.New("auth: malformed password hash parameters")
	}
	var err error
	if p.salt, err = base64.RawStdEncoding.DecodeString(parts[4]); err != nil || len(p.salt) < 8 {
		return p, errors.New("auth: malformed password hash salt")
	}
	if p.key, err = base64.RawStdEncoding.DecodeString(parts[5]); err != nil || len(p.key) < 16 || len(p.key) > 64 {
		return p, errors.New("auth: malformed password hash key")
	}
	return p, nil
}

func (s *Service) verify(ctx context.Context, enc, password string) (bool, error) {
	p, err := parsePHC(enc)
	if err != nil {
		return false, err
	}
	if err := s.acquire(ctx); err != nil {
		return false, err
	}
	defer s.release()
	got := argon2.IDKey([]byte(password), p.salt, p.time, p.memory, p.threads, uint32(len(p.key)))
	return subtle.ConstantTimeCompare(got, p.key) == 1, nil
}
