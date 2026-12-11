//go:build windows

package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// DefaultAPIBase is the GitHub REST API base URL.
const DefaultAPIBase = "https://api.github.com"

// EnvRepo overrides the compiled-in GitHub release repository ("owner/repo").
const EnvRepo = "NEXTSERVER_UPDATE_REPO"

// States of Status.State.
const (
	StateIdle        = "idle"
	StateChecking    = "checking"
	StateUpToDate    = "up_to_date"
	StateAvailable   = "available"
	StateDownloading = "downloading"
	StateVerifying   = "verifying"
	StateInstalling  = "installing"
	StateFailed      = "failed"
)

// ErrorKind classifies user-facing errors returned by Check and Install.
type ErrorKind int

const (
	KindInvalidState ErrorKind = iota + 1
	KindUnavailable
)

// Error is a typed updater error mapped by the API layer.
type Error struct {
	Kind    ErrorKind
	Message string
}

func (e *Error) Error() string { return e.Message }

// Release describes the latest GitHub release found.
type Release struct {
	Version      string
	Tag          string
	ReleaseURL   string
	PublishedAt  time.Time
	Notes        string
	AssetName    string
	AssetURL     string
	ChecksumsURL string
	SizeBytes    int64
}

// Progress reports download progress.
type Progress struct {
	Step          string
	ReceivedBytes int64
	TotalBytes    int64
}

// Status is a snapshot of the updater's state.
type Status struct {
	CurrentVersion string
	Repo           string
	State          string
	CheckedAt      time.Time
	Latest         *Release
	Progress       *Progress
	Error          string
	CanInstall     bool
}

// Event is emitted whenever Status changes.
type Event struct {
	Status Status
}

// Options configures Manager.
type Options struct {
	Root           string
	CurrentVersion string
	Repo           string
	Mode           string // "service" or "console"
	Log            *slog.Logger
	APIBase        string
	HTTPClient     *http.Client
	// Launch starts the downloaded nextserver.exe install --result-file ...
	// Defaults to launchDetachedInstaller.
	Launch func(exePath, resultFile string) error
}

// Manager checks GitHub Releases for newer NextServer builds and runs
// verified in-place upgrades.
type Manager struct {
	opts       Options
	updatesDir string
	apiBase    string
	hc         *http.Client
	launch     func(exePath, resultFile string) error
	log        *slog.Logger

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bg       sync.WaitGroup

	mu     sync.Mutex
	status Status
	subs   map[chan Event]struct{}
}

// New creates a Manager, cleans up old staged executables, and inspects any
// previous install result file for a failed upgrade message.
func New(opts Options) *Manager {
	repo := strings.TrimSpace(opts.Repo)
	if env := strings.TrimSpace(os.Getenv(EnvRepo)); env != "" {
		repo = env
	}
	repo = normalizeRepo(repo)
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 10 * time.Minute,
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				ForceAttemptHTTP2:     true,
			},
		}
	}
	launch := opts.Launch
	if launch == nil {
		launch = launchDetachedInstaller
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	updatesDir := ""
	if opts.Root != "" {
		updatesDir = filepath.Join(opts.Root, "updates")
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	m := &Manager{
		opts:       opts,
		updatesDir: updatesDir,
		apiBase:    apiBase,
		hc:         hc,
		launch:     launch,
		log:        log,
		bgCtx:      bgCtx,
		bgCancel:   bgCancel,
		status: Status{
			CurrentVersion: NormalizeVersion(opts.CurrentVersion),
			Repo:           repo,
			State:          StateIdle,
			CanInstall:     opts.Mode == "service" && repo != "",
		},
		subs: make(map[chan Event]struct{}),
	}
	m.cleanupUpdatesDir()
	return m
}

// Close cancels any in-flight background download and waits for it to finish.
func (m *Manager) Close() {
	m.bgCancel()
	m.bg.Wait()
	m.mu.Lock()
	for ch := range m.subs {
		close(ch)
		delete(m.subs, ch)
	}
	m.mu.Unlock()
}

// Status returns a copy of the current updater status.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneStatus(m.status)
}

// Subscribe returns a channel of updater status changes and a cancel function.
func (m *Manager) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 16)
	m.mu.Lock()
	m.subs[ch] = struct{}{}
	m.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			m.mu.Lock()
			if _, ok := m.subs[ch]; ok {
				delete(m.subs, ch)
				close(ch)
			}
			m.mu.Unlock()
		})
	}
}

func (m *Manager) publishLocked() {
	ev := Event{Status: cloneStatus(m.status)}
	for ch := range m.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest if buffer is full so subscriber gets newest state.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func cloneStatus(s Status) Status {
	if s.Latest != nil {
		cp := *s.Latest
		s.Latest = &cp
	}
	if s.Progress != nil {
		cp := *s.Progress
		s.Progress = &cp
	}
	return s
}

func normalizeRepo(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://github.com/")
	s = strings.TrimPrefix(s, "http://github.com/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	parts := strings.Split(s, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// Check queries GitHub Releases for the latest release and updates status.
func (m *Manager) Check(ctx context.Context) (Status, error) {
	m.mu.Lock()
	if m.status.Repo == "" {
		st := cloneStatus(m.status)
		m.mu.Unlock()
		return st, &Error{
			Kind:    KindInvalidState,
			Message: "No GitHub release repository is configured for this build.",
		}
	}
	switch m.status.State {
	case StateDownloading, StateVerifying, StateInstalling:
		st := cloneStatus(m.status)
		m.mu.Unlock()
		return st, &Error{
			Kind:    KindInvalidState,
			Message: "An update is already being installed.",
		}
	}
	repo := m.status.Repo
	curVer := m.status.CurrentVersion
	m.status.State = StateChecking
	m.status.Error = ""
	m.status.Progress = nil
	m.publishLocked()
	m.mu.Unlock()

	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rel, err := m.fetchLatestRelease(checkCtx, repo)
	now := time.Now().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.CheckedAt = now
	if err != nil {
		m.status.State = StateFailed
		m.status.Error = err.Error()
		m.publishLocked()
		return cloneStatus(m.status), nil
	}
	m.status.Latest = &rel
	m.status.Error = ""
	order, ok := CompareVersions(rel.Version, curVer)
	if ok && order > 0 {
		m.status.State = StateAvailable
	} else {
		m.status.State = StateUpToDate
	}
	m.publishLocked()
	return cloneStatus(m.status), nil
}

// Install downloads, verifies, and launches the latest available release in
// the background.
func (m *Manager) Install(ctx context.Context) (Status, error) {
	m.mu.Lock()
	if !m.status.CanInstall {
		st := cloneStatus(m.status)
		m.mu.Unlock()
		msg := "Automatic install is only available when NextServer is running as a Windows service."
		if m.status.Repo == "" {
			msg = "No GitHub release repository is configured for this build."
		}
		return st, &Error{Kind: KindInvalidState, Message: msg}
	}
	switch m.status.State {
	case StateDownloading, StateVerifying, StateInstalling:
		st := cloneStatus(m.status)
		m.mu.Unlock()
		return st, &Error{Kind: KindInvalidState, Message: "An update is already in progress."}
	}
	if m.status.Latest == nil || m.status.Latest.AssetURL == "" {
		st := cloneStatus(m.status)
		m.mu.Unlock()
		return st, &Error{Kind: KindInvalidState, Message: "Check for updates first before installing."}
	}
	order, ok := CompareVersions(m.status.Latest.Version, m.status.CurrentVersion)
	if !ok || order <= 0 {
		st := cloneStatus(m.status)
		m.mu.Unlock()
		return st, &Error{Kind: KindInvalidState, Message: "NextServer is already up to date."}
	}
	rel := *m.status.Latest
	if rel.ChecksumsURL == "" {
		st := cloneStatus(m.status)
		m.mu.Unlock()
		return st, &Error{Kind: KindInvalidState, Message: "This release is missing SHA256SUMS.txt, so NextServer won't install it automatically."}
	}
	m.status.State = StateDownloading
	m.status.Error = ""
	m.status.Progress = &Progress{Step: "download", TotalBytes: rel.SizeBytes}
	m.publishLocked()
	st := cloneStatus(m.status)
	m.mu.Unlock()

	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		m.runInstall(rel)
	}()
	return st, nil
}

func (m *Manager) runInstall(rel Release) {
	fail := func(msg string, err error) {
		m.log.Warn("self-update failed", "version", rel.Version, "err", err)
		m.mu.Lock()
		m.status.State = StateFailed
		m.status.Progress = nil
		m.status.Error = msg
		m.publishLocked()
		m.mu.Unlock()
	}

	if m.updatesDir == "" {
		fail("Updates directory is not configured.", errors.New("empty updatesDir"))
		return
	}
	if err := os.MkdirAll(m.updatesDir, 0o755); err != nil {
		fail("Couldn't create the updates folder: "+err.Error(), err)
		return
	}

	// 1. Download SHA256SUMS.txt and find expected hash for nextserver.exe.
	sumCtx, sumCancel := context.WithTimeout(m.bgCtx, 30*time.Second)
	expectedHash, err := m.fetchExpectedHash(sumCtx, rel.ChecksumsURL, rel.AssetName)
	sumCancel()
	if err != nil {
		fail("Couldn't read the release checksums: "+err.Error(), err)
		return
	}

	// 2. Download nextserver.exe with progress.
	safeVer := sanitizeVersionForFile(rel.Version)
	partPath := filepath.Join(m.updatesDir, fmt.Sprintf("nextserver-%s.exe.part", safeVer))
	finalPath := filepath.Join(m.updatesDir, fmt.Sprintf("nextserver-%s.exe", safeVer))
	_ = os.Remove(partPath)
	_ = os.Remove(finalPath)

	dlCtx, dlCancel := context.WithTimeout(m.bgCtx, 10*time.Minute)
	gotHash, err := m.downloadAndHash(dlCtx, rel.AssetURL, partPath, rel.SizeBytes)
	dlCancel()
	if err != nil {
		_ = os.Remove(partPath)
		fail("Couldn't download the update: "+err.Error(), err)
		return
	}

	// 3. Verify SHA-256.
	m.mu.Lock()
	m.status.State = StateVerifying
	m.status.Progress = &Progress{Step: "verify"}
	m.publishLocked()
	m.mu.Unlock()

	if subtle.ConstantTimeCompare([]byte(strings.ToLower(gotHash)), []byte(strings.ToLower(expectedHash))) != 1 {
		_ = os.Remove(partPath)
		fail("The downloaded file failed its SHA-256 integrity check and was discarded.", fmt.Errorf("sha256 mismatch: got %s, want %s", gotHash, expectedHash))
		return
	}

	if err := os.Rename(partPath, finalPath); err != nil {
		_ = os.Remove(partPath)
		fail("Couldn't prepare the downloaded update: "+err.Error(), err)
		return
	}

	// 4. Launch detached installer.
	resultFile := filepath.Join(m.updatesDir, "last-result.json")
	_ = os.WriteFile(resultFile, []byte("{}"), 0o600)

	m.mu.Lock()
	m.status.State = StateInstalling
	m.status.Progress = &Progress{Step: "install"}
	m.publishLocked()
	m.mu.Unlock()

	m.log.Info("launching self-update installer", "version", rel.Version, "exe", finalPath)

	// Give SSE subscribers a brief moment to receive the "installing" state
	// before the installer stops the NextServer service.
	select {
	case <-m.bgCtx.Done():
		return
	case <-time.After(300 * time.Millisecond):
	}

	if err := m.launch(finalPath, resultFile); err != nil {
		fail("Couldn't start the update installer: "+err.Error(), err)
		return
	}
}

type ghRelease struct {
	TagName     string    `json:"tag_name"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	PublishedAt time.Time `json:"published_at"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

func (m *Manager) fetchLatestRelease(ctx context.Context, repo string) (Release, error) {
	u := m.apiBase + "/repos/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "NextServer/"+m.opts.CurrentVersion)

	resp, err := m.hc.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("couldn't reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return Release{}, fmt.Errorf("couldn't read GitHub's response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return Release{}, errors.New("no published releases were found for " + repo)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return Release{}, errors.New("GitHub rate-limited the update check; try again in a few minutes")
	}
	if resp.StatusCode >= 300 {
		return Release{}, fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}
	var gr ghRelease
	if err := json.Unmarshal(body, &gr); err != nil {
		return Release{}, fmt.Errorf("couldn't parse GitHub's release info: %w", err)
	}
	if strings.TrimSpace(gr.TagName) == "" {
		return Release{}, errors.New("the latest GitHub release has no version tag")
	}
	rel := Release{
		Version:     NormalizeVersion(gr.TagName),
		Tag:         gr.TagName,
		ReleaseURL:  gr.HTMLURL,
		PublishedAt: gr.PublishedAt,
		Notes:       strings.TrimSpace(gr.Body),
	}
	for _, a := range gr.Assets {
		switch strings.ToLower(a.Name) {
		case "nextserver.exe":
			rel.AssetName = a.Name
			rel.AssetURL = a.BrowserDownloadURL
			rel.SizeBytes = a.Size
		case "sha256sums.txt":
			rel.ChecksumsURL = a.BrowserDownloadURL
		}
	}
	return rel, nil
}

func (m *Manager) fetchExpectedHash(ctx context.Context, rawURL, assetName string) (string, error) {
	if err := validateDownloadURL(rawURL, m.apiBase); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "NextServer/"+m.opts.CurrentVersion)
	resp, err := m.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 64<<10))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		hash := strings.TrimSpace(fields[0])
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if strings.EqualFold(filepath.Base(name), assetName) && len(hash) == 64 {
			if _, err := hex.DecodeString(hash); err == nil {
				return strings.ToLower(hash), nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s not found in SHA256SUMS.txt", assetName)
}

func (m *Manager) downloadAndHash(ctx context.Context, rawURL, dst string, expectedSize int64) (string, error) {
	if err := validateDownloadURL(rawURL, m.apiBase); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "NextServer/"+m.opts.CurrentVersion)
	resp, err := m.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	total := expectedSize
	if resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	mw := io.MultiWriter(f, h)
	buf := make([]byte, 64*1024)
	var received int64
	lastEmit := time.Now()

	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := mw.Write(buf[:n]); werr != nil {
				return "", werr
			}
			received += int64(n)
			if time.Since(lastEmit) >= 150*time.Millisecond {
				lastEmit = time.Now()
				m.mu.Lock()
				m.status.Progress = &Progress{Step: "download", ReceivedBytes: received, TotalBytes: total}
				m.publishLocked()
				m.mu.Unlock()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	m.mu.Lock()
	m.status.Progress = &Progress{Step: "download", ReceivedBytes: received, TotalBytes: total}
	m.publishLocked()
	m.mu.Unlock()
	return hex.EncodeToString(h.Sum(nil)), nil
}

func validateDownloadURL(rawURL, apiBase string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid download URL: %w", err)
	}
	if u.Scheme == "https" {
		return nil
	}
	// Allow loopback http:// only when apiBase itself is a local test server.
	if u.Scheme == "http" && strings.HasPrefix(apiBase, "http://") {
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("refusing non-HTTPS download URL %q", rawURL)
}

func sanitizeVersionForFile(v string) string {
	var b strings.Builder
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "latest"
	}
	return b.String()
}

func (m *Manager) cleanupUpdatesDir() {
	if m.updatesDir == "" {
		return
	}
	entries, err := os.ReadDir(m.updatesDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "nextserver-") && (strings.HasSuffix(name, ".exe") || strings.HasSuffix(name, ".part")) {
			_ = os.Remove(filepath.Join(m.updatesDir, name))
		}
	}
	// Check if a previous self-update failed and rolled back to this version.
	resPath := filepath.Join(m.updatesDir, "last-result.json")
	if b, err := os.ReadFile(resPath); err == nil {
		var r struct {
			OK      bool   `json:"ok"`
			Summary string `json:"summary"`
		}
		if json.Unmarshal(b, &r) == nil && !r.OK && strings.TrimSpace(r.Summary) != "" {
			m.status.State = StateFailed
			m.status.Error = strings.TrimSpace(r.Summary)
		}
		_ = os.Remove(resPath)
	}
}

// launchDetachedInstaller starts the downloaded executable's in-place upgrade
// outside NextServer's kill-on-close Job Object so it survives when it stops
// the NextServer service.
func launchDetachedInstaller(exePath, resultFile string) error {
	cmd := exec.Command(exePath, "install", "--result-file", resultFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB | windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
	return cmd.Start()
}
