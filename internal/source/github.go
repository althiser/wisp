package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// DefaultGitHubAPI is the GitHub REST API base URL.
const DefaultGitHubAPI = "https://api.github.com"

// DefaultMaxArchiveBytes bounds a downloaded (compressed) archive. It is
// only a guard against absurd downloads (20 GiB): a large repo is not
// refused for its size; the deploy checks the drive's free space first
// and inspection warns about repos over LargeRepoBytes.
const DefaultMaxArchiveBytes int64 = 20 << 30

// GitHub fetches GitHub repositories as tarballs through the REST API, with
// no Git and (in Phase 1) no credentials.
type GitHub struct {
	// Client is the HTTP client; nil uses one with sane timeouts.
	Client *http.Client
	// APIBase defaults to DefaultGitHubAPI (tests point it elsewhere).
	APIBase string
	// Token returns a bearer token for API requests, or "" for anonymous
	// access. nil means anonymous. The stored GitHub sign-in plugs in here
	// (github.Manager.SourceToken); the token is never sent to the archive
	// download host.
	Token func(ctx context.Context) (string, error)
	// Rejected, if set, is told that GitHub answered 401 to token; the
	// request is then tried once more with whatever Token returns next.
	Rejected func(token string)
	// NotFoundHint, if set, returns a sentence added to "not found"
	// messages (for example how to give NextServer access).
	NotFoundHint func() string
	// MaxArchiveBytes bounds the compressed archive (default
	// DefaultMaxArchiveBytes). MaxFiles and MaxBytes bound extraction.
	MaxArchiveBytes int64
	Limits          ExtractLimits
	// UserAgent defaults to "NextServer".
	UserAgent string
	// SparseMaxBlob is the largest file a sparse copy (Sparse) reads
	// (default DefaultSparseMaxBlob).
	SparseMaxBlob int64

	cache sparseCache
	// rateLeft is GitHub's last X-RateLimit-Remaining plus one (0: not
	// known yet).
	rateLeft atomic.Int64
}

// noteRate records the request limit left from an API answer.
func (g *GitHub) noteRate(resp *http.Response) {
	if v, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Remaining"), 10, 64); err == nil && v >= 0 {
		g.rateLeft.Store(v + 1)
	}
}

// rateRemaining is GitHub's request limit left, or -1 when not known.
func (g *GitHub) rateRemaining() int64 { return g.rateLeft.Load() - 1 }

var defaultGitHubClient = &http.Client{
	Timeout: 10 * time.Minute,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	},
}

// client returns the HTTP client, set never to carry the Authorization
// header across a redirect to another host (the archive download host),
// whatever the client's own policy.
func (g *GitHub) client() *http.Client {
	base := g.Client
	if base == nil {
		base = defaultGitHubClient
	}
	c := *base
	next := base.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			req.Header.Del("Authorization")
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

func (g *GitHub) base() string {
	if g.APIBase != "" {
		return strings.TrimRight(g.APIBase, "/")
	}
	return DefaultGitHubAPI
}

func unreachable(err error) error {
	// A *url.Error names the URL; after the archive redirect that URL holds
	// GitHub's short-lived download token, so only the cause is kept.
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &Error{Code: CodeNotFound, Message: "GitHub could not be reached; check the server's internet connection.", Err: err}
}

func (g *GitHub) token(ctx context.Context) (string, error) {
	if g.Token == nil {
		return "", nil
	}
	tok, err := g.Token(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &Error{Code: CodeFetchFailed, Message: "NextServer could not renew its GitHub sign-in; try again later.", Err: err}
	}
	return tok, nil
}

func (g *GitHub) send(ctx context.Context, path, accept, tok string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base()+path, nil)
	if err != nil {
		return nil, err
	}
	ua := g.UserAgent
	if ua == "" {
		ua = "NextServer"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := g.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unreachable(err)
	}
	if strings.EqualFold(resp.Request.URL.Host, req.URL.Host) {
		g.noteRate(resp)
	}
	return resp, nil
}

// request sends a GET with the token. A 401 renews the token once (through
// Rejected); a 404 with a token is asked again anonymously, because a
// public repository need not be one the token was given.
func (g *GitHub) request(ctx context.Context, path, accept string) (*http.Response, error) {
	tok, err := g.token(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := g.send(ctx, path, accept, tok)
	if err != nil || tok == "" {
		return resp, err
	}
	if resp.StatusCode == http.StatusUnauthorized && g.Rejected != nil {
		resp.Body.Close()
		g.Rejected(tok)
		if tok, err = g.token(ctx); err != nil {
			return nil, err
		}
		if resp, err = g.send(ctx, path, accept, tok); err != nil || tok == "" {
			return resp, err
		}
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return g.send(ctx, path, accept, "")
	}
	return resp, nil
}

func (g *GitHub) hint(msg string) string {
	if g.NotFoundHint != nil {
		if h := g.NotFoundHint(); h != "" {
			return msg + " " + h
		}
	}
	return msg
}

// apiError maps a non-2xx API response to an Error.
func (g *GitHub) apiError(resp *http.Response, notFound string) error {
	return apiError(resp, g.hint(notFound), g.Token != nil)
}

func apiError(resp *http.Response, notFound string, authed bool) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m struct {
		Message string `json:"message"`
	}
	json.Unmarshal(body, &m)
	cause := fmt.Errorf("github: HTTP %d: %s", resp.StatusCode, m.Message)
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity:
		return &Error{Code: CodeNotFound, Message: notFound, Err: cause}
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-GitHub-SSO") != "":
		return &Error{Code: CodeNotFound, Message: "This organisation uses single sign-on; authorise NextServer for it on GitHub, then try again.", Err: cause}
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""):
		what := "GitHub's request limit"
		if !authed {
			what = "GitHub's limit for anonymous requests"
		}
		msg := what + " has been reached; try again later."
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			mins := int(time.Until(time.Unix(reset, 0)).Minutes()) + 1
			if mins < 1 {
				mins = 1
			}
			msg = fmt.Sprintf("%s has been reached; try again in %d minutes.", what, mins)
		}
		return &Error{Code: CodeFetchFailed, Message: msg, Err: cause}
	case resp.StatusCode == http.StatusUnauthorized:
		return &Error{Code: CodeNotFound, Message: "GitHub no longer accepts NextServer's sign-in; sign in again in Settings.", Err: cause}
	}
	return &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("GitHub answered with an error (HTTP %d); try again later.", resp.StatusCode), Err: cause}
}

func (g *GitHub) getJSON(ctx context.Context, path, notFound string, v any) error {
	resp, err := g.request(ctx, path, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return g.apiError(resp, notFound)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v); err != nil {
		return &Error{Code: CodeFetchFailed, Message: "GitHub sent a response NextServer could not read.", Err: err}
	}
	return nil
}

// Resolve implements Fetcher: find the branch (default if unset) and its
// head commit.
func (g *GitHub) Resolve(ctx context.Context, s Spec) (Revision, error) {
	if s.Kind != KindGitHub {
		return Revision{}, fmt.Errorf("github fetcher: wrong kind %q", s.Kind)
	}
	repoPath := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo)
	branch := s.Branch
	if branch == "" {
		var repo struct {
			DefaultBranch string `json:"default_branch"`
			Private       bool   `json:"private"`
		}
		if err := g.getJSON(ctx, repoPath, "This repo does not exist, or it is private.", &repo); err != nil {
			return Revision{}, err
		}
		if repo.DefaultBranch == "" {
			return Revision{}, &Error{Code: CodeNotFound, Message: "This repo is empty."}
		}
		branch = repo.DefaultBranch
	}
	notFound := fmt.Sprintf("The branch %s does not exist in this repo, or the repo is private.", branch)
	c, err := g.commit(ctx, repoPath, branch, notFound)
	if err != nil {
		return Revision{}, err
	}
	s.Branch = branch
	return Revision{Spec: s, Branch: branch, Commit: c}, nil
}

// ResolveCommit pins an exact commit (one found by polling the branch) and
// reads its details. The revision keeps the spec's branch.
func (g *GitHub) ResolveCommit(ctx context.Context, s Spec, sha string) (Revision, error) {
	if s.Kind != KindGitHub {
		return Revision{}, fmt.Errorf("github fetcher: wrong kind %q", s.Kind)
	}
	repoPath := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo)
	c, err := g.commit(ctx, repoPath, sha, "This commit no longer exists in the repo, or the repo is private.")
	if err != nil {
		return Revision{}, err
	}
	if c.SHA != sha {
		return Revision{}, &Error{Code: CodeFetchFailed, Message: "GitHub sent a different commit than the one requested; try again.", Err: fmt.Errorf("got %s, want %s", c.SHA, sha)}
	}
	return Revision{Spec: s, Branch: s.Branch, Commit: c}, nil
}

// commit reads one commit (by branch or SHA).
func (g *GitHub) commit(ctx context.Context, repoPath, ref, notFound string) (*Commit, error) {
	var c struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
				Name string    `json:"name"`
				Date time.Time `json:"date"`
			} `json:"author"`
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	if err := g.getJSON(ctx, repoPath+"/commits/"+escapeRef(ref), notFound, &c); err != nil {
		return nil, err
	}
	if len(c.SHA) != 40 {
		return nil, &Error{Code: CodeFetchFailed, Message: "GitHub sent a response NextServer could not read.", Err: fmt.Errorf("bad sha %q", c.SHA)}
	}
	msg, _, _ := strings.Cut(strings.TrimSpace(c.Commit.Message), "\n")
	at := c.Commit.Committer.Date
	if at.IsZero() {
		at = c.Commit.Author.Date
	}
	return &Commit{SHA: c.SHA, Message: strings.TrimSpace(msg), Author: c.Commit.Author.Name, CommittedAt: at.UTC()}, nil
}

func escapeRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// fetchArchive downloads the tarball at the resolved SHA and extracts it
// into dest. opt.Progress, if set, is told the bytes downloaded so far
// (Bytes) about once a second.
func (g *GitHub) fetchArchive(ctx context.Context, rev Revision, dest string, opt FetchOptions) (Result, *ExtractStats, error) {
	sha := rev.Commit.SHA
	resp, err := g.request(ctx, g.repoPath(rev)+"/tarball/"+sha, "application/vnd.github+json")
	if err != nil {
		return Result{}, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Result{}, nil, g.apiError(resp, "This commit could not be downloaded; the repo may have become private.")
	}
	max := g.MaxArchiveBytes
	if max <= 0 {
		max = DefaultMaxArchiveBytes
	}
	var body io.Reader = resp.Body
	if opt.Progress != nil {
		body = &progressReader{r: body, fn: opt.Progress}
	}
	lr := &limitReader{r: body, n: max}
	st, err := ExtractTarGz(ctx, lr, dest, g.Limits)
	if err != nil {
		if lr.over {
			return Result{}, nil, &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("The repo download is over %s, which NextServer treats as a mistake.", SizeText(max)), Err: err}
		}
		if e, ok := AsError(err); ok {
			return Result{}, nil, e
		}
		if ctx.Err() != nil {
			return Result{}, nil, ctx.Err()
		}
		return Result{}, nil, &Error{Code: CodeFetchFailed, Message: "The download from GitHub failed or was damaged; try again.", Err: err}
	}
	if st.GlobalComment != "" && st.GlobalComment != sha {
		return Result{}, nil, &Error{Code: CodeFetchFailed, Message: "GitHub sent a different commit than the one requested; try again.",
			Err: fmt.Errorf("archive comment %q, want %s", st.GlobalComment, sha)}
	}
	if err := st.Refusal(); err != nil {
		return Result{}, nil, err
	}
	res := Result{Ref: sha, Commit: rev.Commit, Files: st.Files, Bytes: st.Bytes}
	for _, s := range st.Symlinks {
		res.Skipped = append(res.Skipped, s+" (symlink, not created)")
	}
	for _, s := range st.Hardlinks {
		res.Skipped = append(res.Skipped, s+" (hard link, not created)")
	}
	res.Skipped = append(res.Skipped, st.Rejected...)
	return res, st, nil
}

// progressReader reports the bytes read so far at most once a second.
type progressReader struct {
	r    io.Reader
	fn   func(Progress)
	n    int64
	last time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if now := time.Now(); now.Sub(p.last) >= time.Second {
		p.last = now
		p.fn(Progress{Bytes: p.n})
	}
	return n, err
}

type limitReader struct {
	r    io.Reader
	n    int64
	over bool
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		l.over = true
		return 0, errors.New("archive too large")
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}
