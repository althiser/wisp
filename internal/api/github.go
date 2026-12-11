package api

import (
	"context"
	"net/http"
	"regexp"
	"strings"
)

// GitHubBackend is the GitHub part of [Backend] (docs/api.md section 12).
// No method ever returns a token.
type GitHubBackend interface {
	GitHub(ctx context.Context) (GitHub, error)
	// ConnectGitHub starts the device flow (again, with a new code, while
	// one runs).
	ConnectGitHub(ctx context.Context) (GitHub, error)
	CancelGitHubSignIn(ctx context.Context) (GitHub, error)
	// GitHubToken checks and saves a personal access token. Never log it.
	GitHubToken(ctx context.Context, token string) (GitHub, error)
	RefreshGitHub(ctx context.Context) (GitHub, error)
	DisconnectGitHub(ctx context.Context) (GitHub, error)
	GitHubRepos(ctx context.Context) ([]GitHubRepo, error)
	GitHubBranches(ctx context.Context, owner, repo string) (GitHubBranches, error)
	// GitHubTags lists a repository's tags matching pattern, newest first
	// (docs/api.md 12.4); not connected, a public repo is read anonymously.
	GitHubTags(ctx context.Context, owner, repo, pattern string) ([]GitHubTag, error)
}

// GitHubTag is a tag matching a pattern, with its commit.
type GitHubTag struct {
	Name        string `json:"name"`
	SHA         string `json:"sha"`
	CommittedAt Time   `json:"committedAt"`
}

// EventGitHub carries the GitHub object.
const EventGitHub = "github"

// CodeGitHub: GitHub could not be reached or refused (502).
const CodeGitHub = "github_error"

// ErrGitHub is the github_error error.
func ErrGitHub(message string) *Error {
	return NewError(http.StatusBadGateway, CodeGitHub, message)
}

// GitHub is the connection object (section 12.1).
type GitHub struct {
	State          string               `json:"state"`
	Method         *string              `json:"method"`
	Account        *GitHubAccount       `json:"account"`
	ConnectedAt    Time                 `json:"connectedAt"`
	SignIn         *GitHubSignIn        `json:"signIn"`
	Installations  []GitHubInstallation `json:"installations"`
	RepoCount      *int                 `json:"repoCount"`
	ReposCheckedAt Time                 `json:"reposCheckedAt"`
	ReposLoading   bool                 `json:"reposLoading"`
	InstallURL     string               `json:"installUrl"`
	RateLimit      GitHubRateLimit      `json:"rateLimit"`
	Error          *GitHubProblem       `json:"error"`
}

// GitHubAccount is the signed-in account.
type GitHubAccount struct {
	Login string  `json:"login"`
	Name  *string `json:"name"`
}

// GitHubSignIn is a device flow in progress.
type GitHubSignIn struct {
	UserCode        string `json:"userCode"`
	VerificationURI string `json:"verificationUri"`
	StartedAt       Time   `json:"startedAt"`
	ExpiresAt       Time   `json:"expiresAt"`
	IntervalMs      int64  `json:"intervalMs"`
}

// GitHubInstallation is an account the app is installed on.
type GitHubInstallation struct {
	ID          int64  `json:"id"`
	Account     string `json:"account"`
	AccountType string `json:"accountType"`
	Selection   string `json:"selection"`
	ManageURL   string `json:"manageUrl"`
	Suspended   bool   `json:"suspended"`
}

// GitHubRateLimit is GitHub's request limit as last seen.
type GitHubRateLimit struct {
	Limited   bool `json:"limited"`
	ResetAt   Time `json:"resetAt"`
	Remaining *int `json:"remaining"`
	Limit     *int `json:"limit"`
}

// GitHubProblem is a failure: a code, one sentence and maybe a link.
type GitHubProblem struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	URL     *string `json:"url"`
}

// GitHubRepo is a repository NextServer may read.
type GitHubRepo struct {
	Owner         string `json:"owner"`
	Name          string `json:"name"`
	FullName      string `json:"fullName"`
	URL           string `json:"url"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"defaultBranch"`
	PushedAt      Time   `json:"pushedAt"`
}

// GitHubBranches is a repository's branches, the default first.
type GitHubBranches struct {
	DefaultBranch string   `json:"defaultBranch"`
	Branches      []string `json:"branches"`
}

func (g GitHub) normalized() GitHub {
	g.Installations = nz(g.Installations)
	return g
}

func (s *Server) githubRoutes() {
	s.handle("GET /api/github", requireSession, s.getGitHub)
	s.handle("POST /api/github/connect", requireSession, s.githubAction(GitHubBackend.ConnectGitHub, http.StatusAccepted))
	s.handle("POST /api/github/connect/cancel", requireSession, s.githubAction(GitHubBackend.CancelGitHubSignIn, http.StatusOK))
	s.handle("POST /api/github/token", requireSession, s.githubToken)
	s.handle("POST /api/github/refresh", requireSession, s.githubAction(GitHubBackend.RefreshGitHub, http.StatusOK))
	s.handle("POST /api/github/disconnect", requireSession, s.githubAction(GitHubBackend.DisconnectGitHub, http.StatusOK))
	s.handle("GET /api/github/repos", requireSession, s.githubRepos)
	s.handle("GET /api/github/repos/{owner}/{repo}/branches", requireSession, s.githubBranches)
	s.handle("GET /api/github/repos/{owner}/{repo}/tags", requireSession, s.githubTags)
}

type githubTagsResponse struct {
	Pattern string      `json:"pattern"`
	Tags    []GitHubTag `json:"tags"`
}

func (s *Server) githubTags(w http.ResponseWriter, r *http.Request) error {
	owner, repo := r.PathValue("owner"), r.PathValue("repo")
	if !ghOwnerRE.MatchString(owner) || !ghRepoRE.MatchString(repo) || repo == "." || repo == ".." {
		return ErrNotFound("There's no such repo.")
	}
	pattern := strings.TrimSpace(r.URL.Query().Get("pattern"))
	if pattern == "" {
		pattern = "*"
	}
	if !tagPatternRE.MatchString(pattern) {
		return ErrInvalidInput("pattern", "Enter a tag pattern such as v* or release-*.")
	}
	tags, err := s.backend.GitHubTags(r.Context(), owner, repo, pattern)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, githubTagsResponse{Pattern: pattern, Tags: nz(tags)})
	return nil
}

func (s *Server) getGitHub(w http.ResponseWriter, r *http.Request) error {
	g, err := s.backend.GitHub(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, g.normalized())
	return nil
}

func (s *Server) githubAction(fn func(GitHubBackend, context.Context) (GitHub, error), status int) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		var b struct{}
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
		g, err := fn(s.backend, r.Context())
		if err != nil {
			return err
		}
		writeJSON(w, status, g.normalized())
		return nil
	}
}

func (s *Server) githubToken(w http.ResponseWriter, r *http.Request) error {
	var b tokenBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Token == nil || strings.TrimSpace(*b.Token) == "" {
		return ErrInvalidInput("token", "Paste the token.")
	}
	g, err := s.backend.GitHubToken(r.Context(), *b.Token)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, g.normalized())
	return nil
}

type githubReposResponse struct {
	Repos []GitHubRepo `json:"repos"`
}

func (s *Server) githubRepos(w http.ResponseWriter, r *http.Request) error {
	repos, err := s.backend.GitHubRepos(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, githubReposResponse{nz(repos)})
	return nil
}

var (
	ghOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	ghRepoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

func (s *Server) githubBranches(w http.ResponseWriter, r *http.Request) error {
	owner, repo := r.PathValue("owner"), r.PathValue("repo")
	if !ghOwnerRE.MatchString(owner) || !ghRepoRE.MatchString(repo) || repo == "." || repo == ".." {
		return ErrNotFound("There's no such repo.")
	}
	b, err := s.backend.GitHubBranches(r.Context(), owner, repo)
	if err != nil {
		return err
	}
	b.Branches = nz(b.Branches)
	writeJSON(w, http.StatusOK, b)
	return nil
}
