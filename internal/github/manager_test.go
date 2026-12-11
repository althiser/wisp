package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/github/githubtest"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
)

type rig struct {
	t   *testing.T
	gh  *githubtest.Server
	st  *store.Store
	box *secrets.Box
	m   *Manager
	log *syncBuf
	evs []Event
	emu sync.Mutex
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newRig(t *testing.T, mod func(*Options)) *rig {
	t.Helper()
	gh := githubtest.New()
	t.Cleanup(gh.Close)
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := secrets.NewBox(make([]byte, 32))
	r := &rig{t: t, gh: gh, st: st, box: box, log: &syncBuf{}}
	r.m = r.newManager(mod)
	return r
}

func (r *rig) newManager(mod func(*Options)) *Manager {
	o := Options{Store: r.st, Secrets: r.box, Logger: slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Client:        &Client{APIBase: r.gh.API.URL, WebBase: r.gh.Web.URL},
		ScaleInterval: func(d time.Duration) time.Duration { return d / 100 }, SlowDownStep: 5 * time.Second}
	if mod != nil {
		mod(&o)
	}
	m, err := New(o)
	if err != nil {
		r.t.Fatal(err)
	}
	ch, _ := m.Subscribe(10000)
	go func() {
		for ev := range ch {
			r.emu.Lock()
			r.evs = append(r.evs, ev)
			r.emu.Unlock()
		}
	}()
	if err := m.Start(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(m.Close)
	return m
}

func (r *rig) waitState(state string) Status {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if s := r.m.Status(); s.State == state && !s.ReposLoading {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("state %q not reached; status %+v", state, r.m.Status())
	return Status{}
}

// noSecrets fails if any issued token appears in the log, events or text.
func (r *rig) noSecrets(extra ...string) {
	r.t.Helper()
	r.emu.Lock()
	evJSON, _ := json.Marshal(r.evs)
	r.emu.Unlock()
	hay := r.log.String() + string(evJSON) + strings.Join(extra, "\n")
	for _, bad := range []string{"ghu_", "ghr_", "github_pat_", "dc_secret"} {
		if strings.Contains(hay, bad) {
			r.t.Fatalf("a secret (%s…) leaked into logs, events or errors", bad)
		}
	}
}

func (r *rig) connectApp() {
	r.t.Helper()
	r.gh.DeviceAnswers = []string{"ok"}
	if _, err := r.m.Connect(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	r.waitState(StateConnected)
}

func TestDeviceFlowStates(t *testing.T) {
	r := newRig(t, nil)
	r.gh.Installations[1] = "octo"
	r.gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"package.json": "{}"})
	r.gh.SlowDownInterval = 7
	r.gh.DeviceAnswers = []string{"authorization_pending", "slow_down", "authorization_pending", "ok"}
	st, err := r.m.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateSigningIn || st.SignIn == nil || st.SignIn.UserCode != "WDJB-MJHT" || st.SignIn.VerificationURI != "https://github.com/login/device" {
		t.Fatalf("sign-in status %+v", st)
	}
	if !st.SignIn.ExpiresAt.After(time.Now().Add(14 * time.Minute)) {
		t.Fatalf("expiry %v", st.SignIn.ExpiresAt)
	}
	st = r.waitState(StateConnected)
	if st.Account == nil || st.Account.Login != "octo" || st.Method != MethodApp || st.SignIn != nil {
		t.Fatalf("connected status %+v", st)
	}
	if st.Repos != 1 || len(st.Installations) != 1 {
		t.Fatalf("repos %d installations %v", st.Repos, st.Installations)
	}
	if r.gh.Polls != 4 {
		t.Fatalf("polls = %d, want 4", r.gh.Polls)
	}
	// The tokens are sealed in one row.
	v, err := r.st.GetSetting(context.Background(), settingToken)
	if err != nil || strings.Contains(v, "ghu_") {
		t.Fatalf("token row %q %v", v, err)
	}
	r.noSecrets()

	// Survives a restart.
	m2 := r.newManager(nil)
	if s := m2.Status(); s.State != StateConnected || s.Account.Login != "octo" {
		t.Fatalf("after restart %+v", s)
	}
}

func TestDeviceFlowSlowDownInterval(t *testing.T) {
	var waits []time.Duration
	var mu sync.Mutex
	r := newRig(t, func(o *Options) {
		o.ScaleInterval = func(d time.Duration) time.Duration {
			mu.Lock()
			waits = append(waits, d)
			mu.Unlock()
			return time.Millisecond
		}
	})
	r.gh.SlowDownInterval = 20
	r.gh.DeviceAnswers = []string{"slow_down", "slow_down", "ok"}
	r.m.Connect(context.Background())
	r.waitState(StateConnected)
	mu.Lock()
	defer mu.Unlock()
	// 1 s from the code; slow_down: max(1+5, 20) = 20; then max(20+5, 20) = 25.
	want := []time.Duration{time.Second, 20 * time.Second, 25 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
}

func TestDeviceFlowEndings(t *testing.T) {
	for _, tc := range []struct {
		answer, code string
	}{
		{"expired_token", ProblemCodeExpired},
		{"access_denied", ProblemDeclined},
		{"device_flow_disabled", ProblemAppMisconfigured},
		{"incorrect_device_code", ProblemSignInFailed},
	} {
		t.Run(tc.answer, func(t *testing.T) {
			r := newRig(t, nil)
			r.gh.DeviceAnswers = []string{"authorization_pending", tc.answer}
			r.m.Connect(context.Background())
			deadline := time.Now().Add(5 * time.Second)
			for r.m.Status().State != StateOff && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			st := r.m.Status()
			if st.State != StateOff || st.Error == nil || st.Error.Code != tc.code || st.SignIn != nil {
				t.Fatalf("status %+v error %+v", st, st.Error)
			}
			r.noSecrets()
		})
	}
}

func TestDeviceFlowLocalExpiryStartAgainAndCancel(t *testing.T) {
	now := time.Now()
	var nmu sync.Mutex
	r := newRig(t, func(o *Options) {
		o.Now = func() time.Time { nmu.Lock(); defer nmu.Unlock(); return now }
	})
	st, _ := r.m.Connect(context.Background())
	first := st.SignIn.StartedAt
	// Start again: a new run replaces the first.
	nmu.Lock()
	now = now.Add(time.Minute)
	nmu.Unlock()
	st, err := r.m.Connect(context.Background())
	if err != nil || st.State != StateSigningIn || !st.SignIn.StartedAt.After(first) {
		t.Fatalf("start again: %+v %v", st, err)
	}
	// Cancel returns to off without a problem.
	st, _ = r.m.CancelSignIn(context.Background())
	if st.State != StateOff || st.Error != nil {
		t.Fatalf("cancel: %+v", st)
	}
	// The code's own lifetime runs out locally.
	r.m.Connect(context.Background())
	nmu.Lock()
	now = now.Add(16 * time.Minute)
	nmu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for r.m.Status().State != StateOff && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if e := r.m.Status().Error; e == nil || e.Code != ProblemCodeExpired {
		t.Fatalf("local expiry: %+v", r.m.Status())
	}
}

func TestUnknownAppIsReported(t *testing.T) {
	r := newRig(t, nil)
	r.gh.DeviceCodeStatus = 404
	_, err := r.m.Connect(context.Background())
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindGitHub || !strings.Contains(e.Message, "app settings") {
		t.Fatalf("err %v", err)
	}
}

func TestRefreshSingleFlightAndAtomicSave(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AccessTTL = 120 // expires within RefreshBefore: every use renews
	r.connectApp()
	r.gh.AccessTTL = 28800
	r.gh.RefreshDelay = 150 * time.Millisecond
	base := r.gh.Refreshes
	oldRow, _ := r.st.GetSetting(context.Background(), settingToken)
	var wg sync.WaitGroup
	toks := make([]string, 12)
	errs := make([]error, 12)
	for i := range toks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			toks[i], errs[i] = r.m.Token(context.Background())
		}(i)
	}
	wg.Wait()
	if r.gh.Refreshes != base+1 {
		t.Fatalf("refreshes = %d, want exactly 1", r.gh.Refreshes)
	}
	for i := range toks {
		if errs[i] != nil || toks[i] != toks[0] || toks[0] == "" {
			t.Fatalf("caller %d got %q %v", i, toks[i], errs[i])
		}
	}
	// The new pair was written (one row) before anyone used it.
	saved, err := r.m.loadToken(context.Background())
	if err != nil || saved.Access != toks[0] || saved.Refresh == "" || !strings.HasPrefix(saved.Refresh, "ghr_") {
		t.Fatalf("saved %v %v", saved, err)
	}
	if row, _ := r.st.GetSetting(context.Background(), settingToken); row == oldRow {
		t.Fatal("the token row was not replaced")
	}
	// The renewed token works and no further renewal happens.
	if _, _, err := r.m.Branches(context.Background(), "octo", "nothing"); err == nil {
		t.Fatal("expected not found")
	}
	if r.gh.Refreshes != base+1 {
		t.Fatalf("refreshes = %d after use", r.gh.Refreshes)
	}
	r.noSecrets(fmt.Sprint(errs))
}

func TestRejectedTokenRenewsOnce(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"a": "b"})
	r.connectApp()
	tok, _ := r.m.Token(context.Background())
	r.gh.RevokeAccess(tok) // GitHub answers 401 now
	h, err := r.m.BranchHead(context.Background(), "octo", "shop", "main", "")
	if err != nil || h.SHA == "" {
		t.Fatalf("head %v %v", h, err)
	}
	if r.gh.Refreshes != 1 {
		t.Fatalf("refreshes = %d", r.gh.Refreshes)
	}
}

func TestRefusedRenewalNeedsSignIn(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AccessTTL = 60
	r.connectApp()
	r.gh.RefuseRefresh = true
	_, err := r.m.Token(context.Background())
	if !errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err %v", err)
	}
	st := r.m.Status()
	if st.State != StateNeedsSignIn || st.Error == nil || st.Error.Code != ProblemNeedsSignIn {
		t.Fatalf("status %+v", st)
	}
	if ok, why := r.m.WatchState(); ok || !strings.Contains(why, "sign in again") {
		t.Fatalf("watch %v %q", ok, why)
	}
	// Never loops: further calls make no request.
	n := r.gh.Refreshes
	for i := 0; i < 5; i++ {
		r.m.Token(context.Background())
		r.m.BranchHead(context.Background(), "o", "r", "main", "")
	}
	if r.gh.Refreshes != n {
		t.Fatalf("refreshes went from %d to %d", n, r.gh.Refreshes)
	}
	if _, err := r.st.GetSetting(context.Background(), settingToken); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the dead token was kept: %v", err)
	}
	// Persisted across a restart.
	if s := r.newManager(nil).Status(); s.State != StateNeedsSignIn {
		t.Fatalf("after restart %s", s.State)
	}
	// Signing in again works from needs_signin.
	r.gh.RefuseRefresh = false
	r.gh.DeviceAnswers = []string{"ok"}
	if _, err := r.m.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.waitState(StateConnected)
	r.noSecrets(err.Error())
}

func TestRepoAndBranchListingPaginates(t *testing.T) {
	r := newRig(t, nil)
	r.gh.PageSize = 2
	r.gh.Installations[1] = "octo"
	r.gh.Installations[2] = "acme"
	r.gh.Installations[3] = "empty"
	for i := 0; i < 5; i++ {
		r.gh.AddRepo("octo", fmt.Sprintf("r%d", i), "main", true, 1, map[string]string{"a": "b"})
	}
	r.gh.AddRepo("acme", "web", "trunk", true, 2, map[string]string{"a": "b"})
	for _, b := range []string{"a", "b", "c", "d"} {
		r.gh.Push("acme", "web", b, "x", map[string]string{"a": "b"})
	}
	r.connectApp()
	repos, err := r.m.Repos(context.Background())
	if err != nil || len(repos) != 6 {
		t.Fatalf("repos %d %v", len(repos), err)
	}
	if repos[0].FullName() != "acme/web" || repos[0].DefaultBranch != "trunk" {
		t.Fatalf("sorted: %v", repos[0])
	}
	if st := r.m.Status(); len(st.Installations) != 3 || st.Installations[2].Account != "empty" {
		t.Fatalf("installations %+v", st.Installations)
	}
	def, bs, err := r.m.Branches(context.Background(), "acme", "web")
	if err != nil || def != "trunk" || strings.Join(bs, ",") != "trunk,a,b,c,d" {
		t.Fatalf("branches %q %v %v", def, bs, err)
	}
	if r.gh.Count("GET", "/user/installations/1/repositories") != 3 {
		t.Fatalf("pages fetched: %d", r.gh.Count("GET", "/user/installations/1/repositories"))
	}
	// Refresh list picks up a new repository.
	r.gh.AddRepo("octo", "new", "main", true, 1, map[string]string{"a": "b"})
	st, err := r.m.RefreshRepos(context.Background())
	if err != nil || st.Repos != 7 {
		t.Fatalf("refresh %d %v", st.Repos, err)
	}
}

func TestNoInstallationShowsInstallLink(t *testing.T) {
	r := newRig(t, nil)
	r.connectApp()
	st := r.m.Status()
	if st.Repos != 0 || len(st.Installations) != 0 || st.InstallURL != "https://github.com/apps/windows-easy-next-server/installations/new" {
		t.Fatalf("status %+v", st)
	}
}

func TestBranchHeadETag(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"a": "b"})
	r.connectApp()
	ctx := context.Background()
	h, err := r.m.BranchHead(ctx, "octo", "shop", "main", "")
	if err != nil || h.NotModified || h.SHA != r.gh.Head("octo", "shop", "main").SHA || h.ETag == "" {
		t.Fatalf("first %+v %v", h, err)
	}
	before := r.gh.RateRemaining
	for i := 0; i < 5; i++ {
		h2, err := r.m.BranchHead(ctx, "octo", "shop", "main", h.ETag)
		if err != nil || !h2.NotModified {
			t.Fatalf("conditional %+v %v", h2, err)
		}
	}
	if r.gh.RateRemaining != before {
		t.Fatalf("304s cost %d requests", before-r.gh.RateRemaining)
	}
	if rl := r.m.Status().Rate; rl.Remaining != before || rl.Limited {
		t.Fatalf("rate %+v", rl)
	}
	c := r.gh.Push("octo", "shop", "main", "next", map[string]string{"a": "c"})
	h3, err := r.m.BranchHead(ctx, "octo", "shop", "main", h.ETag)
	if err != nil || h3.NotModified || h3.SHA != c.SHA {
		t.Fatalf("after push %+v %v", h3, err)
	}
}

func TestRateLimited(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"a": "b"})
	r.connectApp()
	r.gh.RateRemaining = 0
	r.gh.RateReset = time.Now().Add(20 * time.Minute)
	_, err := r.m.BranchHead(context.Background(), "octo", "shop", "main", "")
	e, ok := AsAPIError(err)
	if !ok || e.Kind != KindRateLimited || !strings.Contains(e.Message, "minutes") {
		t.Fatalf("err %v", err)
	}
	st := r.m.Status()
	if !st.Rate.Limited || st.Rate.ResetAt.Unix() != r.gh.RateReset.Unix() {
		t.Fatalf("rate %+v", st.Rate)
	}
	if ok, why := r.m.WatchState(); ok || !strings.Contains(why, "limit") {
		t.Fatalf("watch %v %q", ok, why)
	}
}

func TestSSORequired(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AddRepo("acme", "shop", "main", true, 1, map[string]string{"a": "b"})
	r.connectApp()
	r.gh.SSO = true
	_, _, err := r.m.Branches(context.Background(), "acme", "shop")
	var e *Error
	if !errors.As(err, &e) || !strings.Contains(e.Message, "single sign-on") || !strings.HasPrefix(e.URL, "https://github.com/orgs/acme/sso") {
		t.Fatalf("err %#v", err)
	}
}

func TestPersonalAccessToken(t *testing.T) {
	r := newRig(t, nil)
	r.gh.AddRepo("octo", "shop", "main", true, 0, map[string]string{"a": "b"})
	ctx := context.Background()
	_, err := r.m.ConnectToken(ctx, "github_pat_wrong")
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindInvalidInput || e.Field != "token" {
		t.Fatalf("bad token: %v", err)
	}
	if r.m.Status().State != StateOff {
		t.Fatal("a refused token was saved")
	}
	r.gh.AddPAT("github_pat_good", "octo")
	st, err := r.m.ConnectToken(ctx, "  github_pat_good\n")
	if err != nil || st.State != StateConnected || st.Method != MethodToken || st.Repos != 1 {
		t.Fatalf("good token: %+v %v", st, err)
	}
	tok, _ := r.m.Token(ctx)
	if tok != "github_pat_good" {
		t.Fatal("token not trimmed")
	}
	// GitHub stops accepting it: needs a new token, no loop.
	r.gh.RemovePAT("github_pat_good")
	if _, err := r.m.BranchHead(ctx, "octo", "shop", "main", ""); err == nil {
		t.Fatal("expected an error")
	}
	if st := r.m.Status(); st.State != StateNeedsSignIn || !strings.Contains(st.Error.Message, "paste a new one") {
		t.Fatalf("status %+v", st)
	}
	r.noSecrets(fmt.Sprint(err))
}

func TestDisconnect(t *testing.T) {
	r := newRig(t, nil)
	r.connectApp()
	ctx := context.Background()
	st, err := r.m.Disconnect(ctx)
	if err != nil || st.State != StateOff || st.Account != nil || st.Repos != -1 {
		t.Fatalf("disconnect %+v %v", st, err)
	}
	for _, k := range []string{settingToken, settingConfig} {
		if _, err := r.st.GetSetting(ctx, k); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s kept: %v", k, err)
		}
	}
	if _, err := r.m.Token(ctx); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("token after disconnect: %v", err)
	}
	if tok, err := r.m.SourceToken(ctx); tok != "" || err != nil {
		t.Fatalf("source token %q %v", tok, err)
	}
	if ok, _ := r.m.WatchState(); ok {
		t.Fatal("watching while disconnected")
	}
	if _, err := r.m.Disconnect(ctx); err == nil {
		t.Fatal("second disconnect accepted")
	}
	r.noSecrets()
}

func TestSealedRowIsBoundToItsKey(t *testing.T) {
	r := newRig(t, nil)
	r.connectApp()
	v, _ := r.st.GetSetting(context.Background(), settingToken)
	ct, _ := base64.StdEncoding.DecodeString(v)
	if _, err := r.box.Open(ct, []byte("nextserver/other")); err == nil {
		t.Fatal("the token row opened under another key's additional data")
	}
}

func TestRepoAccess(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.gh.Installations[1] = "octo"
	r.gh.Installations[2] = "acme"
	r.gh.AllRepos[2] = true
	first := r.gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"a": "1"})
	second := r.gh.Push("octo", "shop", "main", "second", map[string]string{"a": "2"})
	r.gh.AddRepo("octo", "secret", "main", true, 0, map[string]string{"a": "1"})
	r.gh.AddRepo("octo", "open", "main", false, 0, map[string]string{"a": "1"})

	// Not signed in: a private repo is not_signed_in; a public one can
	// deploy but isn't watched.
	if a := r.m.RepoAccess(ctx, "octo", "shop", "main", ""); a.State != AccessNotSignedIn || a.CanDeploy || a.Message == "" {
		t.Fatalf("private, off: %+v", a)
	}
	if a := r.m.RepoAccess(ctx, "octo", "open", "main", ""); a.State != AccessNotSignedIn || !a.CanDeploy || !strings.Contains(a.Message, "public") || a.BranchHead == "" {
		t.Fatalf("public, off: %+v", a)
	}

	r.connectApp()
	// ok, with each relation of the local commit to the branch head.
	a := r.m.RepoAccess(ctx, "octo", "shop", "main", second.SHA)
	if a.State != AccessOK || !a.CanDeploy || a.BranchHead != second.SHA || a.Relation != RelationSame {
		t.Fatalf("ok, same: %+v", a)
	}
	if a := r.m.RepoAccess(ctx, "octo", "shop", "main", first.SHA); a.Relation != RelationLocalBehind {
		t.Fatalf("behind: %+v", a)
	}
	if a := r.m.RepoAccess(ctx, "octo", "shop", "main", strings.Repeat("ab", 20)); a.Relation != RelationLocalAheadOr || !a.CanDeploy {
		t.Fatalf("unpushed: %+v", a)
	}
	if a := r.m.RepoAccess(ctx, "octo", "shop", "", first.SHA); a.Relation != RelationUnknown || a.BranchHead != "" || a.State != AccessOK {
		t.Fatalf("no branch: %+v", a)
	}
	// A private repo the app wasn't given: no_access with where to choose it.
	if a := r.m.RepoAccess(ctx, "octo", "secret", "main", ""); a.State != AccessNoAccess || a.CanDeploy || a.InstallURL != "https://github.com/settings/installations/1" {
		t.Fatalf("no access: %+v", a)
	}
	// An account whose installation has every repo: the repo is gone.
	if a := r.m.RepoAccess(ctx, "acme", "gone", "main", ""); a.State != AccessNotFound || a.CanDeploy {
		t.Fatalf("gone: %+v", a)
	}
	// A branch that no longer exists.
	if a := r.m.RepoAccess(ctx, "octo", "shop", "nope", ""); a.State != AccessBranchMissing || a.CanDeploy || a.DefaultBranch == "" ||
		a.Message != "The branch nope no longer exists on GitHub." {
		t.Fatalf("branch gone: %+v", a)
	}
	// Rate limited: an error sentence, and nothing asked meanwhile.
	r.gh.RateRemaining = 0
	if a := r.m.RepoAccess(ctx, "octo", "shop", "main", ""); a.State != AccessError || a.CanDeploy || a.Message == "" {
		t.Fatalf("rate limited: %+v", a)
	}
	n := len(r.gh.Reqs())
	if a := r.m.RepoAccess(ctx, "octo", "shop", "main", ""); a.State != AccessError || len(r.gh.Reqs()) != n {
		t.Fatalf("asked GitHub while limited: %+v", a)
	}
	r.noSecrets()
}
