package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"nextserver/internal/secrets"
	"nextserver/internal/store"
)

// Connection states (docs/api.md section 12.1).
const (
	StateOff         = "off"
	StateSigningIn   = "signing_in"
	StateConnected   = "connected"
	StateNeedsSignIn = "needs_signin"
)

// How NextServer is connected.
const (
	MethodApp   = "app"   // GitHub App, device flow
	MethodToken = "token" // a pasted fine-grained personal access token
)

// Problem codes in Status.Error.
const (
	ProblemCodeExpired      = "code_expired"
	ProblemDeclined         = "declined"
	ProblemAppMisconfigured = "app_misconfigured"
	ProblemSignInFailed     = "signin_failed"
	ProblemNeedsSignIn      = "needs_signin"
	ProblemListFailed       = "list_failed"
	ProblemSSO              = "sso_required"
)

// Settings keys. The configuration holds no secret; the tokens are sealed.
const (
	settingConfig = "github"
	settingToken  = "github.token"
)

func tokenAAD() []byte { return []byte("nextserver/" + settingToken) }

// ErrNotConnected and ErrNeedsSignIn are returned by Token.
var (
	ErrNotConnected = errors.New("github: not connected")
	ErrNeedsSignIn  = errors.New("github: the sign-in must be renewed by the user")
)

// Error is a refusal the API reports (like package tunnel's).
type Error struct {
	Kind    string // KindInvalidInput, KindInvalidState, KindNotFound, KindGitHub
	Field   string
	Message string
	// URL is a link that helps (single sign-on), or "".
	URL string
}

func (e *Error) Error() string { return e.Kind + ": " + e.Message }

// Sentence is the plain sentence for users.
func (e *Error) Sentence() string { return e.Message }

// Error kinds.
const (
	KindInvalidInput = "invalid_input"
	KindInvalidState = "invalid_state"
	KindNotFoundErr  = "not_found"
	KindGitHub       = "github" // GitHub could not be reached or refused
)

func invalidState(msg string) *Error { return &Error{Kind: KindInvalidState, Message: msg} }

// Account is the signed-in GitHub account.
type Account struct {
	Login string
	Name  string
}

// SignIn is a device flow in progress.
type SignIn struct {
	UserCode        string
	VerificationURI string
	StartedAt       time.Time
	ExpiresAt       time.Time
	Interval        time.Duration
}

// Problem is a failure shown to the user.
type Problem struct {
	Code    string
	Message string
	URL     string // a link that helps (single sign-on), or ""
}

// Rate is the rate-limit state as the API shows it.
type Rate struct {
	Limited   bool
	ResetAt   time.Time
	Remaining int // -1 unknown
	Limit     int // -1 unknown
}

// Status is the connection as the API shows it. It never holds a token.
type Status struct {
	State          string
	Method         string
	Account        *Account
	ConnectedAt    time.Time
	SignIn         *SignIn
	Installations  []Installation
	Repos          int // -1 until listed
	ReposCheckedAt time.Time
	ReposLoading   bool
	InstallURL     string
	AppSlug        string
	Rate           Rate
	Error          *Problem
}

// Event is published on every change of the status.
type Event struct{ Status Status }

// Options configure a Manager.
type Options struct {
	Store   *store.Store
	Secrets *secrets.Box
	Logger  *slog.Logger
	// Client defaults to the official endpoints with the compiled-in client
	// ID.
	Client  *Client
	AppSlug string // default AppSlug
	// RefreshBefore renews an app token when less than this remains
	// (default 10 minutes). ReposMaxAge is how long the repository list is
	// reused (default 10 minutes).
	RefreshBefore time.Duration
	ReposMaxAge   time.Duration
	// ScaleInterval, if set, maps every device-flow wait (tests shorten
	// them). SlowDownStep is added on slow_down (default 5 s).
	ScaleInterval func(time.Duration) time.Duration
	SlowDownStep  time.Duration
	// PollFailures is how many transient device-flow failures in a row end
	// the sign-in (default 6).
	PollFailures int
	Now          func() time.Time
}

type config struct {
	Method      string    `json:"method,omitempty"`
	Login       string    `json:"login,omitempty"`
	Name        string    `json:"name,omitempty"`
	ConnectedAt time.Time `json:"connectedAt,omitzero"`
	NeedsSignIn bool      `json:"needsSignIn,omitempty"`
	Problem     string    `json:"problem,omitempty"`
}

// tokenRec is the sealed token row.
type tokenRec struct {
	Access           string    `json:"access"`
	Refresh          string    `json:"refresh,omitempty"`
	AccessExpiresAt  time.Time `json:"accessExpiresAt,omitzero"`
	RefreshExpiresAt time.Time `json:"refreshExpiresAt,omitzero"`
}

type signInRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	info   SignIn
	prev   string // state to return to on cancel
}

// Manager owns the GitHub connection. It is safe for concurrent use.
type Manager struct {
	o   Options
	c   *Client
	log *slog.Logger

	opMu sync.Mutex    // connect, token, disconnect
	sem  chan struct{} // the one token renewer
	rsem chan struct{} // the one repository loader

	mu        sync.Mutex
	cfg       config
	tok       *tokenRec
	unsaved   bool   // tok was renewed but not yet written
	rejected  string // access token GitHub refused (force a renewal)
	state     string
	problem   *Problem
	signin    *signInRun
	installs  []Installation
	repos     []Repo
	reposAt   time.Time
	loading   bool
	rateUntil time.Time
	subs      map[*sub]struct{}
	closed    bool
	bg        sync.WaitGroup
	bgCtx     context.Context
	bgCancel  context.CancelFunc
}

// New returns a Manager. Call Start and Close.
func New(o Options) (*Manager, error) {
	if o.Store == nil || o.Secrets == nil {
		return nil, errors.New("github: Store and Secrets are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Client == nil {
		o.Client = &Client{}
	}
	if o.AppSlug == "" {
		o.AppSlug = AppSlug
	}
	if o.RefreshBefore <= 0 {
		o.RefreshBefore = 10 * time.Minute
	}
	if o.ReposMaxAge <= 0 {
		o.ReposMaxAge = 10 * time.Minute
	}
	if o.ScaleInterval == nil {
		o.ScaleInterval = func(d time.Duration) time.Duration { return d }
	}
	if o.SlowDownStep <= 0 {
		o.SlowDownStep = 5 * time.Second
	}
	if o.PollFailures <= 0 {
		o.PollFailures = 6
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{o: o, c: o.Client, log: o.Logger, sem: make(chan struct{}, 1), rsem: make(chan struct{}, 1),
		state: StateOff, subs: map[*sub]struct{}{}, bgCtx: ctx, bgCancel: cancel}, nil
}

// Client returns the HTTP client (for the source fetcher's base URLs).
func (m *Manager) Client() *Client { return m.c }

// Start loads the saved connection and lists the repositories in the
// background.
func (m *Manager) Start(ctx context.Context) error {
	var c config
	if v, err := m.o.Store.GetSetting(ctx, settingConfig); err == nil {
		if err := json.Unmarshal([]byte(v), &c); err != nil {
			return fmt.Errorf("read the GitHub settings: %w", err)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if c.Method == "" {
		return nil
	}
	tok, err := m.loadToken(ctx)
	m.mu.Lock()
	m.cfg = c
	switch {
	case c.NeedsSignIn:
		m.state = StateNeedsSignIn
		m.problem = needsSignInProblem(c.Method, c.Problem)
	case err != nil || tok == nil:
		if err != nil {
			m.log.Warn("the saved GitHub sign-in can't be read; sign in again", "err", err)
		}
		m.state = StateNeedsSignIn
		m.problem = needsSignInProblem(c.Method, "")
	default:
		m.state, m.tok, m.loading = StateConnected, tok, true
	}
	connected := m.state == StateConnected
	m.mu.Unlock()
	if connected {
		m.goBackground(func(ctx context.Context) { m.loadRepos(ctx, false) })
	}
	return nil
}

// Close stops the device flow and background work.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	si := m.signin
	m.mu.Unlock()
	m.bgCancel()
	if si != nil {
		si.cancel()
		<-si.done
	}
	m.bg.Wait()
	m.mu.Lock()
	for s := range m.subs {
		close(s.ch)
		delete(m.subs, s)
	}
	m.mu.Unlock()
}

func (m *Manager) goBackground(fn func(ctx context.Context)) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.bg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.bg.Done()
		fn(m.bgCtx)
	}()
}

// ---- status and events ------------------------------------------------------

// Status returns the connection's state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() Status {
	s := Status{State: m.state, Method: m.cfg.Method, ConnectedAt: m.cfg.ConnectedAt, Repos: -1, ReposCheckedAt: m.reposAt,
		ReposLoading: m.loading, InstallURL: InstallURL(m.o.AppSlug), AppSlug: m.o.AppSlug, Installations: append([]Installation{}, m.installs...)}
	if m.state == StateOff || m.state == StateSigningIn && m.cfg.Method == "" {
		s.Method = ""
	}
	if m.cfg.Login != "" && s.Method != "" {
		s.Account = &Account{Login: m.cfg.Login, Name: m.cfg.Name}
	}
	if !m.reposAt.IsZero() {
		s.Repos = len(m.repos)
	}
	if m.signin != nil {
		si := m.signin.info
		s.SignIn = &si
	}
	if m.problem != nil {
		p := *m.problem
		s.Error = &p
	}
	r := m.c.Rate()
	s.Rate = Rate{Remaining: -1, Limit: -1}
	if !r.At.IsZero() {
		s.Rate.Remaining, s.Rate.Limit = r.Remaining, r.Limit
	}
	if m.o.Now().Before(m.rateUntil) {
		s.Rate.Limited, s.Rate.ResetAt = true, m.rateUntil
	}
	return s
}

type sub struct {
	ch      chan Event
	dropped bool
}

// Subscribe returns a channel of status events and a cancel function. A
// subscriber that falls behind is dropped: its channel closes and the
// cancel function reports true.
func (m *Manager) Subscribe(buffer int) (<-chan Event, func() (dropped bool)) {
	s := &sub{ch: make(chan Event, max(buffer, 16))}
	m.mu.Lock()
	if m.closed {
		close(s.ch)
	} else {
		m.subs[s] = struct{}{}
	}
	m.mu.Unlock()
	return s.ch, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.subs[s]; ok {
			delete(m.subs, s)
			close(s.ch)
		}
		return s.dropped
	}
}

// publishLocked sends the current status. m.mu held.
func (m *Manager) publishLocked() {
	st := m.statusLocked()
	for s := range m.subs {
		select {
		case s.ch <- Event{Status: st}:
		default:
			s.dropped = true
			delete(m.subs, s)
			close(s.ch)
		}
	}
}

func (m *Manager) publish() {
	m.mu.Lock()
	m.publishLocked()
	m.mu.Unlock()
}

// WatchState reports whether branches can be polled now, and why not.
func (m *Manager) WatchState() (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.state {
	case StateConnected:
	case StateNeedsSignIn:
		return false, "GitHub needs you to sign in again; automatic deploys are paused."
	default:
		return false, "GitHub is not connected; automatic deploys are paused."
	}
	if until := m.rateUntil; m.o.Now().Before(until) {
		return false, fmt.Sprintf("GitHub's request limit was reached; checking resumes at %s.", until.Local().Format("15:04"))
	}
	return true, ""
}

// ---- configuration and tokens -----------------------------------------------

func (m *Manager) saveConfig(ctx context.Context, c config) error {
	b, _ := json.Marshal(c)
	if err := m.o.Store.SetSetting(ctx, settingConfig, string(b)); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = c
	m.mu.Unlock()
	return nil
}

func (m *Manager) loadToken(ctx context.Context) (*tokenRec, error) {
	v, err := m.o.Store.GetSetting(ctx, settingToken)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ct, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, errors.New("the saved GitHub sign-in is damaged")
	}
	pt, err := m.o.Secrets.Open(ct, tokenAAD())
	if err != nil {
		return nil, errors.New("the saved GitHub sign-in can't be decrypted")
	}
	var t tokenRec
	if err := json.Unmarshal(pt, &t); err != nil || t.Access == "" {
		return nil, errors.New("the saved GitHub sign-in is damaged")
	}
	return &t, nil
}

// saveToken writes the whole pair in one row (atomic).
func (m *Manager) saveToken(ctx context.Context, t tokenRec) error {
	b, _ := json.Marshal(t)
	ct, err := m.o.Secrets.Seal(b, tokenAAD())
	if err != nil {
		return err
	}
	return m.o.Store.SetSetting(ctx, settingToken, base64.StdEncoding.EncodeToString(ct))
}

func (m *Manager) recFrom(t Token) tokenRec {
	now := m.o.Now()
	r := tokenRec{Access: t.Access, Refresh: t.Refresh}
	if t.ExpiresIn > 0 {
		r.AccessExpiresAt = now.Add(t.ExpiresIn).UTC()
	}
	if t.RefreshExpiresIn > 0 {
		r.RefreshExpiresAt = now.Add(t.RefreshExpiresIn).UTC()
	}
	return r
}

func needsSignInProblem(method, msg string) *Problem {
	if msg == "" {
		if method == MethodToken {
			msg = "GitHub no longer accepts the saved token; paste a new one."
		} else {
			msg = "The GitHub sign-in has expired; sign in again to resume automatic deploys."
		}
	}
	return &Problem{Code: ProblemNeedsSignIn, Message: msg}
}

// markNeedsSignIn forgets the unusable tokens and pauses everything until
// the user signs in again. It never retries by itself.
func (m *Manager) markNeedsSignIn(ctx context.Context, msg string) {
	m.mu.Lock()
	if m.state != StateConnected {
		m.mu.Unlock()
		return
	}
	c := m.cfg
	c.NeedsSignIn, c.Problem = true, msg
	m.state = StateNeedsSignIn
	m.problem = needsSignInProblem(c.Method, msg)
	m.tok, m.unsaved, m.rejected = nil, false, ""
	m.mu.Unlock()
	if err := m.saveConfig(ctx, c); err != nil {
		m.log.Warn("save the GitHub state", "err", err)
	}
	if err := m.o.Store.DeleteSetting(ctx, settingToken); err != nil && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("forget the GitHub sign-in", "err", err)
	}
	m.log.Warn("GitHub needs a new sign-in; automatic deploys are paused")
	m.publish()
}

// Token returns an access token, renewing an app token first when it
// expires within RefreshBefore or GitHub refused it. Renewal is
// single-flight; the renewed pair is written to the store before it is
// returned. It returns ErrNotConnected or ErrNeedsSignIn without any
// network call when there is nothing to renew.
func (m *Manager) Token(ctx context.Context) (string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		m.mu.Lock()
		switch m.state {
		case StateConnected:
		case StateNeedsSignIn:
			m.mu.Unlock()
			return "", ErrNeedsSignIn
		default:
			m.mu.Unlock()
			return "", ErrNotConnected
		}
		t := *m.tok
		if !m.needsWorkLocked() {
			m.mu.Unlock()
			return t.Access, nil
		}
		m.mu.Unlock()
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		tok, err := m.renew(ctx)
		<-m.sem
		if err != nil || tok != "" {
			return tok, err
		}
	}
	return "", errors.New("github: the token could not be renewed")
}

// needsWorkLocked reports whether the token must be renewed or written
// before use. m.mu held, m.tok set.
func (m *Manager) needsWorkLocked() bool {
	if m.unsaved {
		return true
	}
	t := m.tok
	if t.Refresh == "" {
		return false // a token that does not expire (personal access token)
	}
	if m.rejected != "" && m.rejected == t.Access {
		return true
	}
	return !t.AccessExpiresAt.IsZero() && !m.o.Now().Add(m.o.RefreshBefore).Before(t.AccessExpiresAt)
}

// renew runs with the renewal slot held. It returns the token to use, or
// "" to look again (the state changed meanwhile).
func (m *Manager) renew(ctx context.Context) (string, error) {
	m.mu.Lock()
	if m.state != StateConnected || m.tok == nil {
		m.mu.Unlock()
		return "", nil
	}
	if !m.needsWorkLocked() {
		// Someone else renewed while this caller waited.
		a := m.tok.Access
		m.mu.Unlock()
		return a, nil
	}
	if m.unsaved {
		t := *m.tok
		m.mu.Unlock()
		if err := m.saveToken(ctx, t); err != nil {
			return "", fmt.Errorf("save the renewed GitHub sign-in: %w", err)
		}
		m.mu.Lock()
		if m.tok != nil && m.tok.Access == t.Access {
			m.unsaved = false
		}
		m.mu.Unlock()
		return "", nil
	}
	old := *m.tok
	method := m.cfg.Method
	m.mu.Unlock()
	if method == MethodToken {
		m.markNeedsSignIn(ctx, "")
		return "", ErrNeedsSignIn
	}
	if !old.RefreshExpiresAt.IsZero() && m.o.Now().After(old.RefreshExpiresAt) {
		m.markNeedsSignIn(ctx, "")
		return "", ErrNeedsSignIn
	}
	nt, err := m.c.RefreshToken(ctx, old.Refresh)
	if err != nil {
		if RefusedRenewal(err) {
			m.markNeedsSignIn(ctx, "")
			return "", ErrNeedsSignIn
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Transient: the current token may still work for a while.
		m.mu.Lock()
		still := m.tok != nil && m.tok.Access == old.Access && m.rejected != old.Access &&
			(old.AccessExpiresAt.IsZero() || m.o.Now().Before(old.AccessExpiresAt))
		m.mu.Unlock()
		m.log.Warn("renewing the GitHub sign-in failed; trying again later", "err", err)
		if still {
			return old.Access, nil
		}
		return "", err
	}
	rec := m.recFrom(nt)
	if rec.Refresh == "" {
		rec.Refresh, rec.RefreshExpiresAt = old.Refresh, old.RefreshExpiresAt
	}
	// The old pair is revoked now: keep the new one even if writing fails,
	// and write it before it is used.
	m.mu.Lock()
	m.tok, m.unsaved, m.rejected = &rec, true, ""
	m.mu.Unlock()
	if err := m.saveToken(ctx, rec); err != nil {
		m.log.Warn("save the renewed GitHub sign-in; trying again before its next use", "err", err)
		return "", fmt.Errorf("save the renewed GitHub sign-in: %w", err)
	}
	m.mu.Lock()
	if m.tok != nil && m.tok.Access == rec.Access {
		m.unsaved = false
	}
	m.mu.Unlock()
	m.log.Info("GitHub sign-in renewed")
	return rec.Access, nil
}

// Rejected tells the manager GitHub answered 401 to a request made with
// token: the next Token call renews it (app) or the connection needs a new
// token (personal access token).
func (m *Manager) Rejected(token string) {
	m.mu.Lock()
	if m.state != StateConnected || m.tok == nil || m.tok.Access != token {
		m.mu.Unlock()
		return
	}
	if m.cfg.Method == MethodToken {
		m.mu.Unlock()
		m.markNeedsSignIn(context.Background(), "")
		return
	}
	m.rejected = token
	m.mu.Unlock()
}

// SourceToken is the source fetcher's token: "" when not connected (public
// repositories are then read anonymously).
func (m *Manager) SourceToken(ctx context.Context) (string, error) {
	t, err := m.Token(ctx)
	if errors.Is(err, ErrNotConnected) || errors.Is(err, ErrNeedsSignIn) {
		return "", nil
	}
	return t, err
}

// NotFoundHint is a sentence added when a repository is not found.
func (m *Manager) NotFoundHint() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.state {
	case StateConnected:
		return "If it is private, add it to NextServer's GitHub app on GitHub."
	case StateNeedsSignIn:
		return "Sign in to GitHub again in Settings."
	}
	return "Connect GitHub in Settings to use private repos."
}

// noteRate records a rate limit from err.
func (m *Manager) noteRate(err error) {
	if e, ok := AsAPIError(err); ok && e.Kind == KindRateLimited {
		m.mu.Lock()
		if e.ResetAt.After(m.rateUntil) {
			m.rateUntil = e.ResetAt
		}
		m.publishLocked()
		m.mu.Unlock()
	}
}

// withToken runs fn with the token; after a 401 it renews once and retries.
func (m *Manager) withToken(ctx context.Context, fn func(token string) error) error {
	for i := 0; i < 2; i++ {
		tok, err := m.Token(ctx)
		if err != nil {
			return err
		}
		err = fn(tok)
		if IsKind(err, KindUnauthorized) && i == 0 {
			m.Rejected(tok)
			continue
		}
		m.noteRate(err)
		return err
	}
	return nil
}

// ---- device flow ------------------------------------------------------------

// Connect starts the device flow (again, with a new code, while one is
// running). Valid when off, signing in or needing a new sign-in.
func (m *Manager) Connect(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	prev := m.state
	old := m.signin
	if prev == StateConnected {
		m.mu.Unlock()
		return Status{}, invalidState("GitHub is already connected; disconnect it first.")
	}
	if old != nil {
		prev = old.prev
	}
	m.mu.Unlock()
	if old != nil {
		old.cancel()
		<-old.done
	}
	dc, err := m.c.StartDevice(ctx)
	if err != nil {
		e, _ := AsAPIError(err)
		if e != nil && e.Kind == KindOAuth {
			return Status{}, &Error{Kind: KindGitHub, Message: "GitHub refused NextServer's app settings; this NextServer build can't connect to GitHub."}
		}
		msg := "GitHub could not be reached; check the server's internet connection."
		if e != nil {
			msg = e.Message
		}
		return Status{}, &Error{Kind: KindGitHub, Message: msg}
	}
	now := m.o.Now()
	runCtx, cancel := context.WithCancel(m.bgCtx)
	run := &signInRun{cancel: cancel, done: make(chan struct{}), prev: prev,
		info: SignIn{UserCode: dc.UserCode, VerificationURI: dc.VerificationURI, StartedAt: now.UTC(), ExpiresAt: now.Add(dc.ExpiresIn).UTC(), Interval: dc.Interval}}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return Status{}, invalidState("NextServer is stopping.")
	}
	m.signin, m.state, m.problem = run, StateSigningIn, nil
	m.publishLocked()
	st := m.statusLocked()
	m.mu.Unlock()
	m.log.Info("GitHub sign-in started")
	go m.pollDevice(runCtx, run, dc)
	return st, nil
}

// CancelSignIn ends the device flow in progress.
func (m *Manager) CancelSignIn(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	run := m.signin
	m.mu.Unlock()
	if run == nil {
		return m.Status(), nil
	}
	run.cancel()
	<-run.done
	return m.Status(), nil
}

// endSignIn ends run with a problem (nil: cancelled) and returns to the
// state before it.
func (m *Manager) endSignIn(run *signInRun, p *Problem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.signin != run {
		return
	}
	m.signin = nil
	m.state = run.prev
	if m.state == StateSigningIn || m.state == "" {
		m.state = StateOff
	}
	m.problem = p
	if p == nil && m.state == StateNeedsSignIn {
		m.problem = needsSignInProblem(m.cfg.Method, m.cfg.Problem)
	}
	m.publishLocked()
}

func (m *Manager) pollDevice(ctx context.Context, run *signInRun, dc DeviceCode) {
	defer close(run.done)
	interval := dc.Interval
	deadline := run.info.ExpiresAt
	failures := 0
	for {
		t := time.NewTimer(m.o.ScaleInterval(interval))
		select {
		case <-ctx.Done():
			t.Stop()
			m.endSignIn(run, nil)
			return
		case <-t.C:
		}
		if !m.o.Now().Before(deadline) {
			m.endSignIn(run, &Problem{Code: ProblemCodeExpired, Message: "The code expired before it was entered; start again for a new code."})
			return
		}
		tok, err := m.c.PollDevice(ctx, dc.DeviceCode)
		if err == nil {
			if err := m.complete(ctx, run, tok); err != nil {
				if ctx.Err() != nil {
					m.endSignIn(run, nil)
					return
				}
				m.log.Warn("finish the GitHub sign-in", "err", err)
				m.endSignIn(run, &Problem{Code: ProblemSignInFailed, Message: "Signing in to GitHub did not finish; start again."})
			}
			return
		}
		if ctx.Err() != nil {
			m.endSignIn(run, nil)
			return
		}
		e, _ := AsAPIError(err)
		if e == nil || e.Kind != KindOAuth {
			failures++
			if failures >= m.o.PollFailures {
				m.endSignIn(run, &Problem{Code: ProblemSignInFailed, Message: "GitHub could not be reached during sign-in; check the internet connection and start again."})
				return
			}
			continue
		}
		failures = 0
		switch e.OAuthCode {
		case "authorization_pending":
		case "slow_down":
			next := interval + m.o.SlowDownStep
			if e.Interval > next {
				next = e.Interval
			}
			interval = next
		case "expired_token":
			m.endSignIn(run, &Problem{Code: ProblemCodeExpired, Message: "The code expired before it was entered; start again for a new code."})
			return
		case "access_denied":
			m.endSignIn(run, &Problem{Code: ProblemDeclined, Message: "You declined on GitHub. Start again to connect."})
			return
		case "device_flow_disabled", "incorrect_client_credentials", "unsupported_grant_type", "not_found":
			m.endSignIn(run, &Problem{Code: ProblemAppMisconfigured, Message: "GitHub refused NextServer's app settings; this NextServer build can't connect to GitHub."})
			return
		default:
			m.endSignIn(run, &Problem{Code: ProblemSignInFailed, Message: "GitHub refused the sign-in; start again."})
			return
		}
	}
}

// complete saves the approved sign-in and lists the repositories.
func (m *Manager) complete(ctx context.Context, run *signInRun, t Token) error {
	u, err := m.c.User(ctx, t.Access)
	if err != nil {
		return err
	}
	rec := m.recFrom(t)
	if err := m.saveToken(ctx, rec); err != nil {
		return err
	}
	c := config{Method: MethodApp, Login: u.Login, Name: u.Name, ConnectedAt: m.o.Now().UTC()}
	if err := m.saveConfig(ctx, c); err != nil {
		return err
	}
	m.mu.Lock()
	if m.signin == run {
		m.signin = nil
	}
	m.tok, m.unsaved, m.rejected = &rec, false, ""
	m.state, m.problem = StateConnected, nil
	m.installs, m.repos, m.reposAt = nil, nil, time.Time{}
	m.loading = true
	m.publishLocked()
	m.mu.Unlock()
	m.log.Info("GitHub connected", "method", MethodApp)
	m.goBackground(func(ctx context.Context) { m.loadRepos(ctx, true) })
	return nil
}

// ---- personal access token --------------------------------------------------

// ConnectToken checks a fine-grained personal access token (Contents: read,
// Metadata: read) and saves it. Valid when not connected.
func (m *Manager) ConnectToken(ctx context.Context, token string) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 400 || strings.ContainsAny(token, " \t\r\n") {
		return Status{}, &Error{Kind: KindInvalidInput, Field: "token", Message: "Paste the whole token."}
	}
	m.mu.Lock()
	state, run := m.state, m.signin
	m.mu.Unlock()
	if state == StateConnected {
		return Status{}, invalidState("GitHub is already connected; disconnect it first.")
	}
	u, err := m.c.User(ctx, token)
	if err != nil {
		return Status{}, tokenCheckError(err)
	}
	repos, err := m.c.UserRepos(ctx, token)
	if err != nil {
		if IsKind(err, KindForbidden) || IsKind(err, KindNotFound) {
			return Status{}, &Error{Kind: KindInvalidInput, Field: "token", Message: "This token can't list repositories; give it Metadata: read."}
		}
		return Status{}, tokenCheckError(err)
	}
	if run != nil {
		run.cancel()
		<-run.done
	}
	rec := tokenRec{Access: token}
	if err := m.saveToken(ctx, rec); err != nil {
		return Status{}, err
	}
	if err := m.saveConfig(ctx, config{Method: MethodToken, Login: u.Login, Name: u.Name, ConnectedAt: m.o.Now().UTC()}); err != nil {
		return Status{}, err
	}
	sortRepos(repos)
	m.mu.Lock()
	m.tok, m.unsaved, m.rejected = &rec, false, ""
	m.state, m.problem = StateConnected, nil
	m.installs, m.repos, m.reposAt = nil, repos, m.o.Now()
	m.publishLocked()
	st := m.statusLocked()
	m.mu.Unlock()
	m.log.Info("GitHub connected", "method", MethodToken)
	return st, nil
}

func tokenCheckError(err error) error {
	e, ok := AsAPIError(err)
	if !ok {
		return err
	}
	switch e.Kind {
	case KindUnauthorized:
		return &Error{Kind: KindInvalidInput, Field: "token", Message: "GitHub does not accept this token."}
	case KindForbidden:
		return &Error{Kind: KindInvalidInput, Field: "token", Message: "This token is not allowed to read your account."}
	}
	return &Error{Kind: KindGitHub, Message: e.Message}
}

// ---- disconnect -------------------------------------------------------------

// Disconnect forgets the tokens and everything listed. GitHub keeps the
// app's authorisation and installations until the user removes them there.
func (m *Manager) Disconnect(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	run := m.signin
	if m.state == StateOff && run == nil {
		m.mu.Unlock()
		return Status{}, invalidState("GitHub is not connected.")
	}
	m.mu.Unlock()
	if run != nil {
		run.cancel()
		<-run.done
	}
	// Wait for a renewal in flight, so it can't write a token back.
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return Status{}, ctx.Err()
	}
	defer func() { <-m.sem }()
	if err := m.o.Store.DeleteSetting(ctx, settingToken); err != nil && !errors.Is(err, store.ErrNotFound) {
		return Status{}, err
	}
	if err := m.o.Store.DeleteSetting(ctx, settingConfig); err != nil && !errors.Is(err, store.ErrNotFound) {
		return Status{}, err
	}
	m.mu.Lock()
	m.cfg, m.tok, m.unsaved, m.rejected = config{}, nil, false, ""
	m.state, m.problem = StateOff, nil
	m.installs, m.repos, m.reposAt = nil, nil, time.Time{}
	m.publishLocked()
	st := m.statusLocked()
	m.mu.Unlock()
	m.log.Info("GitHub disconnected")
	return st, nil
}

// ---- repositories and branches ----------------------------------------------

func sortRepos(rs []Repo) {
	sort.Slice(rs, func(i, j int) bool { return strings.ToLower(rs[i].FullName()) < strings.ToLower(rs[j].FullName()) })
}

// RefreshRepos lists the installations and repositories again.
func (m *Manager) RefreshRepos(ctx context.Context) (Status, error) {
	m.mu.Lock()
	state := m.state
	m.mu.Unlock()
	if state != StateConnected {
		return Status{}, invalidState("GitHub is not connected.")
	}
	if err := m.loadRepos(ctx, true); err != nil {
		return Status{}, repoErr(err)
	}
	return m.Status(), nil
}

func repoErr(err error) error {
	if errors.Is(err, ErrNeedsSignIn) {
		return invalidState("GitHub needs you to sign in again.")
	}
	if errors.Is(err, ErrNotConnected) {
		return invalidState("GitHub is not connected.")
	}
	if e, ok := AsAPIError(err); ok {
		return &Error{Kind: KindGitHub, Message: e.Message, URL: e.SSOURL}
	}
	return err
}

// Repos returns the readable repositories, listing them first when the
// list is missing or older than ReposMaxAge.
func (m *Manager) Repos(ctx context.Context) ([]Repo, error) {
	m.mu.Lock()
	state := m.state
	fresh := !m.reposAt.IsZero() && m.o.Now().Sub(m.reposAt) < m.o.ReposMaxAge
	repos := append([]Repo{}, m.repos...)
	m.mu.Unlock()
	if state != StateConnected {
		return nil, invalidState("GitHub is not connected.")
	}
	if fresh {
		return repos, nil
	}
	if err := m.loadRepos(ctx, false); err != nil {
		m.mu.Lock()
		have := !m.reposAt.IsZero()
		repos = append([]Repo{}, m.repos...)
		m.mu.Unlock()
		if have {
			return repos, nil // an older list beats none
		}
		return nil, repoErr(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Repo{}, m.repos...), nil
}

// loadRepos lists installations and repositories (one loader at a time;
// force reloads even a fresh list).
func (m *Manager) loadRepos(ctx context.Context, force bool) error {
	select {
	case m.rsem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.rsem }()
	m.mu.Lock()
	if !force && !m.reposAt.IsZero() && m.o.Now().Sub(m.reposAt) < m.o.ReposMaxAge {
		m.mu.Unlock()
		return nil
	}
	method := m.cfg.Method
	m.loading = true
	m.publishLocked()
	m.mu.Unlock()
	var installs []Installation
	var repos []Repo
	err := m.withToken(ctx, func(tok string) error {
		installs, repos = nil, nil
		if method == MethodToken {
			r, err := m.c.UserRepos(ctx, tok)
			repos = r
			return err
		}
		ins, err := m.c.Installations(ctx, tok)
		if err != nil {
			return err
		}
		installs = ins
		seen := map[string]bool{}
		for _, in := range ins {
			if in.Suspended {
				continue
			}
			rs, err := m.c.InstallationRepos(ctx, tok, in.ID)
			if err != nil {
				return err
			}
			for _, r := range rs {
				if !seen[strings.ToLower(r.FullName())] {
					seen[strings.ToLower(r.FullName())] = true
					repos = append(repos, r)
				}
			}
		}
		return nil
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loading = false
	if err != nil {
		if m.state == StateConnected {
			if e, ok := AsAPIError(err); ok && e.Kind != KindRateLimited {
				code := ProblemListFailed
				if e.Kind == KindSSO {
					code = ProblemSSO
				}
				m.problem = &Problem{Code: code, Message: e.Message, URL: e.SSOURL}
			}
		}
		m.publishLocked()
		return err
	}
	if m.state != StateConnected || m.cfg.Method != method {
		return nil // disconnected meanwhile
	}
	sortRepos(repos)
	if installs == nil {
		installs = []Installation{}
	}
	m.installs, m.repos, m.reposAt = installs, repos, m.o.Now()
	if m.problem != nil && (m.problem.Code == ProblemListFailed || m.problem.Code == ProblemSSO) {
		m.problem = nil
	}
	m.publishLocked()
	return nil
}

// Branches returns a repository's default branch and its branch names.
// Not connected, it reads a public repository anonymously.
func (m *Manager) Branches(ctx context.Context, owner, repo string) (string, []string, error) {
	var def string
	var names []string
	call := func(tok string) error {
		r, err := m.c.GetRepo(ctx, tok, owner, repo)
		if err != nil {
			return err
		}
		bs, err := m.c.Branches(ctx, tok, owner, repo)
		if err != nil {
			return err
		}
		def, names = r.DefaultBranch, bs
		return nil
	}
	m.mu.Lock()
	connected := m.state == StateConnected
	m.mu.Unlock()
	var err error
	if connected {
		err = m.withToken(ctx, call)
	} else {
		err = call("")
		m.noteRate(err)
	}
	if err != nil {
		if IsKind(err, KindNotFound) {
			return "", nil, &Error{Kind: KindNotFoundErr, Message: "This repo does not exist, or NextServer may not read it."}
		}
		return "", nil, repoErr(err)
	}
	sort.SliceStable(names, func(i, j int) bool {
		if (names[i] == def) != (names[j] == def) {
			return names[i] == def
		}
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	return def, names, nil
}

// BranchHead probes a branch for auto-deploy (see Client.BranchHead). It
// needs a connection; after a 401 it renews the token once and retries.
func (m *Manager) BranchHead(ctx context.Context, owner, repo, branch, etag string) (Head, error) {
	var h Head
	err := m.withToken(ctx, func(tok string) error {
		var err error
		h, err = m.c.BranchHead(ctx, tok, owner, repo, branch, etag)
		return err
	})
	return h, err
}

// ExportToken returns the personal access token when NextServer is
// connected with one (secrets export); ok is false otherwise, including
// for an app sign-in, whose tokens change at every renewal and would break
// on one PC or the other. Never log it.
func (m *Manager) ExportToken() (token string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state != StateConnected || m.cfg.Method != MethodToken || m.tok == nil {
		return "", false
	}
	return m.tok.Access, true
}
